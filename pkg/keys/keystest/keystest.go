// Package keystest builds signers for tests.
package keystest

import (
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/network"

	"github.com/Shamba-Records-Limited/microvault/pkg/keys"
)

// Signer returns an in-memory signer for seed. It panics on a bad seed.
func Signer(seed string) *keys.LocalSigner {
	s, err := keys.NewLocalSigner(seed, network.TestNetworkPassphrase)
	if err != nil {
		panic(err)
	}
	return s
}

// Random returns an in-memory signer for a new random key.
func Random() *keys.LocalSigner {
	return Signer(keypair.MustRandom().Seed())
}
