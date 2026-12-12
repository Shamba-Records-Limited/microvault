// Package pinners selects the record pinning provider named in configuration.
package pinners

import (
	"github.com/samber/oops"

	"github.com/Shamba-Records-Limited/microvault/pkg/config"
	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
	"github.com/Shamba-Records-Limited/microvault/pkg/recordpin"
	"github.com/Shamba-Records-Limited/microvault/pkg/recordpin/nirium"
)

// New returns the configured Pinner, or nil when RECORD_PINNING_PROVIDER is
// unset: callers treat nil as "pinning is off".
func New(cfg config.RecordPinningConfig, mainnet bool) (recordpin.Pinner, error) {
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
		return nil, oops.In(pkgErrors.DomainRecordPinning).Code(pkgErrors.CodeInvalidConfig).
			With("provider", cfg.Provider).Errorf("unknown RECORD_PINNING_PROVIDER")
	}
}
