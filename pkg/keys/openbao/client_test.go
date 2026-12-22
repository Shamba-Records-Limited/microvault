package openbao

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/samber/oops"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/network"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys"
)

type fakeTransit struct {
	mu          sync.Mutex
	kp          *keypair.Full
	keyName     string
	exportable  bool
	version     int
	signVersion int
	logins      int
	signs       int
	failNext    []int
	forbidNext  bool
	lastInput   []byte
}

func newFakeTransit(t *testing.T) (*fakeTransit, *httptest.Server) {
	t.Helper()
	f := &fakeTransit{kp: keypair.MustRandom(), keyName: "treasury", version: 1}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeTransit) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.failNext) > 0 {
		code := f.failNext[0]
		f.failNext = f.failNext[1:]
		w.WriteHeader(code)
		return
	}
	switch {
	case r.URL.Path == "/v1/auth/approle/login":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["role_id"] != "role" || body["secret_id"] != "secret" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.logins++
		writeJSON(w, map[string]any{"auth": map[string]any{"client_token": fmt.Sprintf("tok-%d", f.logins), "lease_duration": 3600}})
	case r.Header.Get("X-Vault-Token") != fmt.Sprintf("tok-%d", f.logins):
		w.WriteHeader(http.StatusForbidden)
	case f.forbidNext:
		f.forbidNext = false
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/transit/keys/"+f.keyName:
		raw := strkey.MustDecode(strkey.VersionByteAccountID, f.kp.Address())
		writeJSON(w, map[string]any{"data": map[string]any{
			"type":           "ed25519",
			"exportable":     f.exportable,
			"latest_version": f.version,
			"keys": map[string]any{
				fmt.Sprint(f.version): map[string]any{"public_key": base64.StdEncoding.EncodeToString(raw)},
			},
		}})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/transit/keys/"):
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/transit/sign/"+f.keyName:
		var body struct {
			Input      string `json:"input"`
			KeyVersion int    `json:"key_version"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		input, _ := base64.StdEncoding.DecodeString(body.Input)
		f.lastInput = input
		f.signs++
		v := body.KeyVersion
		if f.signVersion != 0 {
			v = f.signVersion
		}
		sig, _ := f.kp.Sign(input)
		writeJSON(w, map[string]any{"data": map[string]any{
			"signature":   fmt.Sprintf("vault:v%d:%s", v, base64.StdEncoding.EncodeToString(sig)),
			"key_version": v,
		}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func newTestClient(t *testing.T, url string) *Client {
	t.Helper()
	c, err := New(Config{Address: url, RoleID: "role", SecretID: "secret", Retries: 2})
	require.NoError(t, err)
	return c
}

func TestLatestKey_ReadsAddress(t *testing.T) {
	f, srv := newFakeTransit(t)
	c := newTestClient(t, srv.URL)

	key, found, err := c.LatestKey(context.Background(), "treasury")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, Key{Name: "treasury", Version: 1, Address: f.kp.Address()}, key)

	_, found, err = c.LatestKey(context.Background(), "missing")
	require.NoError(t, err)
	assert.False(t, found)
}

func TestSigner_MatchesInMemorySignature(t *testing.T) {
	f, srv := newFakeTransit(t)
	c := newTestClient(t, srv.URL)
	key, _, err := c.LatestKey(context.Background(), "treasury")
	require.NoError(t, err)
	s := NewSigner(c, key)

	tx, err := txnbuild.NewTransaction(txnbuild.TransactionParams{
		SourceAccount:        &txnbuild.SimpleAccount{AccountID: f.kp.Address(), Sequence: 1},
		IncrementSequenceNum: true,
		BaseFee:              txnbuild.MinBaseFee,
		Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewInfiniteTimeout()},
		Operations:           []txnbuild.Operation{&txnbuild.BumpSequence{BumpTo: 2}},
	})
	require.NoError(t, err)

	got, err := keys.SignTx(context.Background(), tx, network.TestNetworkPassphrase, s)
	require.NoError(t, err)
	want, err := tx.Sign(network.TestNetworkPassphrase, f.kp)
	require.NoError(t, err)
	assert.Equal(t, want.Signatures(), got.Signatures())

	hash, err := tx.Hash(network.TestNetworkPassphrase)
	require.NoError(t, err)
	assert.Equal(t, hash[:], f.lastInput, "the transaction hash is what gets signed")
}

func TestSign_RefusesOtherKeyVersion(t *testing.T) {
	f, srv := newFakeTransit(t)
	f.signVersion = 2
	c := newTestClient(t, srv.URL)

	_, err := c.Sign(context.Background(), "treasury", 1, []byte("x"))

	var oe oops.OopsError
	require.ErrorAs(t, err, &oe)
	assert.Equal(t, pkgErrors.CodeSignFailed, oe.Code())
}

func TestSign_RetriesTransientFailures(t *testing.T) {
	f, srv := newFakeTransit(t)
	c := newTestClient(t, srv.URL)
	_, _, err := c.LatestKey(context.Background(), "treasury")
	require.NoError(t, err)

	f.mu.Lock()
	f.failNext = []int{http.StatusServiceUnavailable, http.StatusBadGateway}
	f.mu.Unlock()

	_, err = c.Sign(context.Background(), "treasury", 1, []byte("x"))
	require.NoError(t, err)
	assert.Equal(t, 1, f.signs)
}

func TestSign_FailsClosedAfterRetries(t *testing.T) {
	f, srv := newFakeTransit(t)
	c := newTestClient(t, srv.URL)
	_, _, err := c.LatestKey(context.Background(), "treasury")
	require.NoError(t, err)

	f.mu.Lock()
	f.failNext = []int{503, 503, 503}
	f.mu.Unlock()

	_, err = c.Sign(context.Background(), "treasury", 1, []byte("x"))
	require.Error(t, err)
	assert.Zero(t, f.signs)
}

func TestSign_DoesNotRetryClientErrors(t *testing.T) {
	f, srv := newFakeTransit(t)
	c := newTestClient(t, srv.URL)
	_, _, err := c.LatestKey(context.Background(), "treasury")
	require.NoError(t, err)

	f.mu.Lock()
	f.failNext = []int{http.StatusBadRequest, http.StatusServiceUnavailable}
	f.mu.Unlock()

	_, err = c.Sign(context.Background(), "treasury", 1, []byte("x"))
	require.Error(t, err)
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Len(t, f.failNext, 1, "a 400 is not retried")
}

func TestCall_LogsInAgainAfterForbidden(t *testing.T) {
	f, srv := newFakeTransit(t)
	c := newTestClient(t, srv.URL)
	_, _, err := c.LatestKey(context.Background(), "treasury")
	require.NoError(t, err)

	f.mu.Lock()
	f.forbidNext = true
	f.mu.Unlock()

	_, err = c.Sign(context.Background(), "treasury", 1, []byte("x"))
	require.NoError(t, err)
	assert.Equal(t, 2, f.logins)
}

func TestLogin_RefusedCredentials(t *testing.T) {
	_, srv := newFakeTransit(t)
	c, err := New(Config{Address: srv.URL, RoleID: "role", SecretID: "wrong"})
	require.NoError(t, err)

	_, _, err = c.LatestKey(context.Background(), "treasury")

	var oe oops.OopsError
	require.ErrorAs(t, err, &oe)
	assert.Equal(t, pkgErrors.CodeUnauthorized, oe.Code())
}

func TestNew_RejectsBadConfig(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no address": {RoleID: "r", SecretID: "s"},
		"plain http": {Address: "http://openbao:8200", RoleID: "r", SecretID: "s"},
		"bad scheme": {Address: "ftp://x", RoleID: "r", SecretID: "s"},
		"no role":    {Address: "https://x", SecretID: "s"},
		"no secret":  {Address: "https://x", RoleID: "r"},
		"missing ca": {Address: "https://x", RoleID: "r", SecretID: "s", CACertFile: "/nonexistent/ca.crt"},
		"not a cert": {Address: "https://x", RoleID: "r", SecretID: "s", CACertFile: "client_test.go"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(cfg)
			require.Error(t, err)
		})
	}
}

func TestLatestKey_RefusesExportableKey(t *testing.T) {
	f, srv := newFakeTransit(t)
	f.exportable = true
	c := newTestClient(t, srv.URL)

	_, _, err := c.LatestKey(context.Background(), "treasury")

	var oe oops.OopsError
	require.ErrorAs(t, err, &oe)
	assert.Equal(t, pkgErrors.CodeInvalidConfig, oe.Code())
}

func TestNew_AllowsHTTPOnLoopback(t *testing.T) {
	for _, addr := range []string{"http://127.0.0.1:8200", "http://localhost:8200", "http://[::1]:8200"} {
		_, err := New(Config{Address: addr, RoleID: "r", SecretID: "s"})
		require.NoError(t, err, addr)
	}
}

func TestCurrentToken_ConcurrentCallersShareOneLogin(t *testing.T) {
	f, srv := newFakeTransit(t)
	c := newTestClient(t, srv.URL)

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			_, err := c.Sign(context.Background(), "treasury", 1, []byte("x"))
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.LessOrEqual(t, f.logins, 2)
	assert.Equal(t, 20, f.signs)
}

func TestCurrentToken_CallerCancelDoesNotWaitForLogin(t *testing.T) {
	_, srv := newFakeTransit(t)
	c := newTestClient(t, srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := c.Sign(ctx, "treasury", 1, []byte("x"))
	require.Error(t, err)
}

func TestNewReadsTheSecretIDFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		return p
	}
	base := Config{Address: "https://openbao:8200", RoleID: "microvault"}

	cfg := base
	cfg.SecretIDFile = write("good", "from-file\n")
	c, err := New(cfg)
	require.NoError(t, err)
	assert.Equal(t, "from-file", c.secretID)

	both := cfg
	both.SecretID = "from-env"
	empty, missing := base, base
	empty.SecretIDFile = write("empty", "\n")
	missing.SecretIDFile = filepath.Join(dir, "missing")
	for name, bad := range map[string]Config{"both": both, "empty": empty, "missing": missing, "directory": {Address: base.Address, RoleID: "microvault", SecretIDFile: dir}} {
		_, err := New(bad)
		assert.Error(t, err, name)
	}
}
