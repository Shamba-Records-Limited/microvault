// Package openbao signs with Ed25519 keys held in OpenBao Transit. Keys can't
// be read or exported through it; the process authenticates with AppRole and
// asks for signatures.
package openbao

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/samber/oops"
	"github.com/stellar/go-stellar-sdk/strkey"
	"golang.org/x/sync/singleflight"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// Config is how to reach OpenBao and log in.
type Config struct {
	// Address is OpenBao's base URL, e.g. https://openbao:8200. http is
	// accepted only for a loopback host.
	Address string
	// RoleID and SecretID are the process's AppRole credentials.
	RoleID   string
	SecretID string
	// SecretIDFile is read once by New in place of SecretID. Setting both is
	// an error.
	SecretIDFile string
	// CACertFile is the CA that signed OpenBao's certificate. Empty uses the
	// system CAs.
	CACertFile string
	// Mount is where Transit is mounted. Default "transit".
	Mount string
	// Timeout bounds each request. Default 5s.
	Timeout time.Duration
	// Retries is extra attempts after a transient failure. Default 2.
	Retries int
}

// Client makes the Transit calls a signer needs. Safe for concurrent use.
type Client struct {
	base     *url.URL
	roleID   string
	secretID string
	mount    string
	retries  int
	http     *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
	logins  singleflight.Group
}

const renewMargin = time.Minute

func clientErr(op string) oops.OopsErrorBuilder {
	return oops.In(pkgErrors.DomainKeyService).Tags("openbao").With(pkgErrors.AttrOperation, op)
}

