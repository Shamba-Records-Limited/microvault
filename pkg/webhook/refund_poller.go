package webhook

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"

	"go.opentelemetry.io/otel/attribute"

	"github.com/Shamba-Records-Limited/microvault/pkg/alerts"
	"github.com/Shamba-Records-Limited/microvault/pkg/logging"
	"github.com/Shamba-Records-Limited/microvault/pkg/telemetry"

	"github.com/Shamba-Records-Limited/microvault/pkg/contracts"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/offramp"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/yellowcard"
)

// RefundPendingFetcher retrieves loans that are awaiting crypto refund from
// YellowCard and moves them onto their fiat retry.
type RefundPendingFetcher interface {
	// GetRefundPendingDisbursements returns (sequenceID, paymentID) pairs for all
	// disbursements in DisbursementRefundPending status.
	GetRefundPendingDisbursements(ctx context.Context) ([]RefundPendingRecord, error)
	// ClaimFiatRetry points the loan at the fiat payout replacing sequenceID
	// and ends its refund wait. It reports false when the loan has moved on.
	ClaimFiatRetry(ctx context.Context, loanID, sequenceID, retrySequenceID string) (bool, error)
	// RecordFiatRetry stores the id of the submitted fiat payment.
	RecordFiatRetry(ctx context.Context, loanID, paymentID string) error
}

// RefundPendingRecord identifies a disbursement awaiting refund,
// including the data needed to attempt a fiat failover.
type RefundPendingRecord struct {
	SequenceID       string  // YC sequenceId / idempotency key
	PaymentID        string  // YC payment ID
	LoanID           string  // Loan ID for tracking
	LoanReference    string  // Human-facing loan reference, for alerts
	UserID           string  // User ID for tracking
	RecipientName    string  // Recipient name for fiat disbursement
	AmountUSD        float64 // Amount in USD
	AmountStroops    int64   // Amount in stroops (USDC * 10^7)
	RampFiatAmount   int64   // Original off-ramp fiat amount in cents (local currency)
	RampFiatCurrency string  // Original off-ramp fiat currency (e.g. "KES")
	DestinationPhone string  // Recipient phone number
	CountryCode      string  // ISO country code
	NetworkCode      string  // MoMo network code
	NetworkName      string  // MoMo network name
}

// RefundPollerConfig configures the refund polling behavior.
type RefundPollerConfig struct {
	PollInterval time.Duration // How often to poll (default: 30s)
}

// DefaultRefundPollerConfig returns sensible defaults.
func DefaultRefundPollerConfig() RefundPollerConfig {
	return RefundPollerConfig{
		PollInterval: 30 * time.Second,
	}
}

// RefundPoller periodically checks YellowCard for refund status on disbursements
// that failed after USDC was sent (direct settlement F3 failover).
type RefundPoller struct {
	payments     PaymentLookup
	offRamp      offramp.Provider
	fetcher      RefundPendingFetcher
	disbursement contracts.DisbursementUpdater
	alerts       AlertService
	transactions TransactionRecorder
	config       RefundPollerConfig
}

// NewRefundPoller creates a new RefundPoller.
func NewRefundPoller(
	payments PaymentLookup,
	offRamp offramp.Provider,
	fetcher RefundPendingFetcher,
	disbursement contracts.DisbursementUpdater,
	alerts AlertService,
	transactions TransactionRecorder,
	config RefundPollerConfig,
) *RefundPoller {
	return &RefundPoller{
		payments:     payments,
		offRamp:      offRamp,
		fetcher:      fetcher,
		disbursement: disbursement,
		alerts:       alerts,
		transactions: transactions,
		config:       config,
	}
}

