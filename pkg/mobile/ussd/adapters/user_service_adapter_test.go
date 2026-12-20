package adapters

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/samber/oops"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Shamba-Records-Limited/microvault/pkg/account"
	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
	"github.com/Shamba-Records-Limited/microvault/pkg/models"
	"github.com/Shamba-Records-Limited/microvault/pkg/stellar"
)

func newTestAdapter(t *testing.T) *UserServiceAdapter {
	t.Helper()
	return &UserServiceAdapter{
		walletConfig: WalletConfig{TreasuryPublicKey: keypair.MustRandom().Address(), EnableMultiSig: true,
			LowThreshold: 1, MediumThreshold: 1, HighThreshold: 1},
		logger: slog.New(slog.DiscardHandler),
	}
}

// fakeAccountService embeds the interface so only what these tests touch needs
// implementing; anything else panics loudly rather than returning a zero value.
type fakeAccountService struct {
	account.Service
	acct        *account.AccountResponse
	lookupErr   error
	chainWrites []string
	updateErr   error
	replaced    [][2]string
	replaceErr  error
}

func (f *fakeAccountService) ReplaceUncreatedAddress(_ context.Context, oldAddress, newAddress string) error {
	if f.replaceErr != nil {
		return f.replaceErr
	}
	f.replaced = append(f.replaced, [2]string{oldAddress, newAddress})
	return nil
}

func (f *fakeAccountService) GetByPublicKey(_ context.Context, _ string) (*account.AccountResponse, error) {
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	return f.acct, nil
}

func (f *fakeAccountService) UpdateChainStatus(_ context.Context, _, chainStatus string) error {
	if f.updateErr != nil {
		return f.updateErr
	}
	f.chainWrites = append(f.chainWrites, chainStatus)
	return nil
}

// fakeStellarService embeds the interface so only the two methods
// EnsureOnChainAccount touches need implementing; anything else panics loudly
// rather than silently returning a zero value.
type fakeStellarService struct {
	stellar.Service
	exists  bool
	checks  int
	created []stellar.CreateAccountRequest
}

func (f *fakeStellarService) AccountExists(_ context.Context, _ string) (bool, error) {
	f.checks++
	return f.exists, nil
}

func (f *fakeStellarService) CreateSponsoredAccount(_ context.Context, req stellar.CreateAccountRequest) error {
	f.created = append(f.created, req)
	return nil
}

// Creation keys are not kept, so a missing account is created at a new random
// address, stored before submission, and returned for the caller to use.
func TestEnsureOnChainAccount_CreatesMissingAccountAtNewAddress(t *testing.T) {
	a := newTestAdapter(t)
	fake := &fakeStellarService{exists: false}
	a.stellarService = fake
	accts := &fakeAccountService{
		acct: &account.AccountResponse{ID: "acct-1", ChainStatus: models.ChainStatusFailed},
	}
	a.accountService = accts

	const stored = "GSTORED"
	got, err := a.EnsureOnChainAccount(context.Background(), stored)
	require.NoError(t, err)

	require.Len(t, fake.created, 1, "missing account should have been created")
	created := fake.created[0].ChildKeypair.Address()
	assert.Equal(t, created, got, "caller must get the address that was created")
	assert.NotEqual(t, stored, got)
	assert.Equal(t, [][2]string{{stored, got}}, accts.replaced, "new address is stored before submission")
	assert.Equal(t, []string{models.ChainStatusConfirmed}, accts.chainWrites)
	require.NotNil(t, fake.created[0].MultiSigConfig)
	assert.Equal(t, uint32(0), fake.created[0].MultiSigConfig.ChildWeight)
	assert.Equal(t, a.walletConfig.TreasuryPublicKey, fake.created[0].MultiSigConfig.TreasurySigner)
}

// The new address must be stored before anything is submitted, or a crash
// leaves an account on-chain that no row points to.
func TestEnsureOnChainAccount_StoreFailureCreatesNothing(t *testing.T) {
	a := newTestAdapter(t)
	fake := &fakeStellarService{exists: false}
	a.stellarService = fake
	a.accountService = &fakeAccountService{
		acct:       &account.AccountResponse{ID: "acct-1", ChainStatus: models.ChainStatusPending},
		replaceErr: errors.New("db down"),
	}

	_, err := a.EnsureOnChainAccount(context.Background(), "GSTORED")

	require.Error(t, err)
	assert.Empty(t, fake.created)
}

