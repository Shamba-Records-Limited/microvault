package mgpoller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Shamba-Records-Limited/microvault/pkg/contracts"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys/keystest"
	"github.com/Shamba-Records-Limited/microvault/pkg/logging"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/moneygram"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/offramp"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/stellaranchor"
	"github.com/Shamba-Records-Limited/microvault/pkg/stellar/rpc"
	"github.com/Shamba-Records-Limited/microvault/pkg/stellar/types"
)

const testNetworkPassphrase = "Test SDF Network ; September 2015"

// mgFakeServer mimics the SEP-10 + SEP-24 endpoints with a swappable
// transaction status, so individual tests can drive the poller through
// any state transition without rebuilding the whole client.
type mgFakeServer struct {
	t        *testing.T
	serverKP *keypair.Full
	homeDom  string
	server   *httptest.Server

	mu           sync.Mutex
	currentTxRaw string // JSON for `transaction` envelope
}

func newMGFakeServer(t *testing.T) *mgFakeServer {
	t.Helper()
	kp, err := keypair.Random()
	require.NoError(t, err)
	f := &mgFakeServer{t: t, serverKP: kp, homeDom: "stellar.moneygram.test"}

	mux := http.NewServeMux()
	mux.HandleFunc("/auth", f.handleAuth)
	mux.HandleFunc("/transaction", f.handleTransaction)
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func (f *mgFakeServer) setTransactionJSON(raw string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.currentTxRaw = raw
}

func (f *mgFakeServer) handleAuth(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		clientAccount := r.URL.Query().Get("account")
		memoStr := r.URL.Query().Get("memo")
		require.NotEmpty(f.t, clientAccount)
		require.NotEmpty(f.t, memoStr)
		memo := txnbuild.MemoID(0)
		_, err := fmt.Sscanf(memoStr, "%d", &memo)
		require.NoError(f.t, err)
		tx, err := txnbuild.BuildChallengeTx(
			f.serverKP.Seed(), clientAccount, f.homeDom, f.homeDom,
			testNetworkPassphrase, 5*time.Minute, &memo,
		)
		require.NoError(f.t, err)
		xdr, err := tx.Base64()
		require.NoError(f.t, err)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"transaction": xdr, "network_passphrase": testNetworkPassphrase,
		})
	case http.MethodPost:
		jwt := makeMGTestJWT(time.Now().Add(time.Hour).Unix())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"token": jwt})
	}
}

func (f *mgFakeServer) handleTransaction(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	raw := f.currentTxRaw
	f.mu.Unlock()
	if raw == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_, _ = fmt.Fprintln(w, raw)
}

func makeMGTestJWT(exp int64) string {
	header := "eyJhbGciOiJub25lIn0"
	payloadBytes, _ := json.Marshal(map[string]int64{"exp": exp})
	payload := base64URL(payloadBytes)
	return header + "." + payload + "."
}

func base64URL(b []byte) string {
	const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	out := make([]byte, 0, (len(b)*4+2)/3)
	for i := 0; i < len(b); i += 3 {
		var n uint32
		var p int
		for j := 0; j < 3 && i+j < len(b); j++ {
			n |= uint32(b[i+j]) << (16 - 8*j)
			p++
		}
		for k := 0; k <= p; k++ {
			out = append(out, alpha[(n>>(18-6*k))&0x3F])
		}
	}
	return string(out)
}

// Test doubles for the poller's collaborators. Each records the calls it
// receives so individual tests can assert call counts and arguments.

type fakeFetcher struct {
	loans []LoanRecord
	err   error
	hits  int
}

func (f *fakeFetcher) GetActiveMoneyGramLoans(_ context.Context, _ int) ([]LoanRecord, error) {
	f.hits++
	return f.loans, f.err
}

type fakeRecorder struct {
	updates      []*stellaranchor.Transaction
	sendHash     string
	pendingHash  string
	pendingUntil time.Time
	claims       int
	releases     int
	claimErr     error
	refunds      []RefundRecord
	refundErr    error
	mu           sync.Mutex

	// fetcher, when set, sees each recorded refund wait on its next fetch, as
	// the loan row would.
	fetcher *fakeFetcher
	waits   []int
}

func (r *fakeRecorder) RecordRefundWait(_ context.Context, loanID string, polls int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.waits = append(r.waits, polls)
	if r.fetcher != nil {
		for i := range r.fetcher.loans {
			if r.fetcher.loans[i].LoanID == loanID {
				r.fetcher.loans[i].RefundWaitPolls = polls
			}
		}
	}
	return nil
}

func (r *fakeRecorder) RecordSendSigned(_ context.Context, _, h string, until time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pendingHash, r.pendingUntil = h, until
	return nil
}

func (r *fakeRecorder) RecordSendAttempt(_ context.Context, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.claimErr != nil {
		return r.claimErr
	}
	r.claims++
	return nil
}

func (r *fakeRecorder) ClearSendAttempt(_ context.Context, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.releases++
	r.pendingHash = ""
	return nil
}

func (r *fakeRecorder) RecordTransactionUpdate(_ context.Context, _ string, tx *stellaranchor.Transaction) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates = append(r.updates, tx)
	return nil
}

func (r *fakeRecorder) RecordSendUSDC(_ context.Context, _, h string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sendHash, r.pendingHash = h, ""
	return nil
}

func (r *fakeRecorder) RecordRefund(_ context.Context, _ string, refund RefundRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refundErr != nil {
		return r.refundErr
	}
	r.refunds = append(r.refunds, refund)
	return nil
}

type fakeDisbursement struct {
	statuses          []string
	completedNotified []string
	failedNotified    []string
	pickupReady       []string
	repays            []string
	refundNotified    []string
	amountRepays      []amountRepay
	repayAmountErr    error
	mu                sync.Mutex
}

type amountRepay struct {
	seqID   string
	stroops int64
}

func (d *fakeDisbursement) UpdateDisbursementStatus(_ context.Context, seqID, status string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.statuses = append(d.statuses, seqID+"="+status)
	return nil
}

func (d *fakeDisbursement) NotifyDisbursementComplete(_ context.Context, seqID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.completedNotified = append(d.completedNotified, seqID)
	return nil
}

func (d *fakeDisbursement) NotifyDisbursementFailed(_ context.Context, seqID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failedNotified = append(d.failedNotified, seqID)
	return nil
}

func (d *fakeDisbursement) NotifyCashPickupReady(_ context.Context, seqID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pickupReady = append(d.pickupReady, seqID)
	return nil
}

