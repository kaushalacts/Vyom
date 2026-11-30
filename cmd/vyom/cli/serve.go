package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/kaushalacts/vyom/internal/api"
	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/config"
	"github.com/kaushalacts/vyom/internal/logging"
	"github.com/kaushalacts/vyom/internal/metrics"
	"github.com/kaushalacts/vyom/internal/optimizer"
	"github.com/kaushalacts/vyom/internal/optimizer/imgopt"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/internal/web"
	"github.com/kaushalacts/vyom/pkg/models"
)

// cliOpener opens real connectors for the API server.
type cliOpener struct {
	log *logging.Logger
	cfg config.Config
}

func (o cliOpener) CDN(ctx context.Context, p models.ProviderConfig) (cdn.Provider, error) {
	return openCDN(ctx, o.log, o.cfg, p)
}

func (o cliOpener) Storage(ctx context.Context, p models.ProviderConfig) (storage.Provider, error) {
	return openStorage(ctx, o.log, o.cfg, p)
}

func (o cliOpener) Optimizer(ctx context.Context) (optimizer.Optimizer, error) {
	return imgopt.New(ctx, optimizer.DefaultOptions())
}

func newServeCmd(log *logging.Logger, db repository.DB, cfg config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Start the REST API server",
		Long: `Start the Vyom REST API (OpenAPI document at /api/v1/openapi.yaml).

Requests need an API token: create one with 'vyom token create'. With
server.auth: none (only allowed on a loopback host), reads are open and writes
still need a token.

Prometheus metrics are at /metrics (a token with the read scope).

Scans and optimize jobs started over the API run in the background; stopping
the server cancels them and records them as cancelled.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			srvAPI := api.New(api.Options{DB: db, Log: log, Config: cfg, Opener: cliOpener{log: log, cfg: cfg}, Dashboard: web.Handler(),
				Metrics: metrics.New(db)})
			addr := net.JoinHostPort(cfg.Server.Host, strconv.Itoa(cfg.Server.Port))
			srv := &http.Server{
				Addr:              addr,
				Handler:           srvAPI.Handler(),
				ReadHeaderTimeout: 10 * time.Second,
				ReadTimeout:       cfg.Server.ReadTimeout,
				WriteTimeout:      cfg.Server.WriteTimeout + api.RequestTimeout,
				IdleTimeout:       cfg.Server.IdleTimeout,
				MaxHeaderBytes:    64 << 10,
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			errCh := make(chan error, 1)
			go func() { errCh <- srv.ListenAndServe() }()

			if cfg.Server.Auth == "none" {
				fmt.Fprintf(os.Stderr, "Vyom dashboard and API on http://%s (reads open on this host; writes need a token)\n", addr)
			} else {
				fmt.Fprintf(os.Stderr, "Vyom dashboard and API on http://%s (sign in with a token from 'vyom token create')\n", addr)
			}

			select {
			case err := <-errCh:
				if err != nil && !errors.Is(err, http.ErrServerClosed) {
					return providererr.Wrap(err, "cli", "serve", providererr.KindInternal)
				}
				return nil
			case <-ctx.Done():
			}
			fmt.Fprintln(os.Stderr, "Shutting down: finishing requests and cancelling background jobs...")
			sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := srv.Shutdown(sctx); err != nil {
				log.Error("server shutdown", "error", err)
			}
			if err := srvAPI.Close(sctx); err != nil {
				log.Error("background jobs did not stop in time", "error", err)
			}
			return nil
		},
	}
}