// Start runs the RefundPoller in a background goroutine. It polls until the
// context is cancelled (graceful shutdown).
func (p *RefundPoller) Start(ctx context.Context) {
	ticker := time.NewTicker(p.config.PollInterval)
	defer ticker.Stop()

	slog.InfoContext(ctx, "refund_poller: started with interval", slog.Duration("poll_interval", p.config.PollInterval))

	for {
		select {
		case <-ctx.Done():
			slog.InfoContext(ctx, "refund_poller: shutting down")
			return
		case <-ticker.C:
			p.poll(ctx)
		}
	}
}

// poll executes a single polling cycle.
func (p *RefundPoller) poll(ctx context.Context) {
	records, err := p.fetcher.GetRefundPendingDisbursements(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "refund_poller: failed to fetch pending refunds", slog.Any("error", err))
		return
	}

	if len(records) == 0 {
		return
	}

	slog.InfoContext(ctx, "refund_poller: checking pending refunds", slog.Int("records", len(records)))

	for _, rec := range records {
		if ctx.Err() != nil {
			return
		}
		p.traceRefund(ctx, rec)
	}
}

func (p *RefundPoller) traceRefund(ctx context.Context, rec RefundPendingRecord) {
	ctx = logging.WithLoan(ctx, rec.LoanID, rec.LoanReference)
	ctx = logging.With(ctx, slog.String(pkgErrors.AttrSequenceID, rec.SequenceID), slog.String("payment_id", rec.PaymentID))
	ctx, span := telemetry.StartRoot(ctx, "yellowcard.refund_check",
		attribute.String(pkgErrors.AttrLoanID, rec.LoanID), attribute.String(pkgErrors.AttrSequenceID, rec.SequenceID), attribute.String("payment_id", rec.PaymentID))
	defer span.End()
	p.checkRefund(ctx, rec)
}

// checkRefund checks the YC API for the current status of a single payment
// and takes appropriate action.
func (p *RefundPoller) checkRefund(ctx context.Context, rec RefundPendingRecord) {
	details, err := p.payments.LookupPayment(ctx, rec.PaymentID)
	if err != nil {
		slog.ErrorContext(ctx, "refund_poller: failed to lookup payment", slog.String("payment_id", rec.PaymentID), slog.Any("error", err))
		return
	}

	switch details.Status {
	case yellowcard.StatusRefunded:
		direct, err := p.disbursement.IsDirectSettlement(ctx, rec.SequenceID)
		if err != nil {
			slog.ErrorContext(ctx, "refund_poller: could not read the settlement method", slog.Any("error", err))
			return
		}
		if !direct {
			p.fail(ctx, rec.SequenceID)
			p.alertOps(ctx, "Fiat Payout Refunded",
				fmt.Sprintf("Fiat payment %s (seq: %s) was refunded, so the borrower was not paid. The disbursement is marked failed.", rec.PaymentID, rec.SequenceID))
			return
		}
		p.attemptFiatFailover(ctx, rec)

	case yellowcard.StatusRefundFailed:
		slog.ErrorContext(ctx, "refund_poller: refund failed for payment", slog.String("payment_id", rec.PaymentID))

		if err := p.disbursement.UpdateDisbursementStatus(ctx, rec.SequenceID, yellowcard.DisbursementFailed); err != nil {
			slog.ErrorContext(ctx, "refund_poller: failed to update status", slog.String("sequence_id", rec.SequenceID), slog.Any("error", err))
		}
		p.alertOps(ctx, "Refund Failed",
			fmt.Sprintf("Refund failed for payment %s (seq: %s). Manual intervention required.", rec.PaymentID, rec.SequenceID))

	case yellowcard.StatusPendingRefund, yellowcard.StatusRefundProcessing:
		// Still in progress — will check again next poll cycle.

	default:
		slog.InfoContext(ctx, "refund_poller: unexpected status", slog.String("status", details.Status), slog.String("payment_id", rec.PaymentID), slog.String("sequence_id", rec.SequenceID))
	}
}

