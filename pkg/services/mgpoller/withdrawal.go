package mgpoller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/Shamba-Records-Limited/microvault/pkg/telemetry"

	"github.com/Shamba-Records-Limited/microvault/pkg/contracts"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/offramp"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/stellaranchor"
	"github.com/Shamba-Records-Limited/microvault/pkg/stellar/rpc"
	"github.com/Shamba-Records-Limited/microvault/pkg/stellar/types"
	"github.com/Shamba-Records-Limited/microvault/pkg/utils"
)

// This file holds the withdrawal direction: cash out, treasury to MoneyGram to
// an agent counter. It is one implementation of Runner's Driver — the state
// machine only, with the ticker and batching left to runner.go.

// Disbursement status strings the poller writes, duplicated from the lending
// module's loan model to avoid a layering inversion. statusRefundPending is not
// in that enum yet.
const (
	statusProcessing     = "processing"
	statusCompleted      = "completed"
	statusFailed         = "failed"
	statusRefundPending  = "refund_pending"
	statusRefundReceived = "refund_received"
)

const payoutSendWindow = 30 * time.Minute

const subjectSendUnresolvable = "MoneyGram USDC send outcome unresolvable"

const subjectPayoutBlocked = "MoneyGram payout blocked before send"

// refundAssetCode is the asset a MoneyGram refund must arrive in. A payment in
// any other asset is not a settlement of this loan.
const refundAssetCode = "USDC"

// driveLoan evaluates a single loan and applies the appropriate state
// transition. Errors are logged but never abort the batch — every loan
// gets its turn each tick.
func (p *Poller) driveLoan(ctx context.Context, rec LoanRecord) {
	if rec.MoneyGramTxID == "" {
		p.logger.WarnContext(ctx, "loan has no MoneyGram transaction id, skipping",
			"loan_id", rec.LoanID, "sequence_id", rec.SequenceID)
		return
	}

	childMemo := stellaranchor.ChildAccountMemo(p.client.TreasuryAddress(), rec.ChildAccountIndex)
	tx, err := p.client.GetTransaction(ctx, childMemo, rec.MoneyGramTxID)
	if err != nil {
		p.logger.ErrorContext(ctx, "GetTransaction failed",
			"loan_id", rec.LoanID,
			"mg_tx_id", rec.MoneyGramTxID,
			"error", err)
		return
	}

	// Unconditional: every branch below can return without logging, which
	// makes a parked transaction indistinguishable from a stalled poller.
	p.logger.InfoContext(ctx, "MoneyGram transaction polled",
		"loan_id", rec.LoanID,
		"mg_tx_id", rec.MoneyGramTxID,
		"status", tx.Status,
		"mg_stellar_tx_id", tx.StellarTransactionID,
		"withdraw_anchor_account", tx.WithdrawAnchorAccount,
		"message", tx.Message,
	)

	// Always persist the latest fields — pending_user_transfer_complete
	// is the one that matters most (carries amount_out + reference) but
	// having amount_in available earlier is harmless.
	if err := p.recorder.RecordTransactionUpdate(ctx, rec.LoanID, tx); err != nil {
		p.logger.WarnContext(ctx, "failed to persist transaction update",
			"loan_id", rec.LoanID, "error", err)
	}

	switch tx.Status {
	case stellaranchor.StatusPendingUserTransferStart:
		p.handlePendingUserTransferStart(ctx, rec, tx)

	case stellaranchor.StatusPendingUserTransferComplete:
		p.handlePendingUserTransferComplete(ctx, rec, tx)

	case stellaranchor.StatusCompleted:
		p.handleCompleted(ctx, rec, tx)

	case stellaranchor.StatusRefunded:
		p.handleRefunded(ctx, rec, tx)

	case stellaranchor.StatusExpired,
		stellaranchor.StatusNoMarket,
		stellaranchor.StatusTooSmall,
		stellaranchor.StatusTooLarge,
		stellaranchor.StatusError:
		p.handleTerminalFailure(ctx, rec, tx)

	case stellaranchor.StatusOnHold:
		// MG paused the transaction for additional checks (compliance,
		// fraud review). Not terminal, but it can sit here for a while —
		// alert ops so a human can chase MG support if needed.
		p.logger.WarnContext(ctx, "MoneyGram transaction on hold",
			"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID,
			"message", tx.Message)
		p.alertOps(ctx, "MoneyGram transaction on hold",
			fmt.Sprintf("Loan %s: MG on_hold for additional checks. Message: %s",
				rec.LoanID, tx.Message))

	case stellaranchor.StatusPendingTrust:
		// User-side trustline missing. In our custodial-wallet model the
		// user never holds USDC directly, so this only arises on the MG
		// side and likely indicates an anchor-config issue worth flagging.
		p.logger.WarnContext(ctx, "MoneyGram pending_trust — anchor missing trustline?",
			"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID,
			"message", tx.Message)
		p.alertOps(ctx, "MoneyGram pending_trust",
			fmt.Sprintf("Loan %s: MG reported pending_trust. Investigate anchor trustline. Message: %s",
				rec.LoanID, tx.Message))

	case stellaranchor.StatusPendingUser:
		// MG is waiting on the user (additional KYC, action at the agent,
		// etc.). Nothing automated to do — log for visibility and let
		// the existing reminder SMS path handle nudges.
		p.logger.InfoContext(ctx, "MoneyGram waiting on user action",
			"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID,
			"message", tx.Message)

	case stellaranchor.StatusIncomplete,
		stellaranchor.StatusPendingAnchor,
		stellaranchor.StatusPendingExternal,
		stellaranchor.StatusPendingStellar:
		// In-flight elsewhere; status is logged unconditionally above.

	default:
		p.logger.WarnContext(ctx, "unexpected MoneyGram status",
			"loan_id", rec.LoanID, "status", tx.Status)
	}
}

