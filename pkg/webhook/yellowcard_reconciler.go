package webhook

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/Shamba-Records-Limited/microvault/pkg/payment/yellowcard"
)

// YellowCardInFlight is a YellowCard payout with no final outcome yet.
type YellowCardInFlight struct {
	SequenceID string
	LoanID     string
	PaymentID  string
	UpdatedAt  time.Time
}

// PayoutState is where the loan behind a payout stands when an event arrives.
type PayoutState int

const (
	// PayoutOpen awaits an outcome.
	PayoutOpen PayoutState = iota
	// PayoutCreating is still being submitted; no payment is recorded yet.
	PayoutCreating
	// PayoutSuperseded was replaced by a fiat retry.
	PayoutSuperseded
	// PayoutPaid already reached the borrower.
	PayoutPaid
	// PayoutClosed belongs to a loan that failed or was cancelled.
	PayoutClosed
)

// YellowCardStore reads the state of YellowCard payouts.
type YellowCardStore interface {
	// YellowCardPayoutState reports where the payout behind sequenceID stands.
	YellowCardPayoutState(ctx context.Context, sequenceID string) (PayoutState, error)
	// InFlightYellowCardPayouts lists payouts last updated before cutoff that
	// have no final outcome.
	InFlightYellowCardPayouts(ctx context.Context, cutoff time.Time, limit int) ([]YellowCardInFlight, error)
}

// WithYellowCardStore enables the YellowCard reconciler and keeps events for
// replaced or finished payouts from changing the loan.
func (s *Service) WithYellowCardStore(store YellowCardStore) *Service {
	s.yellowCardStore = store
	return s
}

// YellowCardReconcilerConfig configures the YellowCard backstop.
type YellowCardReconcilerConfig struct {
	Interval    time.Duration
	InFlightAge time.Duration
	StuckAfter  time.Duration
	BatchSize   int
}

// DefaultYellowCardReconcilerConfig polls every minute, re-reads payouts with
// no outcome after 15 min and alerts on those still unfinished after an hour.
func DefaultYellowCardReconcilerConfig() YellowCardReconcilerConfig {
	return YellowCardReconcilerConfig{Interval: time.Minute, InFlightAge: 15 * time.Minute, StuckAfter: time.Hour, BatchSize: 50}
}

// YellowCardReconciler applies the outcome of YellowCard payouts whose
// webhook never arrived. It reads each payout back and applies only final
// outcomes, through the same path as the webhook; payouts still in progress
// are left for the webhook or the next pass, and refunds stay with the
// RefundPoller. A payout unfinished past StuckAfter raises one ops alert per
// status it is stuck in.
type YellowCardReconciler struct {
	svc     *Service
	cfg     YellowCardReconcilerConfig
	now     func() time.Time
	alerted map[string]string
}

// NewYellowCardReconciler builds a reconciler over a Service configured with
// a payment lookup, WithYellowCardStore and WithSettlement.
func NewYellowCardReconciler(svc *Service, cfg YellowCardReconcilerConfig) *YellowCardReconciler {
	def := DefaultYellowCardReconcilerConfig()
	if cfg.Interval <= 0 {
		cfg.Interval = def.Interval
	}
	if cfg.InFlightAge <= 0 {
		cfg.InFlightAge = def.InFlightAge
	}
	if cfg.StuckAfter <= 0 {
		cfg.StuckAfter = def.StuckAfter
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = def.BatchSize
	}
	return &YellowCardReconciler{svc: svc, cfg: cfg, now: time.Now, alerted: map[string]string{}}
}

// Run reconciles until ctx is cancelled.
func (r *YellowCardReconciler) Run(ctx context.Context) {
	ticker := time.NewTicker(r.cfg.Interval)
	defer ticker.Stop()
	for {
		r.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick runs one reconciliation pass.
func (r *YellowCardReconciler) Tick(ctx context.Context) {
	if r.svc.payments == nil || r.svc.yellowCardStore == nil {
		return
	}
	inFlight, err := r.svc.yellowCardStore.InFlightYellowCardPayouts(ctx, r.now().Add(-r.cfg.InFlightAge), r.cfg.BatchSize)
	if err != nil {
		slog.ErrorContext(ctx, "yellowcard reconciler: could not list in-flight payouts", slog.Any("error", err))
		return
	}
	seen := make(map[string]bool, len(inFlight))
	for _, f := range inFlight {
		if ctx.Err() != nil {
			return
		}
		seen[f.PaymentID] = true
		r.reconcile(ctx, f)
	}
	if len(inFlight) < r.cfg.BatchSize {
		for id := range r.alerted {
			if !seen[id] {
				delete(r.alerted, id)
			}
		}
	}
}

func (r *YellowCardReconciler) reconcile(ctx context.Context, f YellowCardInFlight) {
	details, err := r.svc.payments.LookupPayment(ctx, f.PaymentID)
	if err != nil {
		slog.WarnContext(ctx, "yellowcard reconciler: could not read payout",
			slog.String("loan_id", f.LoanID), slog.String("payment_id", f.PaymentID), slog.Any("error", err))
		return
	}
	if !finalPayoutStatus(details.Status) {
		r.alertIfStuck(ctx, f, details.Status)
		return
	}
	delete(r.alerted, f.PaymentID)
	seqID := f.SequenceID
	if seqID == "" {
		seqID = details.SequenceID
	}
	slog.InfoContext(ctx, "yellowcard reconciler: applying an outcome the webhook did not deliver",
		slog.String("loan_id", f.LoanID), slog.String("payment_id", f.PaymentID), slog.String("status", details.Status))
	event := yellowcard.WebhookEvent{PaymentID: f.PaymentID, SequenceID: seqID, Status: details.Status}
	if err := r.svc.ProcessYellowCardEvent(ctx, event); err != nil {
		slog.ErrorContext(ctx, "yellowcard reconciler: could not apply payout outcome",
			slog.String("loan_id", f.LoanID), slog.String("payment_id", f.PaymentID), slog.Any("error", err))
	}
}

func (r *YellowCardReconciler) alertIfStuck(ctx context.Context, f YellowCardInFlight, status string) {
	if f.UpdatedAt.IsZero() || r.now().Sub(f.UpdatedAt) < r.cfg.StuckAfter || r.alerted[f.PaymentID] == status {
		return
	}
	r.alerted[f.PaymentID] = status
	r.svc.alertOps(ctx, f.SequenceID, "YellowCard Payout Stuck",
		fmt.Sprintf("Payment %s (loan %s) has been %s at YellowCard for over %s. Check it with YellowCard support.",
			f.PaymentID, f.LoanID, status, r.cfg.StuckAfter))
}

// finalPayoutStatus reports a send status the reconciler may apply.
func finalPayoutStatus(status string) bool {
	switch status {
	case yellowcard.StatusComplete, yellowcard.StatusFailed, yellowcard.StatusExpired, yellowcard.StatusCancelled:
		return true
	}
	return false
}
