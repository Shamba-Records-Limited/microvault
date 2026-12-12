package recordpin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/samber/oops"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// Pinner pins record hashes on one provider.
type Pinner interface {
	// Name identifies the provider, e.g. "nirium".
	Name() string
	// Pin pins r's hash and returns the provider's receipt. It sends nothing
	// but r.SHA256, r.Tag and the provider's own signature, makes one
	// attempt, and is safe to call again for the same record.
	Pin(ctx context.Context, r Record) (Pinned, error)
}

// Record is what a provider pins: a record's hash and tag, never its bytes.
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
		return oops.In(pkgErrors.DomainRecordPinning).Code(pkgErrors.CodeInvalidRecord).
			Errorf("record hash is not a lowercase hex SHA-256")
	}
	if strings.TrimSpace(r.Tag) == "" {
		return oops.In(pkgErrors.DomainRecordPinning).Code(pkgErrors.CodeInvalidRecord).
			Errorf("record has no tag")
	}
	return nil
}

// Pinned is one provider's receipt for a pinned hash.
type Pinned struct {
	Provider string
	// CID locates the pinned receipt on IPFS.
	CID string
	// Signer is the public key that signed the hash.
	Signer   string
	PinnedAt time.Time
}

// IsSHA256 reports whether s is a lowercase hex SHA-256.
func IsSHA256(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}
