package attesters

import (
	"testing"

	"github.com/Shamba-Records-Limited/microvault/pkg/config"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys/keystest"
)

func TestNew(t *testing.T) {
	p, err := New(config.AttestationConfig{}, false, nil)
	if err != nil || p != nil {
		t.Fatalf("unset provider: p=%v err=%v, want nil, nil", p, err)
	}
	if _, err := New(config.AttestationConfig{Provider: "other"}, false, nil); err == nil {
		t.Error("unknown provider accepted")
	}
	key := keystest.Random()
	p, err = New(config.AttestationConfig{Provider: "nirium"}, false, key)
	if err != nil || p == nil || p.Name() != "nirium" {
		t.Fatalf("nirium on testnet: p=%v err=%v", p, err)
	}
	if _, err := New(config.AttestationConfig{Provider: "nirium"}, true, key); err == nil {
		t.Error("mainnet without ATTESTATION_ALLOW_MAINNET accepted")
	}
	if _, err := New(config.AttestationConfig{Provider: "nirium"}, false, nil); err == nil {
		t.Error("nirium without a record key accepted")
	}
}