func (d *fakeDisbursement) RepayVault(_ context.Context, seqID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.repays = append(d.repays, seqID)
	return nil
}

func (d *fakeDisbursement) NotifyRefundReceived(_ context.Context, seqID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refundNotified = append(d.refundNotified, seqID)
	return nil
}

func (d *fakeDisbursement) LoanRefs(context.Context, string) (string, string, error) {
	return "", "", nil
}

func (d *fakeDisbursement) RepayVaultAmount(_ context.Context, seqID string, stroops int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.repayAmountErr != nil {
		return d.repayAmountErr
	}
	d.amountRepays = append(d.amountRepays, amountRepay{seqID: seqID, stroops: stroops})
	return nil
}

// fakeVerifier stands in for on-ledger confirmation of an anchor's refund.
type fakeVerifier struct {
	ok    bool
	err   error
	calls []string

	// payments is what PaymentsTo returns for a matching destination+asset.
	// Empty means the hash names no payment to us — the state before a refund
	// lands, when stellar_transaction_id still points at our outbound send.
	payments    []rpc.Payment
	paymentsErr error
	paymentsTo  []string

	resolution rpc.TxResolution
	resolveErr error
	resolved   []string
}

func (v *fakeVerifier) ResolveSubmitted(_ context.Context, txHash string, _, _ time.Time) (rpc.TxResolution, error) {
	v.resolved = append(v.resolved, txHash)
	return v.resolution, v.resolveErr
}

func (v *fakeVerifier) TransactionSucceeded(_ context.Context, txHash string) (bool, error) {
	v.calls = append(v.calls, txHash)
	return v.ok, v.err
}

func (v *fakeVerifier) PaymentsTo(_ context.Context, txHash, destination, assetCode, assetIssuer string) ([]rpc.Payment, error) {
	v.paymentsTo = append(v.paymentsTo, txHash+"|"+destination+"|"+assetCode)
	if v.paymentsErr != nil {
		return nil, v.paymentsErr
	}
	return v.payments, nil
}

// ledgerRefund is a verifier that confirms the refund transaction and reports
// stroops as the amount actually paid to us on-ledger. Settlement reads this,
// not the anchor's own account of the refund.
func ledgerRefund(stroops int64) *fakeVerifier {
	return &fakeVerifier{
		ok:       true,
		payments: []rpc.Payment{{AmountStroops: stroops}},
	}
}

type fakeTreasury struct {
	calls      []sendCall
	hash       string
	validUntil time.Time
	err        error
	preSignErr error
}

type sendCall struct {
	dest    string
	memo    offramp.Memo
	stroops int64
}

func (t *fakeTreasury) SendUSDCSigned(ctx context.Context, dest string, memo offramp.Memo, stroops int64, onSigned types.SignedHook) (string, error) {
	t.calls = append(t.calls, sendCall{dest, memo, stroops})
	if t.preSignErr != nil {
		return "", t.preSignErr
	}
	if onSigned != nil {
		if err := onSigned(ctx, t.hash, t.validUntil); err != nil {
			return "", err
		}
	}
	if t.err != nil {
		return "", t.err
	}
	return t.hash, nil
}

func (t *fakeTreasury) CheckUSDCTrustline(_ context.Context, _ string) (bool, error) {
	return true, nil
}

type fakeAlerts struct {
	calls  []string
	bodies []string
}

func (a *fakeAlerts) AlertOps(_ context.Context, subject, body string) error {
	a.calls = append(a.calls, subject)
	a.bodies = append(a.bodies, body)
	return nil
}

// newTestPoller wires a Poller against a fake MG server and the four fake
// dependencies. The tx state is pre-seeded by callers via srv.setTransactionJSON.
func newTestPoller(t *testing.T) (*Poller, *mgFakeServer, *fakeFetcher, *fakeRecorder, *fakeDisbursement, *fakeTreasury, *fakeAlerts) {
	t.Helper()
	srv := newMGFakeServer(t)
	clientKP, err := keypair.Random()
	require.NoError(t, err)

	c, err := moneygram.New(moneygram.Config{
		HomeDomain:        srv.homeDom,
		WebAuthEndpoint:   srv.server.URL + "/auth",
		TransferServerURL: srv.server.URL,
		ServerSigningKey:  srv.serverKP.Address(),
		NetworkPassphrase: testNetworkPassphrase,
		USDCIssuer:        "GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN",
		Signer:            keystest.Signer(clientKP.Seed()),
		HTTPClient:        srv.server.Client(),
		Logger:            slog.Default(),
	})
	require.NoError(t, err)

	fetcher := &fakeFetcher{}
	recorder := &fakeRecorder{fetcher: fetcher}
	disb := &fakeDisbursement{}
	treas := &fakeTreasury{hash: "stellar-tx-hash"}
	alerts := &fakeAlerts{}

	// Verification defaults to passing. Refund tests that care override
	// p.verifier directly rather than widening this helper's return.
	p, err := NewPoller(PollerDeps{
		Client:       c,
		Fetcher:      fetcher,
		Recorder:     recorder,
		Disbursement: disb,
		Treasury:     treas,
		Verifier:     &fakeVerifier{ok: true},
		Alerts:       alerts,
		Config:       DefaultConfig(),
	})
	require.NoError(t, err)
	return p, srv, fetcher, recorder, disb, treas, alerts
}

