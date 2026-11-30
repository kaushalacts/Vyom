// Vyom - CDN media observability and optimization platform.
//
//	vyom [command]
//
// Available Commands:
//
//	completion  Generate shell completion scripts
//	config      Manage configuration
//	doctor      Check provider connectivity and configuration
//	init        Initialize a new Vyom project
//	migrate     Run database migrations
//	optimize    Run optimization (dry-run by default)
//	policy      Manage optimization policies
//	provider    Manage provider configurations
//	report      Generate reports from scan results
//	scan        Run a scan (fetch traffic, inventory, correlate, analyze)
//	serve       Start the REST API server
//	version     Print version information
package main

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/kaushalacts/vyom/cmd/vyom/cli"
	"github.com/kaushalacts/vyom/internal/config"
	"github.com/kaushalacts/vyom/internal/logging"
	"github.com/kaushalacts/vyom/internal/repository/sqlite"
	"github.com/kaushalacts/vyom/internal/version"
)

// defaultConfigFile is loaded when --config is not given and it exists.
const defaultConfigFile = "vyom.yaml"

func main() {
	// Version is printed before any config is loaded, so it works even with
	// a broken config file.
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version" || os.Args[1] == "-v") {
		fmt.Println(version.Get().String())
		os.Exit(0)
	}

	// healthcheck runs before config and database setup: container health
	// probes must not migrate or lock the database.
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck(os.Args[2:]))
	}

	// Bootstrap a minimal logger for early messages (before config loads).
	earlyLog := logging.New(logging.Config{
		Level:   logging.LevelWarn,
		Format:  logging.FormatText,
		Service: "vyom",
	})

	// Load configuration: --config/-c, else ./vyom.yaml when it exists.
	cfgPath := ""
	for i, arg := range os.Args {
		if (arg == "--config" || arg == "-c") && i+1 < len(os.Args) {
			cfgPath = os.Args[i+1]
			break
		}
		if v, ok := strings.CutPrefix(arg, "--config="); ok {
			cfgPath = v
			break
		}
	}
	if cfgPath == "" {
		if _, err := os.Stat(defaultConfigFile); err == nil {
			cfgPath = defaultConfigFile
		}
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		earlyLog.Error("configuration error", "error", err)
		os.Exit(1)
	}

	// Reconfigure logger with loaded config.
	log := logging.New(cfg.Logging)
	log.Info("starting vyom", "version", version.Get().Version, "config", cfg.SourcePath)

	// Open database.
	db, err := sqlite.New(cfg.Database.Path)
	if err != nil {
		log.Error("database open failed", "error", err)
		os.Exit(1)
	}
	defer func() { _ = db.Close() }()

	// Run CLI.
	root := cli.NewRootCmd(log, db, cfg)
	if err := root.Execute(); err != nil {
		log.Error("command failed", "error", err)
		os.Exit(1)
	}
}

// healthcheck probes a running server's /api/v1/health. It exists because
// the container image has no shell or curl. Exit code 0 means healthy.
//
//	vyom healthcheck [--url http://127.0.0.1:8080/api/v1/health]
func healthcheck(args []string) int {
	port := os.Getenv("VYOM_SERVER_PORT")
	if port == "" {
		port = "8080"
	}
	url := "http://127.0.0.1:" + port + "/api/v1/health"
	for i := 0; i < len(args); i++ {
		if v, ok := strings.CutPrefix(args[i], "--url="); ok {
			url = v
		} else if args[i] == "--url" && i+1 < len(args) {
			url = args[i+1]
			i++
		}
	}
	client := &http.Client{Timeout: 3 * time.Second}
	res, err := client.Get(url)
	if err != nil {
		fmt.Fprintln(os.Stderr, "unhealthy:", err)
		return 1
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "unhealthy: HTTP", res.StatusCode)
		return 1
	}
	return 0
}
