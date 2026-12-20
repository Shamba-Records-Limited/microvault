// Package attesters selects the attestation provider named in configuration.
package attesters

import (
	"github.com/samber/oops"

	"github.com/Shamba-Records-Limited/microvault/pkg/attest"
	"github.com/Shamba-Records-Limited/microvault/pkg/attest/nirium"
	"github.com/Shamba-Records-Limited/microvault/pkg/config"
	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys"
)

// New returns the configured Attester, signing with recordKey, or nil when
// ATTESTATION_PROVIDER is unset: callers treat nil as "attestation is off".
func New(cfg config.AttestationConfig, mainnet bool, recordKey keys.Signer) (attest.Attester, error) {
	switch cfg.Provider {
	case "":
		return nil, nil //nolint:nilnil // off by default
	case nirium.ProviderName:
		return nirium.New(nirium.Config{
			BaseURL:      cfg.NiriumAuditURL,
			Signer:       recordKey,
			Mainnet:      mainnet,
			AllowMainnet: cfg.AllowMainnet,
		})
	default:
		return nil, oops.In(pkgErrors.DomainAttestation).Code(pkgErrors.CodeInvalidConfig).
			With("provider", cfg.Provider).Errorf("unknown ATTESTATION_PROVIDER")
	}
}
