package recordpin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"time"
)

// Pinner pins records on one provider.
type Pinner interface {
	// Name identifies the provider, e.g. "nirium".
	Name() string
	// Pin pins r and returns where it was pinned. Pinning the same record
	// again must be safe.
	Pin(ctx context.Context, r Record) (Pinned, error)
}

// Record is a canonical, signed record ready to pin.
type Record struct {
	Bytes  []byte
	SHA256 string
	Tag    string
}

// NewRecord builds a Record from canonical bytes, hashing them as lowercase hex.
func NewRecord(canonical []byte, tag string) Record {
	sum := sha256.Sum256(canonical)
	return Record{Bytes: slices.Clone(canonical), SHA256: hex.EncodeToString(sum[:]), Tag: tag}
}

// Pinned is one provider's pin of a record.
type Pinned struct {
	Provider string
	CID      string
	Document []byte
	URL      string
	PinnedAt time.Time
}
