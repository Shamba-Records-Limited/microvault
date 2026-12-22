package openbao

import (
	"context"

	"github.com/Shamba-Records-Limited/microvault/pkg/keys"
)

// Signer signs with one version of a Transit key.
type Signer struct {
	client *Client
	key    Key
}

var _ keys.Signer = (*Signer)(nil)

// NewSigner returns a signer for key's version and address.
func NewSigner(client *Client, key Key) *Signer {
	return &Signer{client: client, key: key}
}

// Address returns the key version's G... address.
func (s *Signer) Address() string { return s.key.Address }

// Sign returns the Ed25519 signature of data, made by OpenBao.
func (s *Signer) Sign(ctx context.Context, data []byte) ([]byte, error) {
	return s.client.Sign(ctx, s.key.Name, s.key.Version, data)
}