// attemptFiatFailover replaces a refunded direct payout with a fiat one. The
// loan is pointed at the replacement before it is submitted, so it is
// submitted once and later events for the refunded payout are ignored.
func (p *RefundPoller) attemptFiatFailover(ctx context.Context, rec RefundPendingRecord) {
	retrySeq := rec.SequenceID + yellowcard.FiatRetrySuffix
	claimed, err := p.fetcher.ClaimFiatRetry(ctx, rec.LoanID, rec.SequenceID, retrySeq)
	if err != nil {
		slog.ErrorContext(ctx, "refund_poller: could not claim the fiat retry, will retry", slog.Any("error", err))
		return
	}
	if !claimed {
		slog.InfoContext(ctx, "refund_poller: loan moved on, fiat retry skipped")
		return
	}

	fiatResult, err := p.offRamp.Initiate(ctx, offramp.Request{
		LoanID:           rec.LoanID,
		UserID:           rec.UserID,
		RecipientName:    rec.RecipientName,
		AmountUSD:        rec.AmountUSD,
		AmountStroops:    rec.AmountStroops,
		DestinationPhone: rec.DestinationPhone,
		CountryCode:      rec.CountryCode,
		NetworkCode:      rec.NetworkCode,
		NetworkName:      rec.NetworkName,
		IdempotencyKey:   retrySeq,
		Options: yellowcard.Options{
			SettlementMethod: yellowcard.SettlementMethodFiat,
		},
	})
	if err != nil {
		slog.ErrorContext(ctx, "refund_poller: fiat failover failed", slog.Any("error", err))
		p.alertOps(ctx, "Fiat Failover Failed",
			fmt.Sprintf("Payment %s (seq: %s) fiat failover failed: %v", rec.PaymentID, rec.SequenceID, err))
		p.fail(ctx, retrySeq)
		return
	}

	if err := p.fetcher.RecordFiatRetry(ctx, rec.LoanID, fiatResult.RequestID); err != nil {
		slog.ErrorContext(ctx, "refund_poller: could not record the fiat payment id",
			slog.String("request_id", fiatResult.RequestID), slog.Any("error", err))
		p.alertOps(ctx, "Fiat Retry Not Recorded",
			fmt.Sprintf("Fiat payment %s for loan %s was submitted, but its id was not saved. Webhooks for it still settle the loan; if none arrives, look the payment up at YellowCard and settle the loan by hand.", fiatResult.RequestID, rec.LoanID))
	}

	if p.transactions != nil {
		if err := p.transactions.RecordFiatFailover(ctx, rec, fiatResult.RequestID); err != nil {
			slog.ErrorContext(ctx, "refund_poller: failed to record fiat failover transaction", slog.Any("error", err))
		}
	}

	slog.InfoContext(ctx, "refund_poller: fiat failover initiated", slog.String("request_id", fiatResult.RequestID))
}

// fail closes a payout nothing will retry: the USDC is back in the treasury,
// so the vault is repaid and the borrower told.
func (p *RefundPoller) fail(ctx context.Context, sequenceID string) {
	statusErr := p.disbursement.UpdateDisbursementStatus(ctx, sequenceID, yellowcard.DisbursementFailed)
	if statusErr != nil {
		slog.ErrorContext(ctx, "refund_poller: failed to mark the disbursement failed", slog.Any("error", statusErr))
	}
	if err := p.disbursement.RepayVault(ctx, sequenceID); err != nil {
		slog.ErrorContext(ctx, "refund_poller: failed to repay vault", slog.Any("error", err))
	}
	if statusErr != nil {
		return
	}
	if err := p.disbursement.NotifyDisbursementFailed(ctx, sequenceID); err != nil {
		slog.ErrorContext(ctx, "refund_poller: failed to notify the borrower", slog.Any("error", err))
	}
}

// alertOps sends an alert to the operations team.
func (p *RefundPoller) alertOps(ctx context.Context, subject, message string) {
	alerts.Raise(ctx, p.alerts, nil, subject, message)
}