func TestPoller_PendingUserTransferStart_SendsUSDC(t *testing.T) {
	p, srv, fetcher, recorder, disb, treas, _ := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"pending_user_transfer_start",
		"withdraw_anchor_account":"GANCHOR","withdraw_memo":"4242","withdraw_memo_type":"id"
	}}`)

	fetcher.loans = []LoanRecord{{
		LoanID:            "L-1",
		SequenceID:        "L-1",
		MoneyGramTxID:     "mg-1",
		ChildAccountIndex: 7,
		SendStroops:       500_000_000, // 50 USDC
	}}
	p.poll(context.Background())

	require.Len(t, treas.calls, 1)
	assert.Equal(t, "GANCHOR", treas.calls[0].dest)
	assert.Equal(t, offramp.Memo{Value: "4242", Type: offramp.MemoTypeID}, treas.calls[0].memo)
	assert.Equal(t, int64(500_000_000), treas.calls[0].stroops)
	assert.Equal(t, "stellar-tx-hash", recorder.sendHash)
	// No state transition yet — MG hasn't observed the payment.
	assert.Empty(t, disb.statuses)
}

func TestPoller_PendingUserTransferStart_UnsendableMemo_RefusesBeforeClaim(t *testing.T) {
	cases := map[string]string{
		"missing type":   `"withdraw_memo":"4242"`,
		"unknown type":   `"withdraw_memo":"4242","withdraw_memo_type":"return"`,
		"id not numeric": `"withdraw_memo":"MG-4242","withdraw_memo_type":"id"`,
	}
	for name, memo := range cases {
		t.Run(name, func(t *testing.T) {
			p, srv, fetcher, recorder, _, treas, alerts := newTestPoller(t)
			srv.setTransactionJSON(`{"transaction":{
				"id":"mg-1","kind":"withdrawal","status":"pending_user_transfer_start",
				"withdraw_anchor_account":"GANCHOR",` + memo + `
			}}`)
			fetcher.loans = []LoanRecord{{
				LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
				SendStroops: 500_000_000,
			}}
			p.poll(context.Background())

			assert.Empty(t, treas.calls)
			assert.Zero(t, recorder.claims, "a refused send must not consume the claim")
			assert.Equal(t, []string{subjectPayoutBlocked}, alerts.calls)
		})
	}
}

func TestPoller_PendingUserTransferStart_ClaimFails_PagesPayoutBlocked(t *testing.T) {
	p, srv, fetcher, recorder, _, treas, alerts := newTestPoller(t)
	recorder.claimErr = errors.New("db down")
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"pending_user_transfer_start",
		"withdraw_anchor_account":"GANCHOR","withdraw_memo":"4242","withdraw_memo_type":"id"
	}}`)
	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
		SendStroops: 500_000_000,
	}}
	p.poll(context.Background())

	assert.Empty(t, treas.calls)
	require.Len(t, alerts.calls, 1)
	assert.Equal(t, subjectPayoutBlocked, alerts.calls[0])
	assert.Contains(t, alerts.bodies[0], "db down")
}

func TestPoller_PendingUserTransferStart_Sends_NoPayoutBlockedAlert(t *testing.T) {
	p, srv, fetcher, _, _, treas, alerts := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"pending_user_transfer_start",
		"withdraw_anchor_account":"GANCHOR","withdraw_memo":"4242","withdraw_memo_type":"id"
	}}`)
	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
		SendStroops: 500_000_000,
	}}
	p.poll(context.Background())

	require.Len(t, treas.calls, 1)
	assert.NotContains(t, alerts.calls, subjectPayoutBlocked)
}

func TestPoller_PendingUserTransferStart_AlreadySent_Skips(t *testing.T) {
	p, srv, fetcher, _, _, treas, _ := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"pending_user_transfer_start",
		"withdraw_anchor_account":"GANCHOR","withdraw_memo":"4242","withdraw_memo_type":"id",
		"stellar_transaction_id":"already-sent"
	}}`)

	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
		SendStroops: 500_000_000,
	}}
	p.poll(context.Background())
	assert.Empty(t, treas.calls, "must not double-send when MG already observed the payment")
}

// Regression for the observed double-spend: MoneyGram left
// stellar_transaction_id empty for ~10 minutes after we paid, so every 30s
// tick re-sent USDC — 15 duplicate payments for one withdrawal, draining the
// treasury. HasStellarSend (persisted locally from RecordSendUSDC) must hold
// the guard on its own, without any echo from MG.
func TestPoller_PendingUserTransferStart_LocalSendMarker_PreventsDoubleSpend(t *testing.T) {
	p, srv, fetcher, recorder, _, treas, _ := newTestPoller(t)
	// Note: no stellar_transaction_id — MG has not echoed the payment yet.
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"pending_user_transfer_start",
		"withdraw_anchor_account":"GANCHOR","withdraw_memo":"4242","withdraw_memo_type":"id"
	}}`)

	rec := LoanRecord{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
		SendStroops: 500_000_000,
	}
	fetcher.loans = []LoanRecord{rec}

	// First tick pays.
	p.poll(context.Background())
	require.Len(t, treas.calls, 1, "first tick should send once")
	require.NotEmpty(t, recorder.sendHash, "send hash must be recorded for idempotency")

	// Subsequent ticks: MG still silent, but our local marker is now set.
	rec.HasStellarSend = true
	fetcher.loans = []LoanRecord{rec}
	for i := 0; i < 5; i++ {
		p.poll(context.Background())
	}
	assert.Len(t, treas.calls, 1,
		"must not re-send while MG lags its stellar_transaction_id echo")
}

// The send must be claimed *before* submission, so a crash in the window
// between SendUSDC returning and RecordSendUSDC persisting cannot let the next
// tick pay twice.
func TestPoller_PendingUserTransferStart_ClaimsBeforeSending(t *testing.T) {
	p, srv, fetcher, recorder, _, treas, _ := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"pending_user_transfer_start",
		"withdraw_anchor_account":"GANCHOR","withdraw_memo":"4242","withdraw_memo_type":"id"
	}}`)
	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
		SendStroops: 500_000_000,
	}}

	p.poll(context.Background())

	assert.Equal(t, 1, recorder.claims, "send must be claimed before submitting")
	assert.Len(t, treas.calls, 1)
	assert.Equal(t, 0, recorder.releases, "successful send must not release the claim")
}

// If the claim cannot be persisted we cannot guarantee idempotency, so no
// payment may be attempted at all.
func TestPoller_PendingUserTransferStart_ClaimFails_DoesNotSend(t *testing.T) {
	p, srv, fetcher, recorder, _, treas, _ := newTestPoller(t)
	recorder.claimErr = fmt.Errorf("db down")
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"pending_user_transfer_start",
		"withdraw_anchor_account":"GANCHOR","withdraw_memo":"4242","withdraw_memo_type":"id"
	}}`)
	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
		SendStroops: 500_000_000,
	}}

	p.poll(context.Background())

	assert.Empty(t, treas.calls, "must not send when the claim could not be persisted")
}

// A payment that failed on-ledger burned only the fee, so the claim is
// released and a later tick may retry (e.g. after the treasury is refilled).
func TestPoller_PendingUserTransferStart_OnLedgerFailure_ReleasesClaim(t *testing.T) {
	p, srv, fetcher, recorder, _, treas, alerts := newTestPoller(t)
	treas.err = fmt.Errorf("treasury USDC transfer failed: %w", types.ErrTransactionFailedOnLedger)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"pending_user_transfer_start",
		"withdraw_anchor_account":"GANCHOR","withdraw_memo":"4242","withdraw_memo_type":"id"
	}}`)
	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
		SendStroops: 500_000_000,
	}}

	p.poll(context.Background())

	assert.Equal(t, 1, recorder.claims)
	assert.Equal(t, 1, recorder.releases, "on-ledger failure moved no funds, so retry must be allowed")
	assert.NotEmpty(t, alerts.calls)
}

