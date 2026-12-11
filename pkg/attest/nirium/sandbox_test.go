//go:build nirium_sandbox

package nirium

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"
)

// TestSandboxRecordAcceptance anchors a sample record on Nirium testnet.
// Run by hand: go test -tags nirium_sandbox -run Sandbox -v ./pkg/attest/nirium/
// NIRIUM_RECORD_SECRET_KEY is optional; a throwaway key is used without it.
func TestSandboxRecordAcceptance(t *testing.T) {
	seed := os.Getenv("NIRIUM_RECORD_SECRET_KEY")
	if seed == "" {
		kp, err := keypair.Random()
		if err != nil {
			t.Fatal(err)
		}
		seed = kp.Seed()
	}
	r, err := New(Config{BaseURL: os.Getenv("NIRIUM_AUDIT_URL"), SecretKey: seed})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := r.RecordAcceptance(ctx, testAcceptance())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("cid=%s sha256=%s signer=%s", got.Reference, got.RecordSHA256, got.Signer)
	t.Logf("record=%s", got.Record)
	t.Logf("check: npx nirium-cli verify %s --hash %s --require-signature", got.Reference, got.RecordSHA256)
}
