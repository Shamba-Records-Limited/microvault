package mgpoller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/Shamba-Records-Limited/microvault/pkg/alerts"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/moneygram"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/stellaranchor"
	"github.com/Shamba-Records-Limited/microvault/pkg/stellar"
	"github.com/Shamba-Records-Limited/microvault/pkg/utils"
)

// The deposit direction: cash in at an agent counter, settling a borrower's
// loan. Cadence lives in repayment_next_poll_at, not the ticker — see doc.go.

// RepaymentRecord is the projection of a loan row with a borrower repayment in
// flight. The lending module builds these from rows whose repayment_status is
// one of the live states and whose repayment_next_poll_at is due.
type RepaymentRecord struct {
	LoanID        string
	LoanReference string
	SequenceID    string // = loans.ramp_sequence_id; the handle notifications use
	MoneyGramTxID string // = loans.repayment_mg_tx_id

	// ChildAccountIndex re-derives the SEP-10 memo. The deposit was created
	// under a JWT scoped to this borrower, which is what attributes the
	// MoneyGram transaction to them — not any field on the transaction.
	ChildAccountIndex uint32

	// BorrowerAddress is the child account's Stellar address, carried onto the
	// vault's Repaid event by repay_for. Attribution only: the treasury is the
	// payer and the borrower authorizes nothing.
	BorrowerAddress string

	// PayoffStroops is the payoff quoted and locked at initiation. Borrow-index
	// movement since then does not change what the borrower owes.
	PayoffStroops int64

	// VaultAttempts is how many times the treasury-to-vault leg has already
	// failed for this loan. Durable, so a restart does not reset the ceiling.
	VaultAttempts int

	// ReferenceSent marks the one SMS carrying MoneyGram's deposit reference,
	// which is what the borrower quotes at the counter to pay in.
	ReferenceSent bool

	RepaymentStatus string
	ExpiresAt       time.Time
	ReminderSent    bool
	PhoneNumber     string
	UserID          string
}

// Repayment status strings the deposit driver writes. These match the
// LoanRepaymentStatus* constants in the lending module's loan model, hardcoded
// here for the same reason the disbursement ones are: this package cannot
// import the lending module without a layering inversion.
const (
	repaymentInitiated     = "initiated"
	repaymentFundsReceived = "funds_received"
	repaymentSettled       = "settled"
	repaymentExpired       = "expired"
	repaymentFailed        = "failed"
)

// RepaymentFetcher returns the repayments due for evaluation this tick.
// Implementations select loans whose repayment_status is initiated or
// funds_received and whose repayment_next_poll_at has passed.
type RepaymentFetcher interface {
	GetDueRepayments(ctx context.Context, limit int) ([]RepaymentRecord, error)
}

// RepaymentRecorder writes the deposit driver's state transitions.
//
// Each method is the whole of one transition, so a crash between two of them
// leaves the loan in a state the next tick can resume from rather than a
// half-applied one.
type RepaymentRecorder interface {
	// RecordDepositUpdate persists the latest fields from a polled deposit
	// transaction. Idempotent.
	RecordDepositUpdate(ctx context.Context, loanID string, tx *stellaranchor.Transaction) error

	// MarkFundsReceived records the borrower's cash reaching the treasury as
	// USDC. loans.status deliberately does not move until the vault leg lands.
	MarkFundsReceived(ctx context.Context, loanID string, tx *stellaranchor.Transaction) error

	// MarkSettled records the confirmed treasury-to-vault leg and the amount
	// it repaid. This is the transition that flips loans.status to repaid.
	MarkSettled(ctx context.Context, loanID string, vaultTxHash string, vaultAmountStroops int64) error

	// MarkExpired releases the quote lock after the cash-in window elapsed
	// without the borrower paying, returning the loan to its prior status.
	MarkExpired(ctx context.Context, loanID string) error

	// MarkFailed ends the rail before any funds moved. Never used for a failed
	// vault leg: money already on the treasury stays at funds_received so
	// reconciliation keeps retrying.
	MarkFailed(ctx context.Context, loanID string, reason string) error

	// MarkReminderSent is written before the SMS, so a failed send is not
	// retried on every tick. It records a notification, not a movement of
	// money, which is why it needs its own marker.
	MarkReminderSent(ctx context.Context, loanID string) error

	// ScheduleNextPoll sets when this repayment should next be looked at.
	ScheduleNextPoll(ctx context.Context, loanID string, at time.Time) error

	// MarkReferenceSent stamps the deposit-reference SMS before it is sent, so
	// a failing provider is not retried on every tick for the rest of the
	// window. Same reasoning as MarkReminderSent.
	MarkReferenceSent(ctx context.Context, loanID string) error

	// RecordVaultAttempt increments the failed-vault-leg counter. Written
	// after each failure so the count survives a restart, which is what makes
	// the escalation ceiling meaningful.
	RecordVaultAttempt(ctx context.Context, loanID string, attempts int) error

	// MarkVaultOutcomeUnknown parks a repayment whose repay_for may have
	// landed, taking it out of the due set until ops verify it on-chain.
	MarkVaultOutcomeUnknown(ctx context.Context, loanID string) error
}