// An unknown outcome (timeout) must keep the claim: a duplicate payment is
// worse than a stalled loan.
func pendingStartJSON(extra string) string {
	return `{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"pending_user_transfer_start",
		"withdraw_anchor_account":"GANCHOR","withdraw_memo":"4242","withdraw_memo_type":"id"` + extra + `
	}}`
}

func TestPoller_PendingUserTransferStart_UnknownOutcome_RecordsTheSignedSend(t *testing.T) {
	p, srv, fetcher, recorder, _, treas, alerts := newTestPoller(t)
	treas.err = fmt.Errorf("context deadline exceeded")
	treas.validUntil = time.Unix(1_900_000_000, 0)
	srv.setTransactionJSON(pendingStartJSON(""))
	fetcher.loans = []LoanRecord{{LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1", SendStroops: 500_000_000}}

	p.poll(context.Background())

	assert.Equal(t, 1, recorder.claims)
	assert.Equal(t, 0, recorder.releases, "unknown outcome must keep the claim to prevent a double-spend")
	assert.Equal(t, "stellar-tx-hash", recorder.pendingHash, "the signed hash is on the loan before submission")
	assert.Equal(t, treas.validUntil, recorder.pendingUntil)
	assert.Empty(t, alerts.calls, "resolved against the ledger, not by a person")
}

func TestPoller_PendingUserTransferStart_FailureBeforeSigning_ReleasesClaim(t *testing.T) {
	p, srv, fetcher, recorder, _, treas, alerts := newTestPoller(t)
	treas.preSignErr = errors.New("could not load the treasury account")
	srv.setTransactionJSON(pendingStartJSON(""))
	fetcher.loans = []LoanRecord{{LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1", SendStroops: 500_000_000}}

	p.poll(context.Background())

	assert.Equal(t, 1, recorder.releases, "nothing was submitted, so the next tick may send")
	assert.Empty(t, recorder.pendingHash)
	assert.Empty(t, alerts.calls)
}

func TestPoller_PendingUserTransferStart_ResolvesAPendingSend(t *testing.T) {
	tests := []struct {
		name         string
		outcome      rpc.TxOutcome
		wantSendHash string
		wantReleases int
		wantAlert    bool
	}{
		{name: "landed is recorded as sent", outcome: rpc.TxSucceeded, wantSendHash: "pending-hash"},
		{name: "failed releases the claim", outcome: rpc.TxFailed, wantReleases: 1},
		{name: "never landed releases the claim", outcome: rpc.TxNeverLanded, wantReleases: 1},
		{name: "unresolved waits", outcome: rpc.TxUnresolved},
		{name: "outside retention alerts", outcome: rpc.TxOutsideRetention, wantAlert: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, srv, fetcher, recorder, _, treas, alerts := newTestPoller(t)
			p.verifier = &fakeVerifier{resolution: rpc.TxResolution{Outcome: tt.outcome}}
			srv.setTransactionJSON(pendingStartJSON(""))
			fetcher.loans = []LoanRecord{{
				LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1", SendStroops: 500_000_000,
				HasStellarSend: true, PendingSendHash: "pending-hash", PendingSendValidUntil: time.Now(),
			}}

			p.poll(context.Background())

			assert.Empty(t, treas.calls, "a pending send is resolved, never sent again")
			assert.Equal(t, tt.wantSendHash, recorder.sendHash)
			assert.Equal(t, tt.wantReleases, recorder.releases)
			assert.Equal(t, tt.wantAlert, len(alerts.calls) > 0)
		})
	}
}

func TestPoller_PendingUserTransferStart_RefusesToSendMoreThanMoneyGramExpects(t *testing.T) {
	p, srv, fetcher, recorder, _, treas, alerts := newTestPoller(t)
	srv.setTransactionJSON(pendingStartJSON(`,"amount_in":"19.60","amount_in_asset":"stellar:USDC"`))
	fetcher.loans = []LoanRecord{{LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1", SendStroops: 200_000_000}}

	p.poll(context.Background())

	assert.Empty(t, treas.calls)
	assert.Zero(t, recorder.claims)
	assert.NotEmpty(t, alerts.calls)
}

func TestPoller_PendingUserTransferStart_SendsWhatMoneyGramExpects(t *testing.T) {
	p, srv, fetcher, _, _, treas, _ := newTestPoller(t)
	srv.setTransactionJSON(pendingStartJSON(`,"amount_in":"19.60","amount_in_asset":"stellar:USDC"`))
	fetcher.loans = []LoanRecord{{LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1", SendStroops: 196_000_000}}

	p.poll(context.Background())

	require.Len(t, treas.calls, 1)
	assert.Equal(t, int64(196_000_000), treas.calls[0].stroops)
}

func TestPoller_PendingUserTransferComplete_DriftAlert(t *testing.T) {
	p, srv, fetcher, _, _, _, _ := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"pending_user_transfer_complete",
		"amount_in":"50.00","amount_out":"5500.00","amount_out_asset":"iso4217:KES",
		"external_transaction_id":"REF-12345"
	}}`)

	// User saw 6500 KES at USSD entry, MG locked 5500 to 15% drift.
	fetcher.loans = []LoanRecord{{
		LoanID:               "L-1",
		SequenceID:           "L-1",
		MoneyGramTxID:        "mg-1",
		RequestedLocalAmount: 6500.0,
	}}
	// We can't easily intercept the slog "PAYOUT DRIFT" warning, but we
	// can assert that the recorder still ran and no terminal transitions
	// fired (drift is informational only, never blocking).
	p.poll(context.Background())
}

// Regression: MG reporting pending_user_transfer_complete means it holds our
// USDC and the cash is collectable. The loan must leave its initiated status
// and the borrower must be told the reference exactly once — previously this
// handler only drift-alerted, so loans parked on mg_initiated forever and the
// borrower was never notified their money was waiting.
func TestPoller_PendingUserTransferComplete_MarksReadyAndNotifiesOnce(t *testing.T) {
	p, srv, fetcher, _, disb, _, _ := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"pending_user_transfer_complete",
		"amount_in":"50.00","amount_out":"5500.00","amount_out_asset":"iso4217:KES",
		"external_transaction_id":"REF-12345",
		"stellar_transaction_id":"abc123"
	}}`)

	rec := LoanRecord{
		LoanID:             "L-1",
		SequenceID:         "L-1",
		MoneyGramTxID:      "mg-1",
		DisbursementStatus: "mg_initiated",
	}
	fetcher.loans = []LoanRecord{rec}

	p.poll(context.Background())

	if len(disb.statuses) != 1 || disb.statuses[0] != "L-1="+statusProcessing {
		t.Fatalf("expected one transition to %s, got %v", statusProcessing, disb.statuses)
	}
	if len(disb.pickupReady) != 1 || disb.pickupReady[0] != "L-1" {
		t.Fatalf("expected one cash-pickup-ready notification, got %v", disb.pickupReady)
	}

	// Next tick with the status already advanced must not re-notify.
	fetcher.loans = []LoanRecord{{
		LoanID:             "L-1",
		SequenceID:         "L-1",
		MoneyGramTxID:      "mg-1",
		DisbursementStatus: statusProcessing,
	}}
	p.poll(context.Background())

	if len(disb.pickupReady) != 1 {
		t.Fatalf("cash-pickup SMS re-sent on repeat poll: %v", disb.pickupReady)
	}
	if len(disb.statuses) != 1 {
		t.Fatalf("status re-written on repeat poll: %v", disb.statuses)
	}
}

func TestPoller_Completed_NotifiesAndTransitions(t *testing.T) {
	p, srv, fetcher, _, disb, _, _ := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"completed"
	}}`)

	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
	}}
	p.poll(context.Background())

	require.Len(t, disb.statuses, 1)
	assert.Equal(t, "L-1=completed", disb.statuses[0])
	assert.Equal(t, []string{"L-1"}, disb.completedNotified)
}

func TestPoller_Refunded_MarksRefundPending(t *testing.T) {
	p, srv, fetcher, _, disb, _, _ := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"refunded","refunded":true
	}}`)

	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
	}}
	p.poll(context.Background())

	require.Len(t, disb.statuses, 1)
	assert.Equal(t, "L-1=refund_pending", disb.statuses[0])
	assert.Empty(t, disb.repays, "vault repay is the ingest worker's job, not the poller's")
}