// The common heal: a goroutine dropped by a restart left the row pending even
// though the account did land on-chain.
func TestEnsureOnChainAccount_ConfirmsPendingRowThatIsAlreadyOnChain(t *testing.T) {
	a := newTestAdapter(t)
	stell := &fakeStellarService{exists: true}
	a.stellarService = stell
	accts := &fakeAccountService{
		acct: &account.AccountResponse{ID: "acct-1", ChainStatus: models.ChainStatusPending},
	}
	a.accountService = accts

	got, err := a.EnsureOnChainAccount(context.Background(), "GABC")
	require.NoError(t, err)
	assert.Equal(t, "GABC", got)

	assert.Equal(t, []string{models.ChainStatusConfirmed}, accts.chainWrites)
	assert.Empty(t, stell.created, "account already exists; nothing to create")
}

func TestEnsureOnChainAccount_FailedRowAlreadyOnChainIsConflict(t *testing.T) {
	a := newTestAdapter(t)
	stell := &fakeStellarService{exists: true}
	a.stellarService = stell
	accts := &fakeAccountService{
		acct: &account.AccountResponse{ID: "acct-1", ChainStatus: models.ChainStatusFailed},
	}
	a.accountService = accts

	_, err := a.EnsureOnChainAccount(context.Background(), "GABC")

	require.ErrorIs(t, err, account.ErrDerivationConflict)
	assert.Equal(t, []string{models.ChainStatusConflict}, accts.chainWrites)
	assert.Empty(t, stell.created)
}

func TestEnsureOnChainAccount_AlreadyConfirmedSkipsRedundantWrite(t *testing.T) {
	a := newTestAdapter(t)
	a.stellarService = &fakeStellarService{exists: true}
	accts := &fakeAccountService{
		acct: &account.AccountResponse{ID: "acct-1", ChainStatus: models.ChainStatusConfirmed},
	}
	a.accountService = accts

	got, err := a.EnsureOnChainAccount(context.Background(), "GABC")
	require.NoError(t, err)
	assert.Equal(t, "GABC", got)

	assert.Empty(t, accts.chainWrites, "confirmed rows must not be rewritten every disbursement")
}

// Bookkeeping is best effort — the account genuinely exists at that point, so a
// failed status write must not fail the caller and block lending.
func TestEnsureOnChainAccount_BookkeepingFailureDoesNotFailCaller(t *testing.T) {
	a := newTestAdapter(t)
	a.stellarService = &fakeStellarService{exists: true}
	a.accountService = &fakeAccountService{
		acct:      &account.AccountResponse{ID: "acct-1", ChainStatus: models.ChainStatusPending},
		updateErr: errors.New("db down"),
	}

	_, err := a.EnsureOnChainAccount(context.Background(), "GABC")
	assert.NoError(t, err)
}

// A reused index derives an address that exists on-chain but belongs to
// another account. The existence check alone would confirm it and lend
// against a stranger's account, so the conflict gate runs first.
func TestEnsureOnChainAccount_RefusesConflictBeforeTheExistenceCheck(t *testing.T) {
	a := newTestAdapter(t)
	stell := &fakeStellarService{exists: true}
	a.stellarService = stell
	accts := &fakeAccountService{
		acct: &account.AccountResponse{ID: "acct-1", ChainStatus: models.ChainStatusConflict},
	}
	a.accountService = accts

	_, err := a.EnsureOnChainAccount(context.Background(), "GABC")

	require.Error(t, err)
	var oopsErr oops.OopsError
	require.ErrorAs(t, err, &oopsErr)
	assert.Equal(t, pkgErrors.CodeDerivationIndexReused, oopsErr.Code())
	assert.ErrorIs(t, err, account.ErrDerivationConflict)
	assert.Zero(t, stell.checks, "a conflict must not reach the existence check")
	assert.Empty(t, stell.created)
	assert.Empty(t, accts.chainWrites, "a conflict is never confirmed")
}

// The gate fails closed: without the row there is no way to tell a conflict
// from a healthy account, and cancelling one loan beats lending blind.
func TestEnsureOnChainAccount_AccountLookupFailureRefuses(t *testing.T) {
	a := newTestAdapter(t)
	stell := &fakeStellarService{exists: true}
	a.stellarService = stell
	a.accountService = &fakeAccountService{lookupErr: errors.New("db down")}

	_, err := a.EnsureOnChainAccount(context.Background(), "GABC")

	require.ErrorIs(t, err, account.ErrChainCheckUnavailable)
	assert.Zero(t, stell.checks)
}