// VaultRepayer settles the on-chain leg, treasury to vault, attributed to the
// borrower. It repays the loan's debt at the current borrow index, not the
// borrower's quoted payoff: the service fee and any quote surplus stay with
// the treasury.
// RepayForBorrower must be safe to call again after any outcome: a repay that
// already landed returns its hash rather than repaying twice, and one still
// unconfirmed returns ErrVaultLegPending.
type VaultRepayer interface {
	RepayForBorrower(ctx context.Context, loanID, borrowerAddress string) (txHash string, amountStroops int64, err error)
}

// ErrVaultLegPending reports a repay submitted earlier whose outcome the
// ledger cannot settle yet. The driver polls again later.
var ErrVaultLegPending = errors.New("vault repay is still unconfirmed")

// RepaymentNotifier sends the borrower-facing messages for the cash-in rail.
// Optional: a nil notifier logs instead, which keeps the state machine
// testable without a notification stack.
type RepaymentNotifier interface {
	// NotifyRepaymentReference carries MoneyGram's deposit reference once the
	// borrower has committed in the webview. Without it they reach the counter
	// with nothing to quote.
	NotifyRepaymentReference(ctx context.Context, loanID, reference string) error

	// NotifyRepaymentMoreInfo carries MoneyGram's transaction page instead,
	// for the case where no reference has been issued. See sendPayInstructions.
	NotifyRepaymentMoreInfo(ctx context.Context, loanID string) error

	NotifyRepaymentReceived(ctx context.Context, loanID string) error
	NotifyRepaymentReminder(ctx context.Context, loanID string) error
	NotifyRepaymentExpired(ctx context.Context, loanID string) error

	// NotifyLoanRepaid confirms the treasury-to-vault leg confirmed and the
	// loan is closed — sent once, right after MarkSettled records it.
	NotifyLoanRepaid(ctx context.Context, loanID string) error
}

// DepositDriver drives the borrower repayment cash-in state machine.
type DepositDriver struct {
	client   *moneygram.Client
	fetcher  RepaymentFetcher
	recorder RepaymentRecorder
	vault    VaultRepayer
	notifier RepaymentNotifier
	alerts   AlertService
	cfg      PollerConfig
	logger   *slog.Logger
	now      func() time.Time

	runner *Runner[RepaymentRecord]
}

// DepositDriverDeps are the collaborators and settings a DepositDriver needs.
// Client, Fetcher, Recorder and Vault are required; Notifier, Alerts and
// Logger may be nil.
type DepositDriverDeps struct {
	Client   *moneygram.Client
	Fetcher  RepaymentFetcher
	Recorder RepaymentRecorder
	Vault    VaultRepayer
	Notifier RepaymentNotifier
	Alerts   AlertService
	Config   PollerConfig
	Logger   *slog.Logger
	// DB gates each tick on an advisory lock; see RunnerDeps.DB. Optional.
	DB *sql.DB
}