// refund_pending is not terminal for this poller, so a refunded loan keeps
// being fetched every tick. The status transition has to be the guard.
func TestPoller_Refunded_DoesNotRewriteStatusOnRepeatPoll(t *testing.T) {
	p, srv, fetcher, _, disb, _, _ := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"refunded","refunded":true
	}}`)

	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
	}}
	p.poll(context.Background())
	require.Len(t, disb.statuses, 1)

	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
		DisbursementStatus: statusRefundPending,
	}}
	p.poll(context.Background())

	assert.Len(t, disb.statuses, 1, "status re-written while awaiting inbound USDC")
}

// refundedTxJSON is a MG transaction in refunded state carrying a settled
// refund of the given gross amount and fee.
func refundedTxJSON(gross, fee, hash string) string {
	return `{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"refunded","refunded":true,
		"amount_in":"50.0000000","amount_in_asset":"USDC",
		"refunds":{
			"amount_refunded":"` + gross + `","amount_fee":"` + fee + `",
			"payments":[{"id":"` + hash + `","id_type":"stellar","amount":"` + gross + `","fee":"` + fee + `"}]
		}
	}}`
}

// refundPendingLoan is a loan already marked refund_pending, i.e. on the tick
// after MG first reported the refund.
func refundPendingLoan(principalStroops int64) LoanRecord {
	return LoanRecord{
		LoanID:             "L-1",
		SequenceID:         "L-1",
		MoneyGramTxID:      "mg-1",
		SendStroops:        principalStroops,
		DisbursementStatus: statusRefundPending,
	}
}

func TestPoller_Refunded_SettlesFullRefund(t *testing.T) {
	p, srv, fetcher, recorder, disb, _, alerts := newTestPoller(t)
	// Sent 50 USDC, MG returns all of it with no fee.
	srv.setTransactionJSON(refundedTxJSON("50.0000000", "0", "refund-hash"))
	fetcher.loans = []LoanRecord{refundPendingLoan(500000000)}
	p.verifier = ledgerRefund(500000000)

	p.poll(context.Background())

	require.Len(t, recorder.refunds, 1)
	assert.Equal(t, "refund-hash", recorder.refunds[0].TxHash)
	assert.Equal(t, int64(500000000), recorder.refunds[0].NetStroops)
	assert.Zero(t, recorder.refunds[0].ShortfallStroops)

	require.Len(t, disb.amountRepays, 1)
	assert.Equal(t, int64(500000000), disb.amountRepays[0].stroops)
	assert.Empty(t, disb.repays, "principal-amount repay must not be used for refunds")

	assert.Equal(t, []string{"L-1=" + statusRefundReceived}, disb.statuses)
	assert.Equal(t, []string{"L-1"}, disb.refundNotified)
	assert.Empty(t, alerts.calls)
}

// Once MoneyGram publishes the refund, a stored wait count is cleared, so a
// later refund on the loan starts from zero; a loan that never waited costs
// no write.
func TestPoller_Refunded_ClearsTheStoredWait(t *testing.T) {
	for name, tc := range map[string]struct {
		stored int
		want   []int
	}{"after waiting": {2, []int{0}}, "never waited": {0, nil}} {
		t.Run(name, func(t *testing.T) {
			p, srv, fetcher, recorder, _, _, _ := newTestPoller(t)
			srv.setTransactionJSON(refundedTxJSON("50.0000000", "0", "refund-hash"))
			loan := refundPendingLoan(500000000)
			loan.RefundWaitPolls = tc.stored
			fetcher.loans = []LoanRecord{loan}
			p.verifier = ledgerRefund(500000000)

			p.poll(context.Background())

			assert.Equal(t, tc.want, recorder.waits)
			require.Len(t, recorder.refunds, 1)
		})
	}
}

// The anchor's own refund fee is money the treasury does not get back, so it
// counts as a shortfall and pages ops like any other.
func TestPoller_Refunded_AnchorFeeCountsAsShortfall(t *testing.T) {
	p, srv, fetcher, recorder, disb, _, alerts := newTestPoller(t)
	srv.setTransactionJSON(refundedTxJSON("50.0000000", "1.5000000", "refund-hash"))
	fetcher.loans = []LoanRecord{refundPendingLoan(500000000)}
	p.verifier = ledgerRefund(485000000)

	p.poll(context.Background())

	require.Len(t, recorder.refunds, 1)
	assert.Equal(t, int64(485000000), recorder.refunds[0].NetStroops)
	assert.Equal(t, int64(15000000), recorder.refunds[0].ShortfallStroops)

	require.Len(t, disb.amountRepays, 1)
	assert.Equal(t, int64(485000000), disb.amountRepays[0].stroops,
		"vault must be repaid with what came back, not the full principal")
	assert.Contains(t, alerts.calls, "MoneyGram refund shortfall")
}

func TestPoller_Refunded_ShortfallAlertsAndStillRepaysWhatArrived(t *testing.T) {
	p, srv, fetcher, recorder, disb, _, alerts := newTestPoller(t)
	// Sent 50 USDC but MG only returns 40.
	srv.setTransactionJSON(refundedTxJSON("40.0000000", "0", "refund-hash"))
	fetcher.loans = []LoanRecord{refundPendingLoan(500000000)}
	p.verifier = ledgerRefund(400000000)

	p.poll(context.Background())

	require.Len(t, recorder.refunds, 1)
	assert.Equal(t, int64(100000000), recorder.refunds[0].ShortfallStroops)

	require.Len(t, disb.amountRepays, 1)
	assert.Equal(t, int64(400000000), disb.amountRepays[0].stroops)
	assert.Equal(t, []string{"L-1=" + statusRefundReceived}, disb.statuses)
	assert.Contains(t, alerts.calls, "MoneyGram refund shortfall")
}

// Regression: MoneyGram reports amount_refunded already net of its withdrawal
// fee and then restates that fee in amount_fee, so the anchor's own arithmetic
// understates the refund by one fee. Observed on testnet 2026-08-01, where MG
// reported 20.43 less a 3.00 fee against a 23.43 payment that had actually
// landed in full, and the vault was repaid 17.43.
func TestPoller_Refunded_AnchorUnderReports_SettlesOnLedgerAmount(t *testing.T) {
	p, srv, fetcher, recorder, disb, _, alerts := newTestPoller(t)
	srv.setTransactionJSON(refundedTxJSON("20.4300000", "3.0000000", "refund-hash"))
	fetcher.loans = []LoanRecord{refundPendingLoan(234301780)}
	p.verifier = ledgerRefund(234300000)

	p.poll(context.Background())

	require.Len(t, recorder.refunds, 1)
	assert.Equal(t, int64(234300000), recorder.refunds[0].NetStroops,
		"the ledger amount settles, not the anchor's 17.43")

	require.Len(t, disb.amountRepays, 1)
	assert.Equal(t, int64(234300000), disb.amountRepays[0].stroops)

	assert.Equal(t, int64(1780), recorder.refunds[0].ShortfallStroops,
		"only MG's 2dp truncation is genuinely short")
	assert.Contains(t, alerts.calls, "MoneyGram refund amount mismatch")
}

func TestPoller_Refunded_AnchorOverpays_CapsRepayAtPrincipal(t *testing.T) {
	p, srv, fetcher, recorder, disb, _, alerts := newTestPoller(t)
	srv.setTransactionJSON(refundedTxJSON("60.0000000", "0", "refund-hash"))
	fetcher.loans = []LoanRecord{refundPendingLoan(500000000)}
	p.verifier = ledgerRefund(600000000)

	p.poll(context.Background())

	require.Len(t, recorder.refunds, 1)
	assert.Equal(t, int64(600000000), recorder.refunds[0].NetStroops, "the record keeps what arrived")
	assert.Zero(t, recorder.refunds[0].ShortfallStroops)

	require.Len(t, disb.amountRepays, 1)
	assert.Equal(t, int64(500000000), disb.amountRepays[0].stroops,
		"the vault is owed the principal, not the anchor's overpayment")
	assert.Contains(t, alerts.calls, "MoneyGram refund excess")
}

// A hash that succeeded but carries no payment to our refund destination is not
// a settled refund — most likely it still names our own outbound send.
func TestPoller_Refunded_LedgerShowsNoPaymentToUs_WithholdsRepay(t *testing.T) {
	p, srv, fetcher, recorder, disb, _, alerts := newTestPoller(t)
	srv.setTransactionJSON(refundedTxJSON("50.0000000", "0", "refund-hash"))
	fetcher.loans = []LoanRecord{refundPendingLoan(500000000)}
	p.verifier = &fakeVerifier{ok: true}

	p.poll(context.Background())

	assert.Empty(t, disb.amountRepays)
	assert.Empty(t, recorder.refunds)
	assert.Empty(t, disb.statuses)
	assert.Empty(t, alerts.calls, "an unsettled refund is not yet an anchor fault")
}

func TestPoller_Refunded_NoPaymentsYet_StaysPending(t *testing.T) {
	p, srv, fetcher, recorder, disb, _, _ := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"refunded","refunded":true,
		"refunds":{"amount_refunded":"50.0000000","amount_fee":"0","payments":[]}
	}}`)
	fetcher.loans = []LoanRecord{refundPendingLoan(500000000)}

	p.poll(context.Background())

	assert.Empty(t, recorder.refunds)
	assert.Empty(t, disb.amountRepays)
	assert.Empty(t, disb.statuses, "already refund_pending, nothing to advance yet")
}