// fakeAlertService records ops alerts so a test can assert one was raised.
type fakeAlertService struct {
	subjects []string
}

func (f *fakeAlertService) AlertOps(_ context.Context, subject, _ string) error {
	f.subjects = append(f.subjects, subject)
	return nil
}

// scriptedStellarService returns a queued error per CreateSponsoredAccount
// call, so a test can pin how many attempts a given rejection is worth.
type scriptedStellarService struct {
	stellar.Service
	exists    bool
	existsErr error
	errs      []error
	calls     int
}

func (f *scriptedStellarService) AccountExists(_ context.Context, _ string) (bool, error) {
	return f.exists, f.existsErr
}

func (f *scriptedStellarService) CreateSponsoredAccount(_ context.Context, _ stellar.CreateAccountRequest) error {
	f.calls++
	if f.calls <= len(f.errs) {
		return f.errs[f.calls-1]
	}
	return nil
}

func newAsyncTestAdapter(t *testing.T, stellarSvc stellar.Service) (*UserServiceAdapter, *fakeAccountService, *fakeAlertService) {
	t.Helper()
	acctSvc := &fakeAccountService{}
	alerts := &fakeAlertService{}
	a := newTestAdapter(t)
	a.stellarService = stellarSvc
	a.accountService = acctSvc
	a.alerts = alerts
	a.sleep = func(time.Duration) {}
	return a, acctSvc, alerts
}

func testCreateAccountReq(t *testing.T) stellar.CreateAccountRequest {
	t.Helper()
	return stellar.CreateAccountRequest{ChildKeypair: keypair.MustRandom()}
}

// A permanent rejection is a property of the transaction, so the second and
// third attempts would build the same doomed envelope.
func TestCreateSponsoredAccountAsync_PermanentRejectionStopsAfterOneAttempt(t *testing.T) {
	rejected := oops.Wrap(stellar.ErrTransactionRejectedPermanent)
	svc := &scriptedStellarService{errs: []error{rejected, rejected, rejected}}
	a, acctSvc, alerts := newAsyncTestAdapter(t, svc)

	a.createSponsoredAccountAsync(context.Background(), "user-1", "acct-1", testCreateAccountReq(t))

	assert.Equal(t, 1, svc.calls, "a permanent rejection must not be retried")
	assert.Equal(t, []string{models.ChainStatusFailed}, acctSvc.chainWrites)
	assert.Len(t, alerts.subjects, 1)
}

// A transient rejection must still exhaust its retries, or a busy network
// becomes a failed registration.
func TestCreateSponsoredAccountAsync_TransientRejectionRetries(t *testing.T) {
	transient := oops.Wrap(stellar.ErrStellarCoreOverloaded)
	svc := &scriptedStellarService{errs: []error{transient, transient}}
	a, acctSvc, _ := newAsyncTestAdapter(t, svc)

	a.createSponsoredAccountAsync(context.Background(), "user-1", "acct-1", testCreateAccountReq(t))

	assert.Equal(t, 3, svc.calls, "the third attempt should have succeeded")
	assert.Equal(t, []string{models.ChainStatusConfirmed}, acctSvc.chainWrites)
}

func TestNewUserServiceAdapter_RefusesUnusableMultiSig(t *testing.T) {
	base := WalletConfig{TreasuryPublicKey: "GTREASURY", EnableMultiSig: true, LowThreshold: 1, MediumThreshold: 1, HighThreshold: 1}
	tests := []struct {
		name   string
		mutate func(*WalletConfig)
		ok     bool
	}{
		{"valid", func(*WalletConfig) {}, true},
		{"multisig off", func(c *WalletConfig) { c.EnableMultiSig = false }, false},
		{"threshold above treasury weight", func(c *WalletConfig) { c.HighThreshold = 2 }, false},
		{"zero threshold", func(c *WalletConfig) { c.LowThreshold = 0 }, false},
		{"no treasury", func(c *WalletConfig) { c.TreasuryPublicKey = "" }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base
			tt.mutate(&cfg)
			_, err := NewUserServiceAdapter(nil, nil, nil, nil, cfg, nil, nil)
			if tt.ok {
				require.NoError(t, err)
				return
			}
			var oopsErr oops.OopsError
			require.ErrorAs(t, err, &oopsErr)
		})
	}
}
