package openbao

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"net/url"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// WrappingKey returns Transit's RSA key for wrapping a key to import. Only the
// operator role may read it.
func (c *Client) WrappingKey(ctx context.Context) (*rsa.PublicKey, error) {
	errb := clientErr("wrapping_key")
	var data struct {
		PublicKey string `json:"public_key"`
	}
	if _, err := c.call(ctx, http.MethodGet, c.mount+"/wrapping_key", nil, &data); err != nil {
		return nil, err
	}
	block, _ := pem.Decode([]byte(data.PublicKey))
	if block == nil {
		return nil, errb.Code(pkgErrors.CodeDecodeFailed).Errorf("wrapping key is not PEM")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, errb.Code(pkgErrors.CodeDecodeFailed).Wrapf(err, "could not parse wrapping key")
	}
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		return nil, errb.Code(pkgErrors.CodeDecodeFailed).Errorf("wrapping key is not RSA")
	}
	return rsaPub, nil
}

// ImportKey imports a wrapped Ed25519 key as name: not exportable, no
// plaintext backup, no rotation. Only the operator role may import.
func (c *Client) ImportKey(ctx context.Context, name string, ciphertext []byte) error {
	body := map[string]any{
		"ciphertext":             base64.StdEncoding.EncodeToString(ciphertext),
		"type":                   "ed25519",
		"hash_function":          "SHA256",
		"exportable":             false,
		"allow_plaintext_backup": false,
		"allow_rotation":         false,
	}
	_, err := c.call(ctx, http.MethodPost, c.mount+"/keys/"+url.PathEscape(name)+"/import", body, nil)
	return err
}