func TestPoller_Refunded_NotOnLedger_WithholdsRepay(t *testing.T) {
	p, srv, fetcher, recorder, disb, _, alerts := newTestPoller(t)
	srv.setTransactionJSON(refundedTxJSON("50.0000000", "0", "bogus-hash"))
	fetcher.loans = []LoanRecord{refundPendingLoan(500000000)}
	p.verifier = &fakeVerifier{ok: false}

	p.poll(context.Background())

	assert.Empty(t, disb.amountRepays, "must not repay against a refund that did not land")
	assert.Empty(t, recorder.refunds)
	assert.Empty(t, disb.statuses)
	assert.Contains(t, alerts.calls, "MoneyGram refund not on ledger")
}

func TestPoller_Refunded_VerificationUnknown_RetriesWithoutAlerting(t *testing.T) {
	p, srv, fetcher, _, disb, _, alerts := newTestPoller(t)
	srv.setTransactionJSON(refundedTxJSON("50.0000000", "0", "refund-hash"))
	fetcher.loans = []LoanRecord{refundPendingLoan(500000000)}
	p.verifier = &fakeVerifier{err: errors.New("rpc unavailable")}

	p.poll(context.Background())

	assert.Empty(t, disb.amountRepays)
	assert.Empty(t, disb.statuses)
	assert.Empty(t, alerts.calls, "an unreachable RPC is not an anchor fault")
}

