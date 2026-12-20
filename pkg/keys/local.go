package keys

import (
	"context"
	"strings"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/network"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// LocalSigner signs with a seed held in memory. It refuses the public network.
type LocalSigner struct {
	kp *keypair.Full
}

var _ Signer = (*LocalSigner)(nil)

// NewLocalSigner parses an S... seed into a signer for networkPassphrase.
func NewLocalSigner(seed, networkPassphrase string) (*LocalSigner, error) {
	errb := keyErr("new_local_signer")
	if networkPassphrase == network.PublicNetworkPassphrase {
		return nil, errb.Code(pkgErrors.CodeInvalidConfig).Errorf("in-memory keys are not allowed on the public network")
	}
	kp, err := keypair.ParseFull(strings.TrimSpace(seed))
	if err != nil {
		return nil, errb.Code(pkgErrors.CodeInvalidConfig).Errorf("not a valid Stellar secret seed")
	}
	return &LocalSigner{kp: kp}, nil
}

// Address returns the key's G... address.
func (s *LocalSigner) Address() string { return s.kp.Address() }

// Sign returns the Ed25519 signature of data.
func (s *LocalSigner) Sign(_ context.Context, data []byte) ([]byte, error) {
	sig, err := s.kp.Sign(data)
	if err != nil {
		return nil, keyErr("sign").Code(pkgErrors.CodeSignFailed).Wrapf(err, "could not sign")
	}
	return sig, nil
}

// AddressOnly is a key this process may use the address of but never sign
// with. Sign always fails.
type AddressOnly string

var _ Signer = AddressOnly("")

// Address returns the key's G... address.
func (a AddressOnly) Address() string { return string(a) }

// Sign always fails.
func (a AddressOnly) Sign(context.Context, []byte) ([]byte, error) {
	return nil, keyErr("sign").Code(pkgErrors.CodeSigningNotAllowed).
		With(pkgErrors.AttrAddress, string(a)).Errorf("this process may not sign with this key")
}
