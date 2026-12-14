package attest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/samber/oops"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// Attester attests record hashes on one provider.
type Attester interface {
	// Name identifies the provider, e.g. "nirium".
	Name() string
	// Attest attests r's hash and returns the provider's receipt. It sends nothing
	// but r.SHA256, r.Tag and the provider's own signature, makes one
	// attempt, and is safe to call again for the same record.
	Attest(ctx context.Context, r Record) (Attestation, error)
}

// Record is what a provider attests: a record's hash and tag, never its bytes.
type Record struct {
	SHA256 string
	Tag    string
}

// NewRecord hashes canonical record bytes as lowercase hex.
func NewRecord(canonical []byte, tag string) Record {
	sum := sha256.Sum256(canonical)
	return Record{SHA256: hex.EncodeToString(sum[:]), Tag: tag}
}

// Validate rejects a malformed hash or an empty tag.
func (r Record) Validate() error {
	if !IsSHA256(r.SHA256) {
		return oops.In(pkgErrors.DomainAttestation).Code(pkgErrors.CodeInvalidRecord).
			Errorf("record hash is not a lowercase hex SHA-256")
	}
	if strings.TrimSpace(r.Tag) == "" {
		return oops.In(pkgErrors.DomainAttestation).Code(pkgErrors.CodeInvalidRecord).
			Errorf("record has no tag")
	}
	return nil
}

// Attestation is one provider's receipt for a attested hash.
type Attestation struct {
	Provider string
	// CID locates the attestation receipt on IPFS.
	CID string
	// Signer is the public key that signed the hash.
	Signer     string
	AttestedAt time.Time
}

// IsSHA256 reports whether s is a lowercase hex SHA-256.
func IsSHA256(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}