// NewDepositDriver validates the dependencies and returns a DepositDriver.
func NewDepositDriver(deps DepositDriverDeps) (*DepositDriver, error) {
	const direction = "deposit"

	client, fetcher := deps.Client, deps.Fetcher
	recorder, vault := deps.Recorder, deps.Vault

	if missing, found := firstMissing([]dep{
		{"moneygram_client", client == nil},
		{"repayment_fetcher", fetcher == nil},
		{"repayment_recorder", recorder == nil},
		{"vault_repayer", vault == nil},
	}); found {
		return nil, missingDep(direction, missing.name)
	}

	cfg := deps.Config.withDepositDefaults()
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}

	d := &DepositDriver{
		client:   client,
		fetcher:  fetcher,
		recorder: recorder,
		vault:    vault,
		notifier: deps.Notifier,
		alerts:   deps.Alerts,
		cfg:      cfg,
		logger:   logger.With("component", "mgpoller"),
		now:      time.Now,
	}
	// Two-step because the runner's Driver is the driver itself.
	d.runner = NewRunner(RunnerDeps[RepaymentRecord]{
		Direction:     direction,
		Interval:      cfg.DepositPollInterval,
		MaxBatch:      cfg.DepositMaxBatch,
		Fetcher:       FetchFunc[RepaymentRecord](fetcher.GetDueRepayments),
		Driver:        d,
		Logger:        d.logger,
		DB:            deps.DB,
		LoanID:        func(r RepaymentRecord) string { return r.LoanID },
		LoanReference: func(r RepaymentRecord) string { return r.LoanReference },
	})
	return d, nil
}

// Start runs the deposit driver until ctx is cancelled.
func (d *DepositDriver) Start(ctx context.Context) { d.runner.Start(ctx) }

// poll runs a single deposit cycle.
func (d *DepositDriver) poll(ctx context.Context) { d.runner.poll(ctx) }