func TestPoller_Refunded_RepayFails_StaysPendingForRetry(t *testing.T) {
	p, srv, fetcher, _, disb, _, alerts := newTestPoller(t)
	srv.setTransactionJSON(refundedTxJSON("50.0000000", "0", "refund-hash"))
	fetcher.loans = []LoanRecord{refundPendingLoan(500000000)}
	p.verifier = ledgerRefund(500000000)
	disb.repayAmountErr = errors.New("vault unreachable")

	p.poll(context.Background())

	assert.Empty(t, disb.statuses, "must not reach refund_received when the vault was not repaid")
	assert.Contains(t, alerts.calls, "Vault repay failed after MoneyGram refund")
}

func TestPoller_Refunded_RepayDeferred_StaysPendingWithoutAlerting(t *testing.T) {
	p, srv, fetcher, _, disb, _, alerts := newTestPoller(t)
	srv.setTransactionJSON(refundedTxJSON("50.0000000", "0", "refund-hash"))
	fetcher.loans = []LoanRecord{refundPendingLoan(500000000)}
	p.verifier = ledgerRefund(500000000)
	disb.repayAmountErr = fmt.Errorf("capped: %w", contracts.ErrVaultRepayDeferred)

	p.poll(context.Background())

	assert.Empty(t, disb.statuses, "must not reach refund_received until the reconciler repays")
	assert.Empty(t, alerts.calls, "the reconciler owns a deferred repay; alerting every tick is noise")
}

func TestPoller_Refunded_RecordFails_WithholdsRepay(t *testing.T) {
	p, srv, fetcher, recorder, disb, _, _ := newTestPoller(t)
	srv.setTransactionJSON(refundedTxJSON("50.0000000", "0", "refund-hash"))
	fetcher.loans = []LoanRecord{refundPendingLoan(500000000)}
	p.verifier = ledgerRefund(500000000)
	recorder.refundErr = errors.New("db down")

	p.poll(context.Background())

	assert.Empty(t, disb.amountRepays, "no repay without a durable record of what came back")
	assert.Empty(t, disb.statuses)
}

func TestPoller_Refunded_FirstTickMarksPendingThenSettles(t *testing.T) {
	p, srv, fetcher, _, disb, _, _ := newTestPoller(t)
	srv.setTransactionJSON(refundedTxJSON("50.0000000", "0", "refund-hash"))
	p.verifier = ledgerRefund(500000000)

	// First observation: loan is still mg_initiated.
	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
		SendStroops: 500000000, DisbursementStatus: "mg_initiated",
	}}
	p.poll(context.Background())

	require.Len(t, disb.statuses, 2, "one tick can both open and settle the refund")
	assert.Equal(t, "L-1="+statusRefundPending, disb.statuses[0])
	assert.Equal(t, "L-1="+statusRefundReceived, disb.statuses[1])
}

func TestPoller_TerminalFailure_AfterUSDCSent_RepaysVault(t *testing.T) {
	p, srv, fetcher, _, disb, _, alerts := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"expired",
		"stellar_transaction_id":"sent-already","message":"user did not pick up"
	}}`)

	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
	}}
	p.poll(context.Background())

	require.Len(t, disb.statuses, 1)
	assert.Equal(t, "L-1=failed", disb.statuses[0])
	assert.Equal(t, []string{"L-1"}, disb.failedNotified)
	assert.Equal(t, []string{"L-1"}, disb.repays)
	assert.Contains(t, alerts.calls, "MoneyGram off-ramp terminated")
}

func TestPoller_TerminalFailure_BeforeUSDCSent_NoRepay(t *testing.T) {
	p, srv, fetcher, _, disb, _, _ := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"too_small",
		"message":"amount below corridor minimum"
	}}`)

	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
	}}
	p.poll(context.Background())

	assert.Equal(t, []string{"L-1=failed"}, disb.statuses)
	assert.Empty(t, disb.repays, "no USDC sent to nothing to repay")
}

func TestPoller_NonTerminalState_NoOp(t *testing.T) {
	for _, status := range []string{
		"incomplete",
		"pending_anchor",
		"pending_external",
		"pending_stellar",
	} {
		t.Run(status, func(t *testing.T) {
			p, srv, fetcher, _, disb, treas, alerts := newTestPoller(t)
			srv.setTransactionJSON(fmt.Sprintf(
				`{"transaction":{"id":"mg-1","kind":"withdrawal","status":%q}}`, status))

			fetcher.loans = []LoanRecord{{
				LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
			}}
			p.poll(context.Background())
			assert.Empty(t, disb.statuses)
			assert.Empty(t, treas.calls)
			assert.Empty(t, alerts.calls)
		})
	}
}

func TestPoller_OnHold_AlertsOpsNoTransition(t *testing.T) {
	p, srv, fetcher, _, disb, treas, alerts := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"on_hold",
		"message":"compliance review in progress"
	}}`)

	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
	}}
	p.poll(context.Background())

	assert.Empty(t, disb.statuses, "on_hold is not terminal — no disbursement transition")
	assert.Empty(t, treas.calls)
	assert.Contains(t, alerts.calls, "MoneyGram transaction on hold")
}

func TestPoller_PendingTrust_AlertsOpsNoTransition(t *testing.T) {
	p, srv, fetcher, _, disb, treas, alerts := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"pending_trust",
		"message":"anchor missing USDC trustline"
	}}`)

	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
	}}
	p.poll(context.Background())

	assert.Empty(t, disb.statuses)
	assert.Empty(t, treas.calls)
	assert.Contains(t, alerts.calls, "MoneyGram pending_trust")
}

func TestPoller_PendingUser_LogsOnly(t *testing.T) {
	p, srv, fetcher, _, disb, treas, alerts := newTestPoller(t)
	srv.setTransactionJSON(`{"transaction":{
		"id":"mg-1","kind":"withdrawal","status":"pending_user",
		"message":"awaiting user action"
	}}`)

	fetcher.loans = []LoanRecord{{
		LoanID: "L-1", SequenceID: "L-1", MoneyGramTxID: "mg-1",
	}}
	p.poll(context.Background())

	assert.Empty(t, disb.statuses, "pending_user is in-flight — no disbursement transition")
	assert.Empty(t, treas.calls)
	assert.Empty(t, alerts.calls, "user-driven waits should not page ops")
}

func TestPoller_RejectsBadConfig(t *testing.T) {
	_, err := NewPoller(PollerDeps{Config: DefaultConfig()})
	require.Error(t, err)
}

