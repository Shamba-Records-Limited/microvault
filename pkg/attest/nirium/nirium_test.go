package nirium

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samber/oops"
	"github.com/stellar/go-stellar-sdk/keypair"

	"github.com/Shamba-Records-Limited/microvault/pkg/attest"
	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys/keystest"
)

const testTag = "microvault-loan-acceptance-v1"

func testRecord() attest.Record {
	return attest.NewRecord([]byte(`{"version":"microvault-loan-acceptance-v1","loanReference":"MV7Q2K9XA"}`), testTag)
}

func newKey(t *testing.T) *keypair.Full {
	t.Helper()
	kp, err := keypair.Random()
	if err != nil {
		t.Fatal(err)
	}
	return kp
}

// node is a fake Nirium node that checks the request the way the real one does.
func node(t *testing.T, calls *atomic.Int32, reply func(w http.ResponseWriter, req logRequest)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/audit/log" {
			http.Error(w, "wrong route", http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var req logRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		// Only the hash, tag and signature may reach the node.
		var keys map[string]json.RawMessage
		_ = json.Unmarshal(raw, &keys)
		if len(keys) != 3 {
			t.Errorf("request carries %d top-level fields, want hash, tag and agent only: %s", len(keys), raw)
		}
		sig, _ := base64.StdEncoding.DecodeString(req.Agent.Signature)
		pub, err := keypair.ParseAddress(req.Agent.Key)
		if err != nil || pub.Verify([]byte("nirium-audit-v1:"+req.Hash), sig) != nil {
			http.Error(w, `{"error":"CRYPTO_CURVE_VALIDATION_FAILED"}`, http.StatusBadRequest)
			return
		}
		reply(w, req)
	}))
}

func okReply(w http.ResponseWriter, req logRequest) {
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"cid": "Qm" + req.Hash[:44], "attestedBy": req.Agent.Key, "content_sha256": req.Hash,
	})
}

func newAttester(t *testing.T, url string, kp *keypair.Full) *Attester {
	t.Helper()
	p, err := New(Config{BaseURL: url, Signer: keystest.Signer(kp.Seed())})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAttestSuccess(t *testing.T) {
	var calls atomic.Int32
	var sent logRequest
	srv := node(t, &calls, func(w http.ResponseWriter, req logRequest) {
		sent = req
		okReply(w, req)
	})
	defer srv.Close()
	kp := newKey(t)
	rec := testRecord()

	p := newAttester(t, srv.URL, kp)
	got, err := p.Attest(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case sent.Hash != rec.SHA256 || sent.Tag != testTag:
		t.Errorf("sent hash %s tag %s, want %s %s", sent.Hash, sent.Tag, rec.SHA256, testTag)
	case got.Signer != kp.Address() || p.Signer() != kp.Address():
		t.Errorf("signer = %s, want %s", got.Signer, kp.Address())
	case got.CID == "" || got.Provider != ProviderName || p.Name() != ProviderName || got.AttestedAt.IsZero():
		t.Errorf("receipt = %+v", got)
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1", calls.Load())
	}
}

func TestAttestRepeatedCallIsStable(t *testing.T) {
	var calls atomic.Int32
	srv := node(t, &calls, okReply)
	defer srv.Close()
	p := newAttester(t, srv.URL, newKey(t))

	first, err := p.Attest(context.Background(), testRecord())
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.Attest(context.Background(), testRecord())
	if err != nil {
		t.Fatal(err)
	}
	if first.CID != second.CID {
		t.Errorf("same record gave different CIDs: %s vs %s", first.CID, second.CID)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d, want one per call and no retries", calls.Load())
	}
}

func TestAttestErrors(t *testing.T) {
	cases := []struct {
		name string
		code string
		resp func(w http.ResponseWriter, req logRequest)
	}{
		{"rejected", pkgErrors.CodeTransactionRejected, func(w http.ResponseWriter, _ logRequest) {
			http.Error(w, `{"error":"bad hash"}`, http.StatusBadRequest)
		}},
		{"rate limited", pkgErrors.CodeRateLimited, func(w http.ResponseWriter, _ logRequest) {
			w.WriteHeader(http.StatusTooManyRequests)
		}},
		{"unavailable", pkgErrors.CodeHTTPError, func(w http.ResponseWriter, _ logRequest) {
			w.WriteHeader(http.StatusBadGateway)
		}},
		{"malformed", pkgErrors.CodeDecodeFailed, func(w http.ResponseWriter, _ logRequest) {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("<html>"))
		}},
		{"no cid", pkgErrors.CodeIncompleteResponse, func(w http.ResponseWriter, req logRequest) {
			_ = json.NewEncoder(w).Encode(map[string]string{"attestedBy": req.Agent.Key})
		}},
		{"other signer", pkgErrors.CodeIncompleteResponse, func(w http.ResponseWriter, _ logRequest) {
			_ = json.NewEncoder(w).Encode(map[string]string{"cid": "QmX", "attestedBy": ""})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := node(t, &calls, tc.resp)
			defer srv.Close()
			_, err := newAttester(t, srv.URL, newKey(t)).Attest(context.Background(), testRecord())
			var oe oops.OopsError
			if !errors.As(err, &oe) || oe.Code() != tc.code {
				t.Fatalf("err = %v, want code %s", err, tc.code)
			}
			if calls.Load() != 1 {
				t.Errorf("calls = %d, want exactly 1", calls.Load())
			}
		})
	}
}

func TestAttestInvalidRecordNeverCallsNode(t *testing.T) {
	var calls atomic.Int32
	srv := node(t, &calls, okReply)
	defer srv.Close()
	_, err := newAttester(t, srv.URL, newKey(t)).Attest(context.Background(), attest.Record{SHA256: "abc", Tag: testTag})
	var oe oops.OopsError
	if !errors.As(err, &oe) || oe.Code() != pkgErrors.CodeInvalidRecord {
		t.Fatalf("err = %v, want invalid_record", err)
	}
	if calls.Load() != 0 {
		t.Errorf("node was called for an invalid record")
	}
}

func TestAttestTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release) // runs first, so Close never waits on the handler
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := newAttester(t, srv.URL, newKey(t)).Attest(ctx, testRecord())
	var oe oops.OopsError
	if !errors.As(err, &oe) || oe.Code() != pkgErrors.CodeTransportFailed {
		t.Fatalf("err = %v, want transport_failed", err)
	}
}

func TestNewConfig(t *testing.T) {
	seed := keystest.Signer(newKey(t).Seed())
	cases := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"testnet default node", Config{Signer: seed}, true},
		{"mainnet without opt-in", Config{Signer: seed, Mainnet: true, BaseURL: "https://node.example"}, false},
		{"mainnet without url", Config{Signer: seed, Mainnet: true, AllowMainnet: true}, false},
		{"mainnet with both", Config{Signer: seed, Mainnet: true, AllowMainnet: true, BaseURL: "https://node.example"}, true},
		{"empty key", Config{}, false},
		{"plain http", Config{Signer: seed, BaseURL: "http://node.example"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := New(tc.cfg)
			if (err == nil) != tc.ok {
				t.Fatalf("New() err = %v, want ok=%v", err, tc.ok)
			}
			if tc.ok && tc.cfg.BaseURL == "" && p.baseURL != TestnetNodeURL {
				t.Errorf("baseURL = %s, want the testnet node", p.baseURL)
			}
		})
	}
}