func withdrawMemo(tx *stellaranchor.Transaction) offramp.Memo {
	return offramp.Memo{Value: tx.WithdrawMemo, Type: offramp.MemoType(tx.WithdrawMemoType)}
}

// handlePendingUserTransferStart sends treasury USDC to MG's anchor account
// using the memo MG provided. Idempotency is best-effort; see doc.go.
func (p *Poller) handlePendingUserTransferStart(ctx context.Context, rec LoanRecord, tx *stellaranchor.Transaction) {
	if rec.PendingSendHash != "" {
		p.resolvePendingSend(ctx, rec)
		return
	}
	if tx.StellarTransactionID != "" || rec.HasStellarSend {
		// Already observed — wait for MG to advance. Logged because this is
		// otherwise a silent permanent no-op: if MG reports a stellar_transaction_id
		// we never sent, the loan parks here forever with no diagnostic.
		p.logger.InfoContext(ctx, "skipping SendUSDC — payment already observed",
			"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID,
			"mg_stellar_tx_id", tx.StellarTransactionID,
			"has_stellar_send", rec.HasStellarSend,
			"withdraw_anchor_account", tx.WithdrawAnchorAccount)
		return
	}
	if tx.WithdrawAnchorAccount == "" {
		p.logger.ErrorContext(ctx, "pending_user_transfer_start without withdraw_anchor_account",
			"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID)
		p.alertPayoutBlocked(ctx, rec, "MoneyGram returned no withdraw_anchor_account")
		return
	}
	if rec.SendStroops <= 0 {
		p.logger.ErrorContext(ctx, "loan has no amount to send",
			"loan_id", rec.LoanID)
		p.alertPayoutBlocked(ctx, rec, "the loan has no amount to send")
		return
	}
	if expected, ok := utils.ParseDecimalStroops(tx.AmountIn); ok && expected > 0 && expected < rec.SendStroops {
		p.logger.ErrorContext(ctx, "MoneyGram expects less than the loan would send; refusing to send",
			"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID, "amount_in", tx.AmountIn, "send_stroops", rec.SendStroops)
		p.alertPayoutBlocked(ctx, rec, fmt.Sprintf("MoneyGram expects %s USDC but the loan would send %d stroops", tx.AmountIn, rec.SendStroops))
		return
	}
	memo := withdrawMemo(tx)
	if err := memo.Validate(); err != nil {
		p.logger.ErrorContext(ctx, "withdraw memo cannot be sent as its declared type; refusing to send",
			"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID,
			"withdraw_memo", tx.WithdrawMemo, "withdraw_memo_type", tx.WithdrawMemoType,
			"error", err)
		p.alertPayoutBlocked(ctx, rec, fmt.Sprintf("withdraw memo %q cannot be sent as type %q: %v",
			tx.WithdrawMemo, tx.WithdrawMemoType, err))
		return
	}

	// Claim the send before submitting: a durable claim is what stops the next
	// tick paying twice. No claim, no send.
	if err := p.recorder.RecordSendAttempt(ctx, rec.LoanID); err != nil {
		p.logger.ErrorContext(ctx, "could not claim send attempt; refusing to send",
			"loan_id", rec.LoanID, "error", err)
		p.alertPayoutBlocked(ctx, rec, fmt.Sprintf("the send claim could not be written: %v", err))
		return
	}

	p.logger.InfoContext(ctx, "sending USDC to MoneyGram anchor",
		"loan_id", rec.LoanID,
		"destination", tx.WithdrawAnchorAccount,
		"memo", memo.Value,
		"memo_type", memo.Type,
		"amount_stroops", rec.SendStroops,
	)

	var signedHash string
	txHash, err := p.treasury.SendUSDCSigned(ctx, tx.WithdrawAnchorAccount, memo, rec.SendStroops,
		func(ctx context.Context, hash string, validUntil time.Time) error {
			if err := p.recorder.RecordSendSigned(ctx, rec.LoanID, hash, validUntil); err != nil {
				return err
			}
			signedHash = hash
			return nil
		})
	if err != nil {
		p.logger.ErrorContext(ctx, "SendUSDC failed",
			"loan_id", rec.LoanID, "tx_hash", signedHash, "error", err)

		if signedHash == "" || errors.Is(err, types.ErrTransactionFailedOnLedger) {
			// Nothing was submitted, or the transaction was included but its
			// operation failed (e.g. PAYMENT_UNDERFUNDED): no USDC moved, so a
			// later tick may send again.
			if cerr := p.recorder.ClearSendAttempt(ctx, rec.LoanID); cerr != nil {
				p.logger.ErrorContext(ctx, "failed to release send claim after a send that moved nothing; loan will not retry until cleared manually",
					"loan_id", rec.LoanID, "error", cerr)
			}
			if signedHash != "" {
				p.alertOps(ctx, "MoneyGram USDC send failed on ledger",
					fmt.Sprintf("Loan %s: payment to %s failed on ledger (no funds moved), will retry: %v",
						rec.LoanID, tx.WithdrawAnchorAccount, err))
			}
			return
		}

		// Outcome unknown: the signed payment may still land. Its hash is on
		// the loan, so the next tick settles it against the ledger rather
		// than sending again.
		p.logger.WarnContext(ctx, "MoneyGram USDC send outcome unknown; will resolve against the ledger",
			"loan_id", rec.LoanID, "tx_hash", signedHash, "destination", tx.WithdrawAnchorAccount)
		return
	}
	p.logger.InfoContext(ctx, "USDC sent to MoneyGram",
		"loan_id", rec.LoanID, "tx_hash", txHash)
	if err := p.recorder.RecordSendUSDC(ctx, rec.LoanID, txHash); err != nil {
		p.logger.WarnContext(ctx, "failed to record SendUSDC tx hash",
			"loan_id", rec.LoanID, "error", err)
	}
}

// resolvePendingSend settles a signed send whose outcome was not confirmed:
// landed is recorded as sent, failed or expired releases the claim so the next
// tick sends again, and anything else waits.
func (p *Poller) resolvePendingSend(ctx context.Context, rec LoanRecord) {
	if p.verifier == nil {
		p.logger.WarnContext(ctx, "unconfirmed MoneyGram send and no verifier to resolve it",
			"loan_id", rec.LoanID, "tx_hash", rec.PendingSendHash)
		return
	}
	res, err := p.verifier.ResolveSubmitted(ctx, rec.PendingSendHash,
		rec.PendingSendValidUntil.Add(-types.TxValidity), rec.PendingSendValidUntil)
	if err != nil {
		p.logger.WarnContext(ctx, "could not look up the unconfirmed MoneyGram send",
			"loan_id", rec.LoanID, "tx_hash", rec.PendingSendHash, "error", err)
		return
	}
	switch res.Outcome {
	case rpc.TxSucceeded:
		if err := p.recorder.RecordSendUSDC(ctx, rec.LoanID, rec.PendingSendHash); err != nil {
			p.logger.ErrorContext(ctx, "MoneyGram send landed but could not be recorded",
				"loan_id", rec.LoanID, "tx_hash", rec.PendingSendHash, "error", err)
			return
		}
		p.logger.InfoContext(ctx, "unconfirmed MoneyGram send resolved as landed",
			"loan_id", rec.LoanID, "tx_hash", rec.PendingSendHash, "ledger", res.Ledger)
	case rpc.TxFailed, rpc.TxNeverLanded:
		if err := p.recorder.ClearSendAttempt(ctx, rec.LoanID); err != nil {
			p.logger.ErrorContext(ctx, "could not release the claim of a send that never landed",
				"loan_id", rec.LoanID, "tx_hash", rec.PendingSendHash, "error", err)
			return
		}
		p.logger.WarnContext(ctx, "unconfirmed MoneyGram send resolved as not sent; will send again",
			"loan_id", rec.LoanID, "tx_hash", rec.PendingSendHash, "outcome", res.Outcome)
	case rpc.TxOutsideRetention:
		p.alertOps(ctx, subjectSendUnresolvable,
			fmt.Sprintf("Loan %s: USDC send %s is older than the RPC's history. Check it against an archive, "+
				"then record it as the send hash or clear it to allow a re-send.", rec.LoanID, rec.PendingSendHash))
	default:
		p.logger.DebugContext(ctx, "unconfirmed MoneyGram send not yet resolvable",
			"loan_id", rec.LoanID, "tx_hash", rec.PendingSendHash)
	}
}

func (p *Poller) alertPayoutBlocked(ctx context.Context, rec LoanRecord, reason string) {
	p.alertOps(ctx, subjectPayoutBlocked,
		fmt.Sprintf("Loan %s (MG %s): USDC not sent because %s. MoneyGram cancels the payout if the "+
			"USDC does not arrive within %s of pending_user_transfer_start.",
			rec.LoanID, rec.MoneyGramTxID, reason, payoutSendWindow))
}

var payoutDrift, _ = telemetry.Meter().Int64Counter("microvault.moneygram.payout_drift",
	metric.WithUnit("{payout}"),
	metric.WithDescription("MoneyGram payouts whose locked amount_out deviated from the amount quoted at USSD entry beyond the alert threshold, counted once per payout."))

// handlePendingUserTransferComplete is when MG has locked in the payout —
// `amount_out`, `amount_out_asset`, and `external_transaction_id` are
// populated. The recorder already wrote those above; here we just emit a
// drift alert if the locked payout deviates from what the user saw at
// USSD entry.
func (p *Poller) handlePendingUserTransferComplete(ctx context.Context, rec LoanRecord, tx *stellaranchor.Transaction) {
	// Cash is collectable. The status transition is the idempotency guard, so
	// the SMS is not re-sent every tick. Not terminal — polling continues.
	firstSeen := rec.DisbursementStatus != statusProcessing
	if firstSeen {
		if err := p.disbursement.UpdateDisbursementStatus(ctx, rec.SequenceID, statusProcessing); err != nil {
			// Bail before notifying — sending an SMS we failed to record
			// would re-send it every tick.
			p.logger.ErrorContext(ctx, "failed to mark cash ready for pickup",
				"loan_id", rec.LoanID, "sequence_id", rec.SequenceID, "error", err)
			return
		}
		p.logger.InfoContext(ctx, "cash available for pickup",
			"loan_id", rec.LoanID,
			"mg_tx_id", rec.MoneyGramTxID,
			"reference", tx.ExternalTransactionID,
			"amount_out", tx.AmountOut,
		)
		if err := p.disbursement.NotifyCashPickupReady(ctx, rec.SequenceID); err != nil {
			p.logger.WarnContext(ctx, "cash-pickup ready SMS failed",
				"loan_id", rec.LoanID, "error", err)
		}
	}

	if p.cfg.PayoutDriftAlertPct == 0 || rec.RequestedLocalAmount == 0 {
		return
	}
	got, err := parseDecimal(tx.AmountOut)
	if err != nil || got == 0 {
		return
	}
	deviation := (got - rec.RequestedLocalAmount) / rec.RequestedLocalAmount
	if deviation < -p.cfg.PayoutDriftAlertPct || deviation > p.cfg.PayoutDriftAlertPct {
		if firstSeen {
			payoutDrift.Add(ctx, 1)
		}
		p.logger.WarnContext(ctx, "PAYOUT DRIFT: MG amount_out diverges from requested",
			"loan_id", rec.LoanID,
			"requested", rec.RequestedLocalAmount,
			"locked", got,
			"deviation_pct", deviation*100)
	}
}

// handleCompleted: MG confirmed the user picked up the cash.
func (p *Poller) handleCompleted(ctx context.Context, rec LoanRecord, _ *stellaranchor.Transaction) {
	if err := p.disbursement.UpdateDisbursementStatus(ctx, rec.SequenceID, statusCompleted); err != nil {
		p.logger.ErrorContext(ctx, "failed to mark disbursement complete",
			"loan_id", rec.LoanID, "sequence_id", rec.SequenceID, "error", err)
		return
	}
	if err := p.disbursement.NotifyDisbursementComplete(ctx, rec.SequenceID); err != nil {
		p.logger.WarnContext(ctx, "failed to notify disbursement complete",
			"loan_id", rec.LoanID, "error", err)
	}
}

// handleRefunded settles a MoneyGram refund, an expected path rather than a
// failure. Runs in stages across ticks so every step is retried; see doc.go.
func (p *Poller) handleRefunded(ctx context.Context, rec LoanRecord, tx *stellaranchor.Transaction) {
	if rec.DisbursementStatus != statusRefundPending {
		if err := p.disbursement.UpdateDisbursementStatus(ctx, rec.SequenceID, statusRefundPending); err != nil {
			p.logger.ErrorContext(ctx, "failed to mark refund_pending",
				"loan_id", rec.LoanID, "sequence_id", rec.SequenceID, "error", err)
			return
		}
		p.logger.InfoContext(ctx, "MoneyGram refunded — awaiting inbound USDC",
			"loan_id", rec.LoanID, "sequence_id", rec.SequenceID)
	}

	payments := tx.Refunds.StellarPayments()
	if len(payments) == 0 {
		// MoneyGram does not populate the SEP-24 refunds object, but it does
		// move stellar_transaction_id onto the refund once one settles. Read
		// the payment off the ledger rather than trusting the field's meaning.
		if p.settleFromStellarTx(ctx, rec, tx) {
			return
		}
		// MG has declared the refund but published no payments to settle it.
		// Observed on testnet: status "refunded" arrives with no refunds object
		// at all (and the deprecated `refunded` flag set false), so this is not
		// always a transient gap — without a ceiling the loan polls forever and
		// the vault is never repaid.
		p.awaitRefundDetails(ctx, rec, tx)
		return
	}
	p.clearRefundWait(ctx, rec)

	// Trust but verify: MG naming a Stellar hash is not proof the payment
	// landed. Repaying the vault against a refund that never arrived would
	// overdraw the treasury.
	lastHash := payments[len(payments)-1].ID
	if !p.refundLanded(ctx, rec, payments) {
		return
	}

	net, ok := p.ledgerRefundTotal(ctx, rec, tx, payments)
	if !ok {
		return
	}
	if net <= 0 {
		p.logger.ErrorContext(ctx, "refund settled to zero; not repaying vault",
			"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID)
		p.alertOps(ctx, "MoneyGram refund settled to zero",
			fmt.Sprintf("Loan %s: MG reported a refund of 0 after we sent %d stroops. Needs manual review.",
				rec.LoanID, rec.SendStroops))
		return
	}
	p.crossCheckReportedRefund(ctx, rec, tx, net)

	p.settleRefund(ctx, rec, lastHash, net)
}

// ledgerRefundTotal sums the refund payments as they appear on-ledger — the
// only amount safe to repay with. False leaves the loan for the next tick.
func (p *Poller) ledgerRefundTotal(ctx context.Context, rec LoanRecord, tx *stellaranchor.Transaction, payments []stellaranchor.RefundPayment) (int64, bool) {
	dest := p.refundDestination()
	if p.verifier == nil || dest == "" {
		net, err := tx.Refunds.NetRefundedStroops()
		if err != nil {
			p.logger.ErrorContext(ctx, "no ledger verification available and refund amounts are unparseable; not repaying vault",
				"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID, "error", err)
			p.alertOps(ctx, "MoneyGram refund amount unparseable",
				fmt.Sprintf("Loan %s: cannot parse MG refund amounts and cannot read the ledger, "+
					"vault repay withheld: %v", rec.LoanID, err))
			return 0, false
		}
		p.logger.WarnContext(ctx, "settling refund on the anchor's reported amount; ledger unverified",
			"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID, "reported_stroops", net)
		return net, true
	}

	// MG may list the same hash more than once when it splits a refund across
	// payments; PaymentsTo already returns every payment in that transaction,
	// so reading it twice would double the total.
	seen := make(map[string]bool, len(payments))
	var total int64
	for _, pay := range payments {
		if seen[pay.ID] {
			continue
		}
		seen[pay.ID] = true

		received, err := p.verifier.PaymentsTo(ctx, pay.ID, dest, refundAssetCode, p.refundAssetIssuer())
		if err != nil {
			p.logger.WarnContext(ctx, "could not read refund payment from ledger; will retry",
				"loan_id", rec.LoanID, "refund_tx_hash", pay.ID, "error", err)
			return 0, false
		}
		if len(received) == 0 {
			p.logger.WarnContext(ctx, "refund transaction carries no payment to us; will retry",
				"loan_id", rec.LoanID, "refund_tx_hash", pay.ID, "destination", dest)
			return 0, false
		}
		for _, r := range received {
			total += r.AmountStroops
		}
	}
	return total, true
}

// crossCheckReportedRefund alerts when the anchor's stated refund total differs
// from what the ledger shows. Settlement has already used the ledger figure;
// this exists so a systematically wrong anchor payload is visible rather than
// silently tolerated.
func (p *Poller) crossCheckReportedRefund(ctx context.Context, rec LoanRecord, tx *stellaranchor.Transaction, ledger int64) {
	reported, err := tx.Refunds.NetRefundedStroops()
	if err != nil {
		p.logger.WarnContext(ctx, "anchor refund amounts unparseable; settled on the ledger regardless",
			"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID, "error", err)
		return
	}
	if reported == ledger {
		return
	}
	p.logger.WarnContext(ctx, "anchor refund amount disagrees with the ledger",
		"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID,
		"reported_stroops", reported, "ledger_stroops", ledger)
	p.alertOps(ctx, "MoneyGram refund amount mismatch",
		fmt.Sprintf("Loan %s: MG reported %d stroops refunded but the ledger shows %d. "+
			"Settled on the ledger figure.", rec.LoanID, reported, ledger))
}

// settleRefund records the refund, repays the vault with exactly what came
// back, marks the loan terminal and notifies the borrower.
//
// Shared by both settlement routes — the SEP-24 refunds object and
// stellar_transaction_id — so the money-moving sequence and its crash ordering
// exist in one place regardless of how the refund was discovered.
func (p *Poller) settleRefund(ctx context.Context, rec LoanRecord, refundHash string, net int64) {
	// repay is capped at the principal: an anchor that returns more than we
	// sent is not the vault's windfall, and pushing the excess in would credit
	// the loan with money it never lent. The excess stays put for an admin.
	var shortfall, excess int64
	repay := net
	switch {
	case rec.SendStroops > net:
		shortfall = rec.SendStroops - net
	case net > rec.SendStroops:
		excess = net - rec.SendStroops
		repay = rec.SendStroops
	}

	// Persist before repaying: if the repay crashes mid-flight, the row still
	// records what came back and in which transaction.
	if err := p.recorder.RecordRefund(ctx, rec.LoanID, RefundRecord{
		TxHash:           refundHash,
		NetStroops:       net,
		ShortfallStroops: shortfall,
	}); err != nil {
		p.logger.ErrorContext(ctx, "failed to record refund; not repaying vault",
			"loan_id", rec.LoanID, "error", err)
		return
	}

	if shortfall > 0 {
		p.logger.WarnContext(ctx, "REFUND SHORTFALL: MG returned less than we sent",
			"loan_id", rec.LoanID,
			"sent_stroops", rec.SendStroops,
			"returned_stroops", net,
			"shortfall_stroops", shortfall)
		p.alertOps(ctx, "MoneyGram refund shortfall",
			fmt.Sprintf("Loan %s: sent %d stroops, MG returned %d, shortfall %d. "+
				"Vault repaid with what came back; treasury absorbed the difference.",
				rec.LoanID, rec.SendStroops, net, shortfall))
	}

	if excess > 0 {
		p.logger.WarnContext(ctx, "REFUND EXCESS: MG returned more than we sent",
			"loan_id", rec.LoanID,
			"sent_stroops", rec.SendStroops,
			"returned_stroops", net,
			"excess_stroops", excess)
		p.alertOps(ctx, "MoneyGram refund excess",
			fmt.Sprintf("Loan %s: sent %d stroops, MG returned %d, excess %d. "+
				"Vault repaid the principal; the excess is held in the funds wallet "+
				"for an admin to settle.",
				rec.LoanID, rec.SendStroops, net, excess))
	}

	// Repay only what came back. Repaying the full principal would draw the
	// difference from unrelated treasury funds.
	if err := p.disbursement.RepayVaultAmount(ctx, rec.SequenceID, repay); err != nil {
		if errors.Is(err, contracts.ErrVaultRepayDeferred) {
			p.logger.InfoContext(ctx, "vault repay deferred to the reconciler; staying refund_pending",
				"loan_id", rec.LoanID, "sequence_id", rec.SequenceID)
			return
		}
		p.logger.ErrorContext(ctx, "vault repay failed after refund",
			"loan_id", rec.LoanID, "sequence_id", rec.SequenceID,
			"amount_stroops", net, "error", err)
		p.alertOps(ctx, "Vault repay failed after MoneyGram refund",
			fmt.Sprintf("Loan %s: refund of %d stroops landed but vault repay failed: %v",
				rec.LoanID, net, err))
		// Stay in refund_pending so the next tick retries the repay.
		return
	}

	// Terminal only once the money is genuinely back in the vault.
	if err := p.disbursement.UpdateDisbursementStatus(ctx, rec.SequenceID, statusRefundReceived); err != nil {
		p.logger.ErrorContext(ctx, "vault repaid but failed to mark refund_received",
			"loan_id", rec.LoanID, "sequence_id", rec.SequenceID, "error", err)
		return
	}

	p.logger.InfoContext(ctx, "MoneyGram refund settled",
		"loan_id", rec.LoanID,
		"sequence_id", rec.SequenceID,
		"refund_tx_hash", refundHash,
		"net_stroops", net,
		"repaid_stroops", repay,
		"shortfall_stroops", shortfall,
		"excess_stroops", excess)

	if err := p.disbursement.NotifyRefundReceived(ctx, rec.SequenceID); err != nil {
		p.logger.WarnContext(ctx, "refund SMS failed",
			"loan_id", rec.LoanID, "error", err)
	}
}

// settleFromStellarTx settles a refund from tx.stellar_transaction_id. The hash
// alone proves nothing — it names our own outbound payment until a refund lands,
// so a USDC payment into RefundDestination is what is actually required.
func (p *Poller) settleFromStellarTx(ctx context.Context, rec LoanRecord, tx *stellaranchor.Transaction) bool {
	hash := strings.TrimSpace(tx.StellarTransactionID)
	if hash == "" || p.verifier == nil {
		return false
	}

	dest := p.refundDestination()
	if dest == "" {
		p.logger.WarnContext(ctx, "no refund destination configured; cannot settle from stellar_transaction_id",
			"loan_id", rec.LoanID)
		return false
	}

	received, err := p.verifier.PaymentsTo(ctx, hash, dest, refundAssetCode, p.refundAssetIssuer())
	if err != nil {
		p.logger.WarnContext(ctx, "could not read stellar_transaction_id from ledger; will retry",
			"loan_id", rec.LoanID, "tx_hash", hash, "error", err)
		return false
	}
	if len(received) == 0 {
		// Still pointing at our outbound payment: the refund has not landed.
		return false
	}

	var net int64
	for _, pay := range received {
		net += pay.AmountStroops
	}
	p.clearRefundWait(ctx, rec)
	p.settleRefund(ctx, rec, hash, net)
	return true
}

// refundDestination is the wallet MoneyGram returns funds to. The fallback to
// the SEP-10 auth account only holds where both use the same secret.
func (p *Poller) refundDestination() string {
	if p.cfg.RefundDestination != "" {
		return p.cfg.RefundDestination
	}
	return p.client.TreasuryAddress()
}

// refundAssetIssuer is the USDC issuer a refund must arrive from. Empty means
// the issuer is unverified and only the asset code is matched — anyone can
// issue an asset called USDC, so an empty issuer is a weaker check, not a
// neutral one.
func (p *Poller) refundAssetIssuer() string {
	if p.cfg.RefundAssetIssuer != "" {
		return p.cfg.RefundAssetIssuer
	}
	if p.client != nil {
		return p.client.USDCIssuer()
	}
	return ""
}

// awaitRefundDetails counts ticks spent waiting for MoneyGram to publish refund
// payments and escalates once the count reaches the ceiling. The count is
// stored on the loan, so neither a restart nor a change of worker leader
// starts it again; a failed write still counts this tick.
func (p *Poller) awaitRefundDetails(ctx context.Context, rec LoanRecord, tx *stellaranchor.Transaction) {
	attempts := rec.RefundWaitPolls + 1
	if err := p.recorder.RecordRefundWait(ctx, rec.LoanID, attempts); err != nil {
		p.logger.WarnContext(ctx, "could not record the refund wait", "loan_id", rec.LoanID, "error", err)
	}

	max := p.cfg.RefundSettleMaxAttempts
	if max <= 0 || attempts != max {
		if attempts < max {
			p.logger.InfoContext(ctx, "refund declared but no refund payments yet; waiting",
				"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID,
				"attempt", attempts, "max_attempts", max)
		}
		return
	}

	p.logger.ErrorContext(ctx, "MoneyGram declared a refund but never published refund payments",
		"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID,
		"attempts", attempts,
		"mg_stellar_tx_id", tx.StellarTransactionID,
		"amount_in", tx.AmountIn)
	p.alertOps(ctx, "MoneyGram refund has no settlement details",
		fmt.Sprintf("Loan %s (MG tx %s): status=refunded after %d polls but the SEP-24 refunds "+
			"object is absent, so no refund transaction hash is available and the vault has not "+
			"been repaid. We sent %d stroops. Verify on-chain whether the anchor returned funds "+
			"and settle manually.", rec.LoanID, rec.MoneyGramTxID, attempts, rec.SendStroops))
}

// clearRefundWait resets the wait count once MG supplies refund payments, so
// a later refund on the same loan starts from zero.
func (p *Poller) clearRefundWait(ctx context.Context, rec LoanRecord) {
	if rec.RefundWaitPolls == 0 {
		return
	}
	if err := p.recorder.RecordRefundWait(ctx, rec.LoanID, 0); err != nil {
		p.logger.WarnContext(ctx, "could not clear the refund wait", "loan_id", rec.LoanID, "error", err)
	}
}

// refundLanded confirms every refund payment succeeded on-ledger. A nil
// verifier trusts the anchor, which is logged rather than silent.
func (p *Poller) refundLanded(ctx context.Context, rec LoanRecord, payments []stellaranchor.RefundPayment) bool {
	if p.verifier == nil {
		p.logger.WarnContext(ctx, "no payment verifier configured; trusting MoneyGram's refund unverified",
			"loan_id", rec.LoanID, "mg_tx_id", rec.MoneyGramTxID)
		return true
	}

	for _, pay := range payments {
		ok, err := p.verifier.TransactionSucceeded(ctx, pay.ID)
		if err != nil {
			// Unknown, not failed. Retry next tick rather than assuming either
			// way — treating this as landed could overdraw the treasury.
			p.logger.WarnContext(ctx, "could not verify refund payment; will retry",
				"loan_id", rec.LoanID, "refund_tx_hash", pay.ID, "error", err)
			return false
		}
		if !ok {
			p.logger.ErrorContext(ctx, "MoneyGram named a refund transaction that did not succeed on-ledger",
				"loan_id", rec.LoanID, "refund_tx_hash", pay.ID)
			p.alertOps(ctx, "MoneyGram refund not on ledger",
				fmt.Sprintf("Loan %s: MG reported refund tx %s but it did not succeed on-ledger. "+
					"Vault repay withheld.", rec.LoanID, pay.ID))
			return false
		}
	}
	return true
}

// handleTerminalFailure: expired/no_market/too_small/too_large/error.
// Mark failed, notify the user. If we already sent USDC, repay vault.
func (p *Poller) handleTerminalFailure(ctx context.Context, rec LoanRecord, tx *stellaranchor.Transaction) {
	if err := p.disbursement.UpdateDisbursementStatus(ctx, rec.SequenceID, statusFailed); err != nil {
		p.logger.ErrorContext(ctx, "failed to mark failed",
			"loan_id", rec.LoanID, "sequence_id", rec.SequenceID, "error", err)
	}
	if err := p.disbursement.NotifyDisbursementFailed(ctx, rec.SequenceID); err != nil {
		p.logger.WarnContext(ctx, "failed to notify disbursement failed",
			"loan_id", rec.LoanID, "error", err)
	}
	if tx.StellarTransactionID != "" || rec.HasStellarSend {
		// USDC was sent before MG terminated. Repay the vault to keep books
		// straight — actual reconciliation happens via the inbound refund
		// memo handler, but RepayVault flips the loan accounting too.
		if err := p.disbursement.RepayVault(ctx, rec.SequenceID); err != nil {
			p.logger.ErrorContext(ctx, "RepayVault failed after terminal failure",
				"loan_id", rec.LoanID, "sequence_id", rec.SequenceID, "error", err)
		}
	}
	p.alertOps(ctx, "MoneyGram off-ramp terminated",
		fmt.Sprintf("Loan %s ended in MG status %s. Message: %s",
			rec.LoanID, tx.Status, tx.Message))
}

// parseDecimal turns MG's stringly-typed amount fields into a float64.
// Empty input returns (0, nil). Malformed returns an error so the
// caller can decide to skip drift checking rather than alert on garbage.
func parseDecimal(s string) (float64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	var v float64
	_, err := fmt.Sscanf(s, "%f", &v)
	return v, err
}