// Drive evaluates one repayment and applies the appropriate transition.
// Errors are logged but never abort the batch.
func (d *DepositDriver) Drive(ctx context.Context, rec RepaymentRecord) {
	if rec.MoneyGramTxID == "" {
		d.logger.WarnContext(ctx, "repayment has no MoneyGram transaction id, skipping",
			"loan_id", rec.LoanID, "sequence_id", rec.SequenceID)
		return
	}

	childMemo := stellaranchor.ChildAccountMemo(d.client.TreasuryAddress(), rec.ChildAccountIndex)
	tx, err := d.client.GetTransaction(ctx, childMemo, rec.MoneyGramTxID)
	if err != nil {
		d.logger.ErrorContext(ctx, "GetTransaction failed",
			"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID, "error", err)
		// Reschedule anyway: without this a transient MoneyGram outage would
		// leave next_poll_at in the past and the row spinning every tick.
		d.reschedule(ctx, rec, d.cfg.DepositIdleBackoff)
		return
	}

	// Unconditional: every branch below can return without logging, which
	// makes a parked transaction indistinguishable from a stalled poller.
	d.logger.InfoContext(ctx, "MoneyGram deposit polled",
		"loan_id", rec.LoanID,
		"mg_tx_id", rec.MoneyGramTxID,
		"status", tx.Status,
		"mg_stellar_tx_id", tx.StellarTransactionID,
		"to", tx.To,
		"external_transaction_id", tx.ExternalTransactionID,
		"deposit_memo", tx.DepositMemo,
		"deposit_memo_type", tx.DepositMemoType,
		"more_info_url", tx.MoreInfoURL,
		"message", tx.Message,
	)

	// MoneyGram's own deadline binds, not REPAYMENT_WINDOW. Applied to this
	// tick's copy as well as persisted, so expiry uses it now.
	if deadline, ok := parseAnchorTime(tx.UserActionRequiredBy); ok {
		rec.ExpiresAt = deadline
	}

	if err := d.recorder.RecordDepositUpdate(ctx, rec.LoanID, tx); err != nil {
		d.logger.WarnContext(ctx, "failed to persist deposit update",
			"loan_id", rec.LoanID, "error", err)
	}

	// Checked on every tick rather than inside one status branch. Tying the
	// send to a nominated status means guessing which one the artifact arrives
	// at. Any tick that sees one and no marker sends it.
	d.sendPayInstructionsOnce(ctx, rec, tx)

	switch tx.Status {
	case stellaranchor.StatusIncomplete:
		// The borrower has not finished the webview. This is where a deposit
		// spends most of its life, and the only status the window expires from
		// — a borrower who has committed and is standing at a counter must not
		// have the quote pulled out from under them.
		d.handleIncomplete(ctx, rec, tx)

	case stellaranchor.StatusPendingUserTransferStart:
		// Committed: agent chosen, walking to the counter.
		// They tend to pay within the hour, so poll on the active cadence.
		d.reschedule(ctx, rec, d.cfg.DepositActiveBackoff)

	case stellaranchor.StatusCompleted:
		d.handleCompleted(ctx, rec, tx)

	case stellaranchor.StatusRefunded:
		// MoneyGram returned the borrower's cash. Their money is back and the
		// loan is untouched, so this ends the rail rather than failing a debt.
		d.failRepayment(ctx, rec, "MoneyGram refunded the deposit: "+tx.Message)

	case stellaranchor.StatusTooSmall, stellaranchor.StatusTooLarge:
		// Our own floor should have kept us out of these. Alert as well as
		// fail: it means the amount gate and MoneyGram's limits disagree.
		d.alertOps(ctx, "MoneyGram deposit outside anchor limits",
			fmt.Sprintf("Loan %s: MG reported %s for a %d stroop payoff. Check the repayment amount gate against MG's deposit limits. Message: %s",
				rec.LoanID, tx.Status, rec.PayoffStroops, tx.Message))
		d.failRepayment(ctx, rec, fmt.Sprintf("MoneyGram reported %s", tx.Status))

	case stellaranchor.StatusExpired, stellaranchor.StatusNoMarket, stellaranchor.StatusError:
		d.failRepayment(ctx, rec, fmt.Sprintf("MoneyGram reported %s: %s", tx.Status, tx.Message))

	case stellaranchor.StatusOnHold:
		d.logger.WarnContext(ctx, "MoneyGram deposit on hold",
			"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID, "message", tx.Message)
		d.alertOps(ctx, "MoneyGram deposit on hold",
			fmt.Sprintf("Loan %s: MG on_hold for additional checks. Message: %s",
				rec.LoanID, tx.Message))
		d.reschedule(ctx, rec, d.cfg.DepositActiveBackoff)

	case stellaranchor.StatusPendingUserTransferComplete,
		stellaranchor.StatusPendingAnchor,
		stellaranchor.StatusPendingExternal,
		stellaranchor.StatusPendingStellar,
		stellaranchor.StatusPendingTrust,
		stellaranchor.StatusPendingUser:
		// In flight on someone else's side. Status is already logged above.
		d.reschedule(ctx, rec, d.cfg.DepositActiveBackoff)

	default:
		d.logger.WarnContext(ctx, "unexpected MoneyGram deposit status",
			"loan_id", rec.LoanID, "status", tx.Status)
		d.reschedule(ctx, rec, d.cfg.DepositIdleBackoff)
	}
}

// handleIncomplete covers the borrower who has not committed yet: expire the
// window if it has run out, otherwise remind them once as it approaches.
func (d *DepositDriver) handleIncomplete(ctx context.Context, rec RepaymentRecord, tx *stellaranchor.Transaction) {
	now := d.now()

	if !rec.ExpiresAt.IsZero() && !now.Before(rec.ExpiresAt) {
		d.expireRepayment(ctx, rec)
		return
	}

	if d.shouldRemind(rec, tx, now) {
		sent := d.notify("reminder", rec, func(n RepaymentNotifier) error {
			return n.NotifyRepaymentReminder(ctx, rec.LoanID)
		})
		if sent {
			if err := d.recorder.MarkReminderSent(ctx, rec.LoanID); err != nil {
				d.logger.ErrorContext(ctx, "sent repayment reminder but could not record it, may resend next tick",
					"loan_id", rec.LoanID, "error", err)
			}
		}
	}

	d.reschedule(ctx, rec, d.cfg.DepositIdleBackoff)
}

// shouldRemind reports whether the single pre-expiry reminder is due. The lead
// is capped at a fraction of the window that actually applies.
func (d *DepositDriver) shouldRemind(rec RepaymentRecord, tx *stellaranchor.Transaction, now time.Time) bool {
	if rec.ReminderSent || rec.ExpiresAt.IsZero() || d.cfg.DepositReminderBefore <= 0 {
		return false
	}
	return !now.Before(rec.ExpiresAt.Add(-d.reminderLead(rec, tx)))
}

// reminderLead is how long before expiry the reminder goes out, measured from
// started_at. Falls back to the configured lead when started_at is missing.
func (d *DepositDriver) reminderLead(rec RepaymentRecord, tx *stellaranchor.Transaction) time.Duration {
	lead := d.cfg.DepositReminderBefore

	startedAt, ok := parseAnchorTime(tx.StartedAt)
	if !ok {
		return lead
	}
	window := rec.ExpiresAt.Sub(startedAt)
	if window <= 0 {
		return lead
	}
	if capped := window / reminderLeadDivisor; lead > capped {
		lead = capped
	}
	return lead
}

// reminderLeadDivisor caps the reminder lead at this fraction of the remaining
// window. A quarter leaves the borrower most of the window before being
// nudged, and still gives them hours to act afterwards.
const reminderLeadDivisor = 4

// parseAnchorTime reads a SEP-24 timestamp. Anchors send RFC 3339; anything
// else is ignored rather than guessed at, since a misparsed deadline would
// expire a live deposit.
func parseAnchorTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// handleCompleted settles a deposit whose cash reached the treasury. The
// borrower is told before the vault leg is attempted; see doc.go.
func (d *DepositDriver) handleCompleted(ctx context.Context, rec RepaymentRecord, tx *stellaranchor.Transaction) {
	if rec.RepaymentStatus != repaymentFundsReceived {
		if err := d.recorder.MarkFundsReceived(ctx, rec.LoanID, tx); err != nil {
			d.logger.ErrorContext(ctx, "failed to mark funds received, retrying next tick",
				"loan_id", rec.LoanID, "error", err)
			d.reschedule(ctx, rec, d.cfg.DepositActiveBackoff)
			return
		}
		d.notify("received", rec, func(n RepaymentNotifier) error {
			return n.NotifyRepaymentReceived(ctx, rec.LoanID)
		})
	}

	if rec.BorrowerAddress == "" {
		// Without the borrower we could still call plain repay, but that would
		// silently drop the attribution the whole rail exists to produce.
		d.logger.ErrorContext(ctx, "repayment has no borrower address, cannot attribute vault repay",
			"loan_id", rec.LoanID)
		d.alertOps(ctx, "Repayment missing borrower address",
			fmt.Sprintf("Loan %s: funds received but no child account address to attribute repay_for. Vault leg withheld.", rec.LoanID))
		d.reschedule(ctx, rec, d.cfg.DepositActiveBackoff)
		return
	}
	if rec.PayoffStroops <= 0 {
		d.logger.ErrorContext(ctx, "repayment has no locked payoff, cannot repay vault",
			"loan_id", rec.LoanID, "payoff_stroops", rec.PayoffStroops)
		d.alertOps(ctx, "Repayment missing locked payoff",
			fmt.Sprintf("Loan %s: funds received but repayment_payoff_stroops is %d. Vault leg withheld.", rec.LoanID, rec.PayoffStroops))
		d.reschedule(ctx, rec, d.cfg.DepositActiveBackoff)
		return
	}

	// Record what arrived versus what was quoted. The vault leg repays the
	// loan's debt, which the treasury owes whatever arrived.
	d.checkDepositShortfall(ctx, rec, tx)

	hash, repaid, err := d.vault.RepayForBorrower(ctx, rec.LoanID, rec.BorrowerAddress)
	if errors.Is(err, ErrVaultLegPending) {
		d.logger.InfoContext(ctx, "vault repay_for still unconfirmed; polling again", "loan_id", rec.LoanID)
		d.reschedule(ctx, rec, d.cfg.DepositActiveBackoff)
		return
	}
	if OutcomeUnknown(err) {
		d.vaultOutcomeUnknown(ctx, rec, err)
		return
	}
	if err != nil {
		d.vaultLegFailed(ctx, rec, err)
		return
	}

	if err := d.recorder.MarkSettled(ctx, rec.LoanID, hash, repaid); err != nil {
		// The chain moved but the row did not. The repayer returns the landed
		// repay on the next call, so retrying settles the row without paying
		// twice.
		d.logger.ErrorContext(ctx, "vault repay_for succeeded but settlement was not recorded",
			"loan_id", rec.LoanID, "vault_tx_hash", hash, "error", err)
		d.alertOps(ctx, "Repayment settled on-chain but not recorded",
			fmt.Sprintf("Loan %s: repay_for landed as %s but the loan row was not updated; retrying the record.", rec.LoanID, hash))
		d.reschedule(ctx, rec, d.cfg.DepositActiveBackoff)
		return
	}

	d.logger.InfoContext(ctx, "repayment settled",
		"loan_id", rec.LoanID,
		"borrower", rec.BorrowerAddress,
		"payoff_stroops", rec.PayoffStroops,
		"vault_repaid_stroops", repaid,
		"vault_tx_hash", hash)

	d.notify("repaid", rec, func(n RepaymentNotifier) error {
		return n.NotifyLoanRepaid(ctx, rec.LoanID)
	})
}

// checkDepositShortfall compares what MoneyGram credited against the quote.
// Reports only: a shortfall is a slow treasury drain, so it alerts.
func (d *DepositDriver) checkDepositShortfall(ctx context.Context, rec RepaymentRecord, tx *stellaranchor.Transaction) {
	arrived, ok := utils.ParseDecimalStroops(tx.AmountOut)
	if !ok || arrived <= 0 {
		d.logger.Warn("deposit completed without a readable amount_out",
			"loan_id", rec.LoanID, "amount_out", tx.AmountOut, "amount_out_asset", tx.AmountOutAsset)
		return
	}

	shortfall := rec.PayoffStroops - arrived
	if shortfall <= 0 {
		d.logger.Info("deposit credited in full",
			"loan_id", rec.LoanID, "arrived_stroops", arrived, "payoff_stroops", rec.PayoffStroops)
		return
	}

	feeTotal := ""
	if tx.FeeDetails != nil {
		feeTotal = tx.FeeDetails.Total
	}

	d.logger.Error("deposit credited less than the quoted payoff",
		"loan_id", rec.LoanID,
		"arrived_stroops", arrived,
		"payoff_stroops", rec.PayoffStroops,
		"shortfall_stroops", shortfall,
		"amount_out", tx.AmountOut,
		"amount_out_asset", tx.AmountOutAsset,
		"fee_total", feeTotal)

	d.alertOps(ctx, "Repayment deposit short of the quoted payoff",
		fmt.Sprintf("Loan %s: MoneyGram credited %d stroops against a quoted payoff of %d — short by %d. "+
			"The vault is being repaid the full payoff, so the treasury absorbs the difference. "+
			"amount_out=%s %s, fee_total=%s.",
			rec.LoanID, arrived, rec.PayoffStroops, shortfall,
			tx.AmountOut, tx.AmountOutAsset, feeTotal))
}

// vaultLegFailed records a failed treasury-to-vault leg. The borrower is never
// told and the retry never stops; the ceiling only decides when ops are.
func (d *DepositDriver) vaultLegFailed(ctx context.Context, rec RepaymentRecord, cause error) {
	attempts := rec.VaultAttempts + 1

	d.logger.ErrorContext(ctx, "vault repay_for failed — borrower USDC held in treasury",
		"loan_id", rec.LoanID,
		"borrower", rec.BorrowerAddress,
		"amount_stroops", rec.PayoffStroops,
		"attempts", attempts,
		"max_attempts", d.cfg.DepositVaultMaxAttempts,
		"error", cause)

	if err := d.recorder.RecordVaultAttempt(ctx, rec.LoanID, attempts); err != nil {
		// Losing the count is not fatal to the retry, but it does mean the
		// ceiling may never be reached, so it is worth its own line.
		d.logger.ErrorContext(ctx, "failed to record vault repay attempt; escalation ceiling may not fire",
			"loan_id", rec.LoanID, "attempts", attempts, "error", err)
	}

	// Attempts only ever increment, so equality fires exactly once. Alerting on
	// >= instead would page ops on every subsequent tick.
	if attempts == d.cfg.DepositVaultMaxAttempts {
		d.alertOps(ctx, "Repayment vault leg stuck",
			fmt.Sprintf("Loan %s: repay_for has failed %d times. The borrower paid, their USDC is on the treasury, "+
				"and the loan is still open. Borrower %s, amount %d stroops. Last error: %v",
				rec.LoanID, attempts, rec.BorrowerAddress, rec.PayoffStroops, cause))
	}

	backoff := d.cfg.DepositActiveBackoff
	if attempts >= d.cfg.DepositVaultMaxAttempts {
		backoff = d.cfg.DepositVaultRetryBackoff
	}
	d.reschedule(ctx, rec, backoff)
}

// OutcomeUnknown reports whether a submit error leaves open that the
// transaction landed.
func OutcomeUnknown(err error) bool {
	return errors.Is(err, stellar.ErrSubmissionUnconfirmed) || errors.Is(err, stellar.ErrTransactionTimeout) ||
		errors.Is(err, stellar.ErrUnknownTransactionStatus) || errors.Is(err, stellar.ErrContextCancelled)
}

// vaultOutcomeUnknown parks a repayment whose repay_for may have landed so it
// is never resubmitted automatically.
func (d *DepositDriver) vaultOutcomeUnknown(ctx context.Context, rec RepaymentRecord, cause error) {
	d.logger.ErrorContext(ctx, "vault repay_for outcome unknown — parked for on-chain verification",
		"loan_id", rec.LoanID,
		"borrower", rec.BorrowerAddress,
		"amount_stroops", rec.PayoffStroops,
		"error", cause)

	if err := d.recorder.MarkVaultOutcomeUnknown(ctx, rec.LoanID); err != nil {
		d.logger.ErrorContext(ctx, "failed to park repayment with unknown vault outcome",
			"loan_id", rec.LoanID, "error", err)
		d.reschedule(ctx, rec, d.cfg.DepositVaultRetryBackoff)
	}

	d.alertOps(ctx, "Repayment vault leg outcome unknown",
		fmt.Sprintf("Loan %s: repay_for of %d stroops for borrower %s may have landed (%v). "+
			"The repayment is parked. Verify on-chain, then settle it with the tx hash or set repayment_status back to funds_received to retry.",
			rec.LoanID, rec.PayoffStroops, rec.BorrowerAddress, cause))
}

// sendPayInstructionsOnce tells the borrower how to hand over the cash,
// preferring the reference over the transaction page. See doc.go.
func (d *DepositDriver) sendPayInstructionsOnce(ctx context.Context, rec RepaymentRecord, tx *stellaranchor.Transaction) {
	if rec.ReferenceSent {
		return
	}

	reference := strings.TrimSpace(tx.ExternalTransactionID)
	if reference == "" && strings.TrimSpace(tx.MoreInfoURL) == "" {
		d.logger.DebugContext(ctx, "no deposit reference or transaction page yet",
			"loan_id", rec.LoanID, "status", tx.Status)
		return
	}

	kind, send := "more_info", func(n RepaymentNotifier) error { return n.NotifyRepaymentMoreInfo(ctx, rec.LoanID) }
	if reference != "" {
		kind = "reference"
		send = func(n RepaymentNotifier) error { return n.NotifyRepaymentReference(ctx, rec.LoanID, reference) }
	}
	d.logger.InfoContext(ctx, "sending deposit pay instructions", "kind", kind, "loan_id", rec.LoanID)

	if !d.notifyPayInstructions(ctx, kind, rec, send) {
		return
	}
	if err := d.recorder.MarkReferenceSent(ctx, rec.LoanID); err != nil {
		d.logger.ErrorContext(ctx, "sent deposit instructions but could not record it, may resend next tick",
			"loan_id", rec.LoanID, "error", err)
	}
}

// notifyPayInstructions sends the message the borrower cannot pay without.
// The marker is already spent, so a failure alerts rather than logs.
func (d *DepositDriver) notifyPayInstructions(ctx context.Context, kind string, rec RepaymentRecord, send func(RepaymentNotifier) error) bool {
	if d.notifier == nil {
		d.logger.Error("no repayment notifier configured, borrower cannot be told how to pay",
			"kind", kind, "loan_id", rec.LoanID)
		d.alertOps(ctx, "Repayment instructions not delivered",
			fmt.Sprintf("Loan %s: no notifier is wired.", rec.LoanID))
		return false
	}

	if err := send(d.notifier); err != nil {
		d.logger.Error("borrower was not told how to pay, will retry next tick",
			"kind", kind, "loan_id", rec.LoanID, "error", err)
		return false
	}
	return true
}

// expireRepayment releases the quote lock after the window elapsed.
func (d *DepositDriver) expireRepayment(ctx context.Context, rec RepaymentRecord) {
	if err := d.recorder.MarkExpired(ctx, rec.LoanID); err != nil {
		d.logger.ErrorContext(ctx, "failed to expire repayment, retrying next tick",
			"loan_id", rec.LoanID, "error", err)
		d.reschedule(ctx, rec, d.cfg.DepositIdleBackoff)
		return
	}
	d.logger.InfoContext(ctx, "repayment window expired",
		"loan_id", rec.LoanID, "expires_at", rec.ExpiresAt)
	d.notify("expired", rec, func(n RepaymentNotifier) error {
		return n.NotifyRepaymentExpired(ctx, rec.LoanID)
	})
}

// failRepayment ends the rail before any funds moved.
func (d *DepositDriver) failRepayment(ctx context.Context, rec RepaymentRecord, reason string) {
	if err := d.recorder.MarkFailed(ctx, rec.LoanID, reason); err != nil {
		d.logger.ErrorContext(ctx, "failed to mark repayment failed, retrying next tick",
			"loan_id", rec.LoanID, "error", err)
		d.reschedule(ctx, rec, d.cfg.DepositIdleBackoff)
		return
	}
	d.logger.InfoContext(ctx, "repayment failed", "loan_id", rec.LoanID, "reason", reason)
	d.notify("expired", rec, func(n RepaymentNotifier) error {
		return n.NotifyRepaymentExpired(ctx, rec.LoanID)
	})
}

// reschedule sets the next poll time, clamping to a sane floor so a
// misconfigured zero interval cannot turn the driver into a spin loop.
func (d *DepositDriver) reschedule(ctx context.Context, rec RepaymentRecord, in time.Duration) {
	if in <= 0 {
		in = defaultDepositActiveBackoff
	}
	if err := d.recorder.ScheduleNextPoll(ctx, rec.LoanID, d.now().Add(in)); err != nil {
		d.logger.WarnContext(ctx, "failed to schedule next poll",
			"loan_id", rec.LoanID, "in", in, "error", err)
	}
}

// notify sends one borrower message, tolerating a nil notifier.
func (d *DepositDriver) notify(kind string, rec RepaymentRecord, send func(RepaymentNotifier) error) bool {
	if d.notifier == nil {
		d.logger.Warn("no repayment notifier configured, message not sent",
			"kind", kind, "loan_id", rec.LoanID)
		return false
	}
	if err := send(d.notifier); err != nil {
		d.logger.Warn("failed to send repayment notification",
			"kind", kind, "loan_id", rec.LoanID, "error", err)
		return false
	}
	return true
}

func (d *DepositDriver) alertOps(ctx context.Context, subject, message string) {
	alerts.Raise(ctx, d.alerts, d.logger, subject, message)
}
