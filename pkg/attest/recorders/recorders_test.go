package recorders

import (
	"testing"

	"github.com/stellar/go-stellar-sdk/keypair"

	"github.com/Shamba-Records-Limited/microvault/pkg/config"
)

func TestNew(t *testing.T) {
	r, err := New(config.AttestConfig{}, false)
	if err != nil || r != nil {
		t.Fatalf("unset provider: r=%v err=%v, want nil, nil", r, err)
	}
	if _, err := New(config.AttestConfig{Provider: "other"}, false); err == nil {
		t.Error("unknown provider accepted")
	}
	kp, _ := keypair.Random()
	r, err = New(config.AttestConfig{Provider: "nirium", NiriumRecordSecretKey: kp.Seed()}, false)
	if err != nil || r == nil {
		t.Fatalf("nirium on testnet: r=%v err=%v", r, err)
	}
	if _, err := New(config.AttestConfig{Provider: "nirium", NiriumRecordSecretKey: kp.Seed()}, true); err == nil {
		t.Error("mainnet without ATTEST_ALLOW_MAINNET accepted")
	}
}
