package nirium

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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
)

func testAcceptance() attest.Acceptance {
	return attest.NewAcceptance("MV7Q2K9XA", "Max APR 36%. Repay at most KES 1,030 by 10/01.\n1. Accept",
		"loan_terms/en/0123456789ab", "en", 100000, "KES", 30, 103000,
		time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC))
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

func newRecorder(t *testing.T, url string, kp *keypair.Full) *Recorder {
	t.Helper()
	r, err := New(Config{BaseURL: url, SecretKey: kp.Seed()})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRecordAcceptanceSuccess(t *testing.T) {
	var calls atomic.Int32
	srv := node(t, &calls, okReply)
	defer srv.Close()
	kp := newKey(t)
	a := testAcceptance()

	got, err := newRecorder(t, srv.URL, kp).RecordAcceptance(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := a.SHA256()
	sum := sha256.Sum256(got.Record)
	switch {
	case got.RecordSHA256 != want || hex.EncodeToString(sum[:]) != want:
		t.Errorf("record hash = %s, want %s", got.RecordSHA256, want)
	case got.Signer != kp.Address():
		t.Errorf("signer = %s, want %s", got.Signer, kp.Address())
	case got.Reference == "" || got.Provider != ProviderName:
		t.Errorf("receipt = %+v", got)
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1", calls.Load())
	}
}

func TestRecordAcceptanceRepeatedCallIsStable(t *testing.T) {
	var calls atomic.Int32
	srv := node(t, &calls, okReply)
	defer srv.Close()
	r := newRecorder(t, srv.URL, newKey(t))

	first, err := r.RecordAcceptance(context.Background(), testAcceptance())
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.RecordAcceptance(context.Background(), testAcceptance())
	if err != nil {
		t.Fatal(err)
	}
	if first.RecordSHA256 != second.RecordSHA256 || first.Reference != second.Reference {
		t.Errorf("same acceptance gave different receipts: %+v vs %+v", first, second)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d, want one per call and no retries", calls.Load())
	}
}

func TestRecordAcceptanceErrors(t *testing.T) {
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
			_, err := newRecorder(t, srv.URL, newKey(t)).RecordAcceptance(context.Background(), testAcceptance())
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

func TestRecordAcceptanceInvalidRecordNeverCallsNode(t *testing.T) {
	var calls atomic.Int32
	srv := node(t, &calls, okReply)
	defer srv.Close()
	a := testAcceptance()
	a.LoanReference = ""
	_, err := newRecorder(t, srv.URL, newKey(t)).RecordAcceptance(context.Background(), a)
	if !errors.Is(err, attest.ErrInvalidAcceptance) {
		t.Fatalf("err = %v, want ErrInvalidAcceptance", err)
	}
	if calls.Load() != 0 {
		t.Errorf("node was called for an invalid record")
	}
}

func TestRecordAcceptanceTimeout(t *testing.T) {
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
	_, err := newRecorder(t, srv.URL, newKey(t)).RecordAcceptance(ctx, testAcceptance())
	var oe oops.OopsError
	if !errors.As(err, &oe) || oe.Code() != pkgErrors.CodeTransportFailed {
		t.Fatalf("err = %v, want transport_failed", err)
	}
}

func TestNewConfig(t *testing.T) {
	seed := newKey(t).Seed()
	cases := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"testnet default node", Config{SecretKey: seed}, true},
		{"mainnet without opt-in", Config{SecretKey: seed, Mainnet: true, BaseURL: "https://node.example"}, false},
		{"mainnet without url", Config{SecretKey: seed, Mainnet: true, AllowMainnet: true}, false},
		{"mainnet with both", Config{SecretKey: seed, Mainnet: true, AllowMainnet: true, BaseURL: "https://node.example"}, true},
		{"public key instead of seed", Config{SecretKey: newKey(t).Address()}, false},
		{"empty key", Config{}, false},
		{"plain http", Config{SecretKey: seed, BaseURL: "http://node.example"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := New(tc.cfg)
			if (err == nil) != tc.ok {
				t.Fatalf("New() err = %v, want ok=%v", err, tc.ok)
			}
			if tc.ok && tc.cfg.BaseURL == "" && r.baseURL != TestnetNodeURL {
				t.Errorf("baseURL = %s, want the testnet node", r.baseURL)
			}
		})
	}
}