// New checks cfg and builds a client. Nothing is sent until the first call.
func New(cfg Config) (*Client, error) {
	errb := clientErr("new_client").Code(pkgErrors.CodeInvalidConfig)
	base, err := url.Parse(strings.TrimRight(cfg.Address, "/"))
	if err != nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") {
		return nil, errb.Errorf("OpenBao address must be an http(s) URL")
	}
	if base.Scheme == "http" && !loopback(base.Hostname()) {
		return nil, errb.With("host", base.Hostname()).Errorf("OpenBao address must use https unless it is a loopback host")
	}
	secretID := cfg.SecretID
	if cfg.SecretIDFile != "" {
		if secretID != "" {
			return nil, errb.Errorf("set the OpenBao secret ID or its file, not both")
		}
		raw, err := os.ReadFile(cfg.SecretIDFile)
		if err != nil {
			return nil, errb.Wrapf(err, "could not read OpenBao secret ID file")
		}
		secretID = strings.TrimSpace(string(raw))
	}
	if cfg.RoleID == "" || secretID == "" {
		return nil, errb.Errorf("OpenBao role ID and secret ID are required")
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS13}
	if cfg.CACertFile != "" {
		pem, err := os.ReadFile(cfg.CACertFile)
		if err != nil {
			return nil, errb.Wrapf(err, "could not read OpenBao CA certificate")
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errb.Errorf("OpenBao CA certificate file holds no certificate")
		}
		tlsCfg.RootCAs = pool
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	retries := cfg.Retries
	if retries < 0 {
		retries = 0
	} else if cfg.Retries == 0 {
		retries = 2
	}
	mount := strings.Trim(cfg.Mount, "/")
	if mount == "" {
		mount = "transit"
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsCfg
	return &Client{
		base:     base,
		roleID:   cfg.RoleID,
		secretID: secretID,
		mount:    mount,
		retries:  retries,
		http:     &http.Client{Timeout: timeout, Transport: transport},
	}, nil
}

// Key is one version of a Transit key and the Stellar address it is.
type Key struct {
	Name    string
	Version int
	Address string
}

// LatestKey returns a key's newest version and its address. found is false
// when the key does not exist.
func (c *Client) LatestKey(ctx context.Context, name string) (key Key, found bool, err error) {
	errb := clientErr("read_key").With(pkgErrors.AttrKeyName, name)
	var data struct {
		Type                 string `json:"type"`
		Exportable           bool   `json:"exportable"`
		AllowPlaintextBackup bool   `json:"allow_plaintext_backup"`
		LatestVersion        int    `json:"latest_version"`
		Keys                 map[string]struct {
			PublicKey string `json:"public_key"`
		} `json:"keys"`
	}
	status, err := c.call(ctx, http.MethodGet, c.mount+"/keys/"+url.PathEscape(name), nil, &data)
	if status == http.StatusNotFound {
		return Key{}, false, nil
	}
	if err != nil {
		return Key{}, false, err
	}
	if data.Type != "ed25519" {
		return Key{}, false, errb.Code(pkgErrors.CodeInvalidConfig).With("key_type", data.Type).Errorf("key is not ed25519")
	}
	if data.Exportable || data.AllowPlaintextBackup {
		return Key{}, false, errb.Code(pkgErrors.CodeInvalidConfig).
			With("exportable", data.Exportable, "allow_plaintext_backup", data.AllowPlaintextBackup).
			Errorf("key can leave OpenBao; re-import it as non-exportable")
	}
	if data.LatestVersion < 1 {
		return Key{}, false, errb.Code(pkgErrors.CodeIncompleteResponse).Errorf("key has no usable version")
	}
	v, ok := data.Keys[strconv.Itoa(data.LatestVersion)]
	if !ok {
		return Key{}, false, errb.Code(pkgErrors.CodeIncompleteResponse).Errorf("key version has no public key")
	}
	raw, err := base64.StdEncoding.DecodeString(v.PublicKey)
	if err != nil || len(raw) != 32 {
		return Key{}, false, errb.Code(pkgErrors.CodeDecodeFailed).Errorf("key version public key is not 32 bytes of base64")
	}
	addr, err := strkey.Encode(strkey.VersionByteAccountID, raw)
	if err != nil {
		return Key{}, false, errb.Code(pkgErrors.CodeEncodeFailed).Wrapf(err, "could not encode address")
	}
	return Key{Name: name, Version: data.LatestVersion, Address: addr}, true, nil
}

// Sign signs input with one version of a key. The version is always explicit:
// each version is a different keypair.
func (c *Client) Sign(ctx context.Context, name string, version int, input []byte) ([]byte, error) {
	errb := clientErr("sign").With(pkgErrors.AttrKeyName, name)
	body := map[string]any{
		"input":       base64.StdEncoding.EncodeToString(input),
		"key_version": version,
	}
	var data struct {
		Signature  string `json:"signature"`
		KeyVersion int    `json:"key_version"`
	}
	if _, err := c.call(ctx, http.MethodPost, c.mount+"/sign/"+url.PathEscape(name), body, &data); err != nil {
		return nil, err
	}
	prefix := fmt.Sprintf("vault:v%d:", version)
	if data.KeyVersion != version || !strings.HasPrefix(data.Signature, prefix) {
		return nil, errb.Code(pkgErrors.CodeSignFailed).With("key_version", data.KeyVersion).
			Errorf("OpenBao signed with a different key version")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(data.Signature, prefix))
	if err != nil || len(sig) != 64 {
		return nil, errb.Code(pkgErrors.CodeDecodeFailed).Errorf("signature is not 64 bytes of base64")
	}
	return sig, nil
}

func (c *Client) call(ctx context.Context, method, path string, body, out any) (int, error) {
	errb := clientErr("request").With("path", path)
	token, err := c.currentToken(ctx)
	if err != nil {
		return 0, err
	}
	status, raw, err := c.send(ctx, method, path, body, token)
	if err == nil && status == http.StatusForbidden {
		c.dropToken(token)
		if token, err = c.currentToken(ctx); err != nil {
			return 0, err
		}
		status, raw, err = c.send(ctx, method, path, body, token)
	}
	if err != nil {
		return 0, err
	}
	if status < 200 || status > 299 {
		return status, errb.Code(pkgErrors.CodeHTTPError).With(pkgErrors.AttrStatusCode, status).
			With("openbao_errors", openBaoErrors(raw)).Errorf("OpenBao refused the request")
	}
	if out == nil {
		return status, nil
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope.Data) == 0 {
		return status, errb.Code(pkgErrors.CodeDecodeFailed).Errorf("OpenBao response has no data")
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return status, errb.Code(pkgErrors.CodeDecodeFailed).Wrapf(err, "could not decode OpenBao response")
	}
	return status, nil
}

func (c *Client) currentToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.token != "" && time.Now().Before(c.expires.Add(-renewMargin)) {
		token := c.token
		c.mu.Unlock()
		return token, nil
	}
	c.mu.Unlock()

	result := c.logins.DoChan("login", func() (any, error) {
		return c.login(context.WithoutCancel(ctx))
	})
	select {
	case <-ctx.Done():
		return "", clientErr("login").Code(pkgErrors.CodeTransportFailed).Wrapf(ctx.Err(), "gave up waiting for OpenBao login")
	case r := <-result:
		if r.Err != nil {
			return "", r.Err
		}
		return r.Val.(string), nil
	}
}

