package openbao

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newFakeKV(t *testing.T, entries map[string]map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/approle/login" {
			writeJSON(w, map[string]any{"auth": map[string]any{"client_token": "tok", "lease_duration": 3600}})
			return
		}
		if r.Header.Get("X-Vault-Token") != "tok" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		key := strings.TrimPrefix(r.URL.EscapedPath(), "/v1/secret/")
		entry, exists := entries[key]
		ok := strings.HasPrefix(key, "data/") || strings.HasPrefix(key, "metadata/")
		if r.Method != http.MethodGet || !ok || !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{"data": entry})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestReadKV(t *testing.T) {
	srv := newFakeKV(t, map[string]map[string]any{
		"data/chipper": {
			"data":     map[string]any{"CHIPPER_API_KEY": "ck", "CHIPPER_WEBHOOK_SECRET": "cw"},
			"metadata": map[string]any{"version": 3},
		},
		"data/deleted": {
			"data":     nil,
			"metadata": map[string]any{"version": 2, "deletion_time": "2026-12-21T10:00:00Z"},
		},
		"data/numeric": {
			"data":     map[string]any{"CHIPPER_API_KEY": 12},
			"metadata": map[string]any{"version": 1},
		},
		"data/dub": {
			"data":     map[string]any{"DUB_API_KEY": "sk"},
			"metadata": map[string]any{"version": 1},
		},
	})
	c := newTestClient(t, srv.URL)
	ctx := context.Background()

	s, found, err := c.ReadKV(ctx, "secret", "chipper")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, Secret{Path: "chipper", Version: 3, Fields: map[string]string{"CHIPPER_API_KEY": "ck", "CHIPPER_WEBHOOK_SECRET": "cw"}}, s)

	s, found, err = c.ReadKV(ctx, "/secret/", "dub")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "sk", s.Fields["DUB_API_KEY"])

	_, found, err = c.ReadKV(ctx, "secret", "missing")
	require.NoError(t, err)
	assert.False(t, found)

	_, found, err = c.ReadKV(ctx, "secret", "deleted")
	require.NoError(t, err)
	assert.False(t, found, "a deleted latest version is not found")

	_, _, err = c.ReadKV(ctx, "secret", "numeric")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "12")

	for _, bad := range []struct{ mount, path string }{{"", "chipper"}, {"secret", ""}, {"secret", "../sys"}} {
		_, _, err := c.ReadKV(ctx, bad.mount, bad.path)
		assert.Error(t, err, "%q %q", bad.mount, bad.path)
	}
}

func TestKVExists(t *testing.T) {
	live := map[string]any{"current_version": 2, "versions": map[string]any{
		"1": map[string]any{"deletion_time": "", "destroyed": false},
		"2": map[string]any{"deletion_time": "", "destroyed": false},
	}}
	deleted := map[string]any{"current_version": 2, "versions": map[string]any{
		"2": map[string]any{"deletion_time": "2026-12-21T10:00:00Z", "destroyed": false},
	}}
	destroyed := map[string]any{"current_version": 1, "versions": map[string]any{
		"1": map[string]any{"deletion_time": "", "destroyed": true},
	}}
	c := newTestClient(t, newFakeKV(t, map[string]map[string]any{
		"metadata/chipper": live, "metadata/deleted": deleted, "metadata/destroyed": destroyed,
	}).URL)
	ctx := context.Background()
	for path, want := range map[string]bool{"chipper": true, "deleted": false, "destroyed": false, "missing": false} {
		got, err := c.KVExists(ctx, "secret", path)
		require.NoError(t, err, path)
		assert.Equal(t, want, got, path)
	}
	_, err := c.KVExists(ctx, "", "chipper")
	assert.Error(t, err)
}