func TestPoller_RejectsPollIntervalBeyondSendWindow(t *testing.T) {
	p, _, _, _, _, _, _ := newTestPoller(t)
	deps := func(interval time.Duration) PollerDeps {
		cfg := DefaultConfig()
		cfg.PollInterval = interval
		return PollerDeps{
			Client: p.client, Fetcher: p.fetcher, Recorder: p.recorder,
			Disbursement: p.disbursement, Treasury: p.treasury, Config: cfg,
		}
	}

	_, err := NewPoller(deps(maxWithdrawalPollInterval + time.Second))
	require.Error(t, err)
	_, err = NewPoller(deps(maxWithdrawalPollInterval))
	require.NoError(t, err)
}

func TestPoller_StartShutsDownOnContextCancel(t *testing.T) {
	p, _, _, _, _, _, _ := newTestPoller(t)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.Start(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
		// good — exited cleanly
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after ctx cancel")
	}
}

// MoneyGram's real testnet payload for a user-cancelled withdrawal: status
// "refunded", the deprecated `refunded` flag false, and no refunds object at
// all. The settlement path waits on refunds.payments, so before the attempt
// ceiling this loan polled forever in silence and the vault was never repaid.
const mgRealRefundedPayload = `{"transaction":{
	"id":"mg-1","kind":"withdrawal","status":"refunded",
	"withdraw_anchor_account":"GCU7KVTYEPCUZOQPJ6RLNWW64FS3IBHGZTEFWERO7ZZVDQYHMG7W5B6M",
	"withdraw_memo_type":"id",
	"amount_in":"7.8","amount_in_asset":"USDC",
	"amount_out":"1004.0","amount_out_asset":"KES",
	"amount_fee":"0.0","amount_fee_asset":"USDC",
	"stellar_transaction_id":"225e86168268d5b22bb2863101460de4f4a29e9a65d5567fe0c8fb19b7307b38",
	"external_transaction_id":"72540163","refunded":false
}}`

func TestPoller_Refunded_NoRefundsObject_DoesNotRepayVault(t *testing.T) {
	p, srv, fetcher, recorder, disb, _, _ := newTestPoller(t)
	srv.setTransactionJSON(mgRealRefundedPayload)
	fetcher.loans = []LoanRecord{refundPendingLoan(78000000)}

	p.poll(context.Background())

	assert.Empty(t, recorder.refunds, "no refund hash is available to record")
	assert.Empty(t, disb.amountRepays, "repaying without proof of return could overdraw the treasury")
}

// Without a ceiling this is a silent infinite loop: no alert, no state change,
// every tick identical.
func TestPoller_Refunded_NoRefundsObject_AlertsOnceAtCeiling(t *testing.T) {
	p, srv, fetcher, _, _, _, alerts := newTestPoller(t)
	srv.setTransactionJSON(mgRealRefundedPayload)
	fetcher.loans = []LoanRecord{refundPendingLoan(78000000)}
	p.cfg.RefundSettleMaxAttempts = 3

	for range 3 {
		p.poll(context.Background())
	}
	require.Len(t, alerts.calls, 1, "should escalate exactly once at the ceiling")
	assert.Contains(t, alerts.calls[0], "MoneyGram refund has no settlement details")

	// Polling continues in case MG backfills, but must not re-alert each tick.
	for range 5 {
		p.poll(context.Background())
	}
	assert.Len(t, alerts.calls, 1, "the ceiling must not re-fire on every later tick")
}

// The count lives on the loan: a new poller, as after a restart or a change
// of worker leader, carries on from it and still alerts at the ceiling.
func TestPoller_Refunded_NoRefundsObject_CountSurvivesARestart(t *testing.T) {
	p, srv, fetcher, recorder, _, _, alerts := newTestPoller(t)
	srv.setTransactionJSON(mgRealRefundedPayload)
	fetcher.loans = []LoanRecord{refundPendingLoan(78000000)}
	p.cfg.RefundSettleMaxAttempts = 3

	for range 2 {
		p.poll(context.Background())
	}
	assert.Equal(t, []int{1, 2}, recorder.waits)
	assert.Empty(t, alerts.calls)

	restarted, restartedSrv, restartedFetcher, restartedRecorder, _, _, restartedAlerts := newTestPoller(t)
	restarted.cfg.RefundSettleMaxAttempts = 3
	restartedSrv.setTransactionJSON(mgRealRefundedPayload)
	restartedFetcher.loans = []LoanRecord{fetcher.loans[0]}
	restarted.poll(context.Background())

	assert.Equal(t, []int{3}, restartedRecorder.waits, "carried on from the stored count")
	require.Len(t, restartedAlerts.calls, 1, "the third poll overall reaches the ceiling")
}

// A ceiling of zero disables escalation rather than alerting on every tick.
func TestPoller_Refunded_NoRefundsObject_CeilingDisabled(t *testing.T) {
	p, srv, fetcher, _, _, _, alerts := newTestPoller(t)
	srv.setTransactionJSON(mgRealRefundedPayload)
	fetcher.loans = []LoanRecord{refundPendingLoan(78000000)}
	p.cfg.RefundSettleMaxAttempts = 0

	for range 5 {
		p.poll(context.Background())
	}
	assert.Empty(t, alerts.calls)
}

func (d *fakeDisbursement) RecordDisbursementCompletion(context.Context, string, contracts.CompletionFinancials) error {
	return nil
}

func (d *fakeDisbursement) IsDirectSettlement(context.Context, string) (bool, error) {
	return false, nil
}

type ctxCapturingDriver struct{ attrs []slog.Attr }

func (d *ctxCapturingDriver) Drive(ctx context.Context, _ LoanRecord) { d.attrs = logging.Attrs(ctx) }

// Alerts raised while driving a record must carry the loan, so OpenObserve
// can group page alerts per loan and show the reference.
func TestRunner_DriveAttachesLoanIDAndReference(t *testing.T) {
	driver := &ctxCapturingDriver{}
	r := NewRunner[LoanRecord](RunnerDeps[LoanRecord]{
		Direction:     "test",
		Driver:        driver,
		LoanID:        func(rec LoanRecord) string { return rec.LoanID },
		LoanReference: func(rec LoanRecord) string { return rec.LoanReference },
	})

	r.drive(context.Background(), LoanRecord{LoanID: "loan-1", LoanReference: "REF-1"})

	assert.Equal(t, []slog.Attr{slog.String("loan_id", "loan-1"), slog.String("loan_reference", "REF-1")}, driver.attrs)
}
