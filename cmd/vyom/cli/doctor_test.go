package cli

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/kaushalacts/vyom/internal/config"
	"github.com/kaushalacts/vyom/pkg/models"
)

// A provider saved before `provider add` refused unsupported types must fail
// the doctor with a clear reason, not pass or only report missing credentials.
func TestDoctorFlagsUnimplementedConnector(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, p := range []models.ProviderConfig{
		{ID: "prv_fastly", Kind: models.KindCDN, Type: models.ProviderFastly, Name: "fastly", Enabled: true},
		{ID: "prv_gcs", Kind: models.KindStorage, Type: models.ProviderGCS, Name: "gcs", Enabled: true},
	} {
		h := checkProvider(context.Background(), log, config.Default(), p)
		if h.Status.OK() || h.Status != models.ProviderUnavailable {
			t.Errorf("%s: status = %s, want unavailable", p.Type, h.Status)
		}
		if len(h.Checks) != 1 || h.Checks[0].Name != "connector" || h.Checks[0].OK {
			t.Fatalf("%s: checks = %+v", p.Type, h.Checks)
		}
		c := h.Checks[0]
		if !strings.Contains(c.Detail, "not supported yet") || !strings.Contains(c.Hint, "vyom provider remove "+p.ID) {
			t.Errorf("%s: detail %q, hint %q", p.Type, c.Detail, c.Hint)
		}
	}
}
