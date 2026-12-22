//go:build nirium_sandbox

package nirium

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/Shamba-Records-Limited/microvault/pkg/keys/keystest"
	"github.com/stellar/go-stellar-sdk/keypair"
)

// TestSandboxAttest attests a sample record's hash on Nirium testnet.
// Run by hand: go test -tags nirium_sandbox -run Sandbox -v ./pkg/attest/nirium/
// NIRIUM_RECORD_SECRET_KEY is optional; a throwaway key is used without it.
func TestSandboxAttest(t *testing.T) {
	seed := os.Getenv("NIRIUM_RECORD_SECRET_KEY")
	if seed == "" {
		kp, err := keypair.Random()
		if err != nil {
			t.Fatal(err)
		}
		seed = kp.Seed()
	}
	p, err := New(Config{BaseURL: os.Getenv("NIRIUM_AUDIT_URL"), Signer: keystest.Signer(seed)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rec := testRecord()
	got, err := p.Attest(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("cid=%s sha256=%s signer=%s", got.CID, rec.SHA256, got.Signer)
	t.Logf("check: npx nirium-cli verify %s --hash %s --require-signature", got.CID, rec.SHA256)
}
