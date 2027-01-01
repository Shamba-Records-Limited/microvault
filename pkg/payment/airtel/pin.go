package airtel

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// pinKeyMinBits is the modulus size Airtel's Encryption v2.0 publishes.
const pinKeyMinBits = 2048

// EncryptPIN seals a wallet PIN with Airtel Encryption v2.0: RSA-OAEP with
// SHA-256 for both the hash and MGF1, under a key of at least 2048 bits. The
// public key is supplied by the caller because it is per-op-co and rotates.
// Airtel answers a PIN sealed the wrong way with ROUTER116, and a wrong PIN
// with ROUTER115.
func EncryptPIN(pin string, pub *rsa.PublicKey) (string, error) {
	errb := airtelErr("encrypt_pin")

	if pub == nil {
		return "", errb.
			Code(pkgErrors.CodeMissingDependency).
			With(pkgErrors.AttrDependency, "rsa public key").
			Errorf("no public key was supplied")
	}
	if pin == "" {
		return "", errb.Code(pkgErrors.CodeMissingDependency).Errorf("no PIN was supplied")
	}
	if bits := pub.N.BitLen(); bits < pinKeyMinBits {
		return "", errb.
			Code(pkgErrors.CodeBuildFailed).
			With("rsa_key_bits", bits, "min_bits", pinKeyMinBits).
			Errorf("the RSA key is smaller than Encryption v2.0 requires")
	}
	if len(pin) > pub.Size()-2*sha256.Size-2 {
		return "", errb.Code(pkgErrors.CodeBuildFailed).Errorf("the PIN is too long for the RSA key")
	}

	sealed, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, pub, []byte(pin), nil)
	if err != nil {
		return "", errb.Code(pkgErrors.CodeBuildFailed).Wrapf(err, "could not seal the PIN")
	}
	return base64.StdEncoding.EncodeToString(sealed), nil
}
