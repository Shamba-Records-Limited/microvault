package auth

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/txnbuild"

	"github.com/Shamba-Records-Limited/microvault/pkg/config"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys/keystest"
)

const testPassphrase = "Test SDF Network ; September 2015"

// memStore is an in-memory ChallengeStore.
type memStore struct {
	m map[string]*Challenge

	// getErr models a store that cannot be read, as distinct from one that
	// simply has no such challenge.
	getErr error
}

func newMemStore() *memStore { return &memStore{m: map[string]*Challenge{}} }

func (s *memStore) Store(_ context.Context, id string, c *Challenge) error { s.m[id] = c; return nil }

func (s *memStore) Get(_ context.Context, id string) (*Challenge, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	c, ok := s.m[id]
	if !ok {
		// Store implementations must wrap the sentinel, which is what lets
		// callers tell an absent challenge from an unreachable store.
		return nil, fmt.Errorf("challenge %s: %w", id, ErrChallengeNotFound)
	}
	return c, nil
}
func (s *memStore) Delete(_ context.Context, id string) error { delete(s.m, id); return nil }

func newChallengeSvc(t *testing.T, store ChallengeStore) (ChallengeService, *keypair.Full) {
	t.Helper()
	admin, err := keypair.Random()
	if err != nil {
		t.Fatal(err)
	}
	server, err := keypair.Random()
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewChallengeService(
		&config.AuthConfig{ChallengeExpiration: 5 * time.Minute},
		&config.StellarConfig{
			AdminPublicKey:    admin.Address(),
			NetworkPassphrase: testPassphrase,
		},
		store,
		keystest.Signer(server.Seed()),
	)
	if err != nil {
		t.Fatalf("NewChallengeService: %v", err)
	}
	return svc, admin
}

