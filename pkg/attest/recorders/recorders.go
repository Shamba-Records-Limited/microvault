// Package recorders selects the acceptance-record provider named in
// configuration.
package recorders

import (
	"fmt"

	"github.com/Shamba-Records-Limited/microvault/pkg/attest"
	"github.com/Shamba-Records-Limited/microvault/pkg/attest/nirium"
	"github.com/Shamba-Records-Limited/microvault/pkg/config"
)

// New returns the configured Recorder, or nil when ATTEST_PROVIDER is unset:
// callers treat nil as "records are off".
func New(cfg config.AttestConfig, mainnet bool) (attest.Recorder, error) {
	switch cfg.Provider {
	case "":
		return nil, nil //nolint:nilnil // off by default
	case nirium.ProviderName:
		return nirium.New(nirium.Config{
			BaseURL:      cfg.NiriumAuditURL,
			SecretKey:    cfg.NiriumRecordSecretKey,
			Mainnet:      mainnet,
			AllowMainnet: cfg.AllowMainnet,
		})
	default:
		return nil, fmt.Errorf("unknown ATTEST_PROVIDER %q", cfg.Provider)
	}
}
