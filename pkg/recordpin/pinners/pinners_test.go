package pinners

import (
	"testing"

	"github.com/stellar/go-stellar-sdk/keypair"

	"github.com/Shamba-Records-Limited/microvault/pkg/config"
)

func TestNew(t *testing.T) {
	p, err := New(config.RecordPinningConfig{}, false)
	if err != nil || p != nil {
		t.Fatalf("unset provider: p=%v err=%v, want nil, nil", p, err)
	}
	if _, err := New(config.RecordPinningConfig{Provider: "other"}, false); err == nil {
		t.Error("unknown provider accepted")
	}
	kp, err := keypair.Random()
	if err != nil {
		t.Fatal(err)
	}
	p, err = New(config.RecordPinningConfig{Provider: "nirium", NiriumRecordSecretKey: kp.Seed()}, false)
	if err != nil || p == nil || p.Name() != "nirium" {
		t.Fatalf("nirium on testnet: p=%v err=%v", p, err)
	}
	if _, err := New(config.RecordPinningConfig{Provider: "nirium", NiriumRecordSecretKey: kp.Seed()}, true); err == nil {
		t.Error("mainnet without RECORD_PINNING_ALLOW_MAINNET accepted")
	}
}