// signChallenge countersigns a challenge the way a wallet would.
func signChallenge(t *testing.T, txB64 string, kp *keypair.Full) string {
	t.Helper()
	gtx, err := txnbuild.TransactionFromXDR(txB64)
	if err != nil {
		t.Fatal(err)
	}
	tx, ok := gtx.Transaction()
	if !ok {
		t.Fatal("not a simple transaction")
	}
	tx, err = tx.Sign(testPassphrase, kp)
	if err != nil {
		t.Fatal(err)
	}
	out, err := tx.Base64()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestNewChallengeService_NoServerKey(t *testing.T) {
	_, err := NewChallengeService(
		&config.AuthConfig{},
		&config.StellarConfig{},
		newMemStore(),
		nil,
	)
	if err == nil {
		t.Error("expected error without a server signing key")
	}
}

func TestNewChallengeService_RejectsSharedKey(t *testing.T) {
	kp, _ := keypair.Random()
	_, err := NewChallengeService(
		&config.AuthConfig{},
		&config.StellarConfig{
			AdminPublicKey:    kp.Address(),
			NetworkPassphrase: testPassphrase,
		},
		newMemStore(),
		keystest.Signer(kp.Seed()),
	)
	if err == nil {
		t.Error("expected error when the signing key is the admin key")
	}
}

func TestGenerateChallenge(t *testing.T) {
	store := newMemStore()
	svc, _ := newChallengeSvc(t, store)

	ch, err := svc.GenerateChallenge(t.Context())
	if err != nil {
		t.Fatalf("GenerateChallenge: %v", err)
	}
	if ch.ID == "" || ch.Transaction == "" {
		t.Error("challenge missing ID or transaction")
	}
	if store.m[ch.ID] == nil {
		t.Error("challenge not persisted to store")
	}
	// IDs are unique per call.
	ch2, _ := svc.GenerateChallenge(t.Context())
	if ch.ID == ch2.ID {
		t.Error("challenge IDs should be unique")
	}
}

func TestVerify_HappyPath(t *testing.T) {
	store := newMemStore()
	svc, admin := newChallengeSvc(t, store)

	ch, _ := svc.GenerateChallenge(t.Context())
	if err := svc.VerifySignedChallenge(t.Context(), ch.ID, signChallenge(t, ch.Transaction, admin)); err != nil {
		t.Fatalf("VerifySignedChallenge: %v", err)
	}
	// Single-use: the challenge is deleted after a successful verify.
	if store.m[ch.ID] != nil {
		t.Error("challenge should be deleted after verification (replay guard)")
	}
}

func TestVerify_RejectsUnsignedEcho(t *testing.T) {
	svc, _ := newChallengeSvc(t, newMemStore())

	ch, _ := svc.GenerateChallenge(t.Context())
	if err := svc.VerifySignedChallenge(t.Context(), ch.ID, ch.Transaction); !errors.Is(err, ErrInvalidSignature) {
		t.Errorf("err = %v, want ErrInvalidSignature", err)
	}
}

func TestVerify_RejectsForeignSigner(t *testing.T) {
	svc, _ := newChallengeSvc(t, newMemStore())
	attacker, _ := keypair.Random()

	ch, _ := svc.GenerateChallenge(t.Context())
	if err := svc.VerifySignedChallenge(t.Context(), ch.ID, signChallenge(t, ch.Transaction, attacker)); !errors.Is(err, ErrInvalidSignature) {
		t.Errorf("err = %v, want ErrInvalidSignature", err)
	}
}

// A store that cannot be read must not be reported as a missing challenge.
// Collapsing the two turned every Redis outage into a 404 for the caller.
func TestVerify_StoreFailureIsNotReportedAsNotFound(t *testing.T) {
	store := newMemStore()
	store.getErr = errors.New("redis: connection refused")
	svc, _ := newChallengeSvc(t, store)

	err := svc.VerifySignedChallenge(t.Context(), "any", "irrelevant")
	if err == nil {
		t.Fatal("expected an error")
	}
	if errors.Is(err, ErrChallengeNotFound) {
		t.Errorf("an unreachable store must not read as a missing challenge: %v", err)
	}
}

func TestVerify_NotFound(t *testing.T) {
	svc, _ := newChallengeSvc(t, newMemStore())
	if err := svc.VerifySignedChallenge(t.Context(), "missing", "irrelevant"); !errors.Is(err, ErrChallengeNotFound) {
		t.Errorf("err = %v, want ErrChallengeNotFound", err)
	}
}

func TestVerify_Expired(t *testing.T) {
	store := newMemStore()
	svc, _ := newChallengeSvc(t, store)
	store.m["exp"] = &Challenge{ID: "exp", Transaction: "x", ExpiresAt: time.Now().Add(-time.Minute)}
	if err := svc.VerifySignedChallenge(t.Context(), "exp", "x"); !errors.Is(err, ErrChallengeExpired) {
		t.Errorf("err = %v, want ErrChallengeExpired", err)
	}
}

func TestVerify_InvalidTransaction(t *testing.T) {
	svc, _ := newChallengeSvc(t, newMemStore())
	ch, _ := svc.GenerateChallenge(t.Context())
	if err := svc.VerifySignedChallenge(t.Context(), ch.ID, "not-valid-xdr"); !errors.Is(err, ErrInvalidTransaction) {
		t.Errorf("err = %v, want ErrInvalidTransaction", err)
	}
}

func TestVerify_TransactionMismatch(t *testing.T) {
	svc, _ := newChallengeSvc(t, newMemStore())
	ch1, _ := svc.GenerateChallenge(t.Context())
	ch2, _ := svc.GenerateChallenge(t.Context())
	// A valid tx from a different challenge has a different hash.
	if err := svc.VerifySignedChallenge(t.Context(), ch1.ID, ch2.Transaction); !errors.Is(err, ErrTransactionMismatch) {
		t.Errorf("err = %v, want ErrTransactionMismatch", err)
	}
}

func TestChallengeFor_TheNamedAccountMustSign(t *testing.T) {
	svc, admin := newChallengeSvc(t, newMemStore())
	operator, err := keypair.Random()
	if err != nil {
		t.Fatal(err)
	}

	c, err := svc.GenerateChallengeFor(context.Background(), operator.Address())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.VerifySignedChallengeFor(context.Background(), c.ID, signChallenge(t, c.Transaction, admin)); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("admin signing an operator's challenge: got %v, want ErrInvalidSignature", err)
	}

	c, err = svc.GenerateChallengeFor(context.Background(), operator.Address())
	if err != nil {
		t.Fatal(err)
	}
	signer, err := svc.VerifySignedChallengeFor(context.Background(), c.ID, signChallenge(t, c.Transaction, operator))
	if err != nil {
		t.Fatal(err)
	}
	if signer != operator.Address() {
		t.Errorf("signer = %s, want %s", signer, operator.Address())
	}
}

func TestChallengeFor_RejectsAnInvalidAccount(t *testing.T) {
	svc, _ := newChallengeSvc(t, newMemStore())
	if _, err := svc.GenerateChallengeFor(context.Background(), "not-an-address"); err == nil {
		t.Fatal("expected an error for an invalid account")
	}
}
