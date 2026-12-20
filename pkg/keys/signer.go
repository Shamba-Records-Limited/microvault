// Package keys signs with the platform's Stellar keys without the caller
// holding them.
//
// A Signer is a key's address and a way to sign with it. LocalSigner keeps a
// seed in memory, for tests and local development; package openbao signs with
// keys held in OpenBao Transit. Every signature added to a transaction is first
// verified against the signer's address.
package keys

import (
	"context"

	"github.com/samber/oops"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// Signer is a Stellar key the caller can sign with but does not hold.
type Signer interface {
	// Address returns the key's G... address.
	Address() string
	// Sign returns the 64-byte Ed25519 signature of data.
	Sign(ctx context.Context, data []byte) ([]byte, error)
}

func keyErr(op string) oops.OopsErrorBuilder {
	return oops.In(pkgErrors.DomainKeyService).Tags("keys").With(pkgErrors.AttrOperation, op)
}

// SignTx signs tx with each signer and returns it with the signatures added.
// A signature that does not verify against its signer's address is never
// added; tx itself is not modified.
func SignTx(ctx context.Context, tx *txnbuild.Transaction, networkPassphrase string, signers ...Signer) (*txnbuild.Transaction, error) {
	errb := keyErr("sign_transaction")
	if tx == nil {
		return nil, errb.Code(pkgErrors.CodeNilTransaction).Errorf("no transaction to sign")
	}
	hash, err := tx.Hash(networkPassphrase)
	if err != nil {
		return nil, errb.Code(pkgErrors.CodeEncodeFailed).Wrapf(err, "could not hash transaction")
	}
	sigs := make([]xdr.DecoratedSignature, 0, len(signers))
	for _, s := range signers {
		sig, err := SignVerified(ctx, s, hash[:])
		if err != nil {
			return nil, err
		}
		kp, err := keypair.ParseAddress(s.Address())
		if err != nil {
			return nil, errb.Code(pkgErrors.CodeInvalidAddress).With(pkgErrors.AttrAddress, s.Address()).Wrapf(err, "signer address does not parse")
		}
		sigs = append(sigs, xdr.DecoratedSignature{Hint: xdr.SignatureHint(kp.Hint()), Signature: sig})
	}
	return tx.AddSignatureDecorated(sigs...)
}

// SignVerified signs data and checks the signature against the signer's
// address before returning it.
func SignVerified(ctx context.Context, s Signer, data []byte) ([]byte, error) {
	errb := keyErr("sign").With(pkgErrors.AttrAddress, s.Address())
	sig, err := s.Sign(ctx, data)
	if err != nil {
		return nil, err
	}
	kp, err := keypair.ParseAddress(s.Address())
	if err != nil {
		return nil, errb.Code(pkgErrors.CodeInvalidAddress).Wrapf(err, "signer address does not parse")
	}
	if err := kp.Verify(data, sig); err != nil {
		return nil, errb.Code(pkgErrors.CodeBadSignature).Errorf("signature does not verify against the signer's address")
	}
	return sig, nil
}