func (c *Client) login(ctx context.Context) (string, error) {
	errb := clientErr("login")
	status, raw, err := c.send(ctx, http.MethodPost, "auth/approle/login",
		map[string]string{"role_id": c.roleID, "secret_id": c.secretID}, "")
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", errb.Code(pkgErrors.CodeUnauthorized).With(pkgErrors.AttrStatusCode, status).
			With("openbao_errors", openBaoErrors(raw)).Errorf("OpenBao AppRole login refused")
	}
	var resp struct {
		Auth *struct {
			ClientToken   string `json:"client_token"`
			LeaseDuration int    `json:"lease_duration"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Auth == nil || resp.Auth.ClientToken == "" {
		return "", errb.Code(pkgErrors.CodeDecodeFailed).Errorf("OpenBao login response has no token")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = resp.Auth.ClientToken
	c.expires = time.Now().Add(time.Duration(resp.Auth.LeaseDuration) * time.Second)
	return c.token, nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// openBaoErrors returns the reasons OpenBao gave for refusing a request. They
// never hold secrets.
func openBaoErrors(raw []byte) string {
	var body struct {
		Errors []string `json:"errors"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return ""
	}
	msg := strings.Join(body.Errors, "; ")
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return msg
}

func (c *Client) dropToken(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == token {
		c.token = ""
	}
}

func retryable(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func (c *Client) send(ctx context.Context, method, path string, body any, token string) (int, []byte, error) {
	errb := clientErr("request").With("path", path)
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return 0, nil, errb.Code(pkgErrors.CodeEncodeFailed).Wrapf(err, "could not encode request")
		}
	}
	target := c.base.JoinPath("v1", path).String()
	var lastErr error
	for attempt := 0; attempt <= c.retries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return 0, nil, errb.Code(pkgErrors.CodeTransportFailed).Wrapf(ctx.Err(), "gave up waiting for OpenBao")
			case <-time.After(time.Duration(attempt) * 200 * time.Millisecond):
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
		if err != nil {
			return 0, nil, errb.Code(pkgErrors.CodeBuildFailed).Wrapf(err, "could not build request")
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("X-Vault-Token", token)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			lastErr = errb.Code(pkgErrors.CodeTransportFailed).Wrapf(err, "could not reach OpenBao")
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if err != nil {
			lastErr = errb.Code(pkgErrors.CodeTransportFailed).Wrapf(err, "could not read OpenBao response")
			continue
		}
		if retryable(resp.StatusCode) {
			lastErr = errb.Code(pkgErrors.CodeHTTPError).With(pkgErrors.AttrStatusCode, resp.StatusCode).
				Errorf("OpenBao is unavailable")
			continue
		}
		return resp.StatusCode, raw, nil
	}
	return 0, nil, lastErr
}
