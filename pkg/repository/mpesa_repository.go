package repository

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
	"github.com/Shamba-Records-Limited/microvault/pkg/models"
)

// Errors for MpesaTransactionRepository.
var (
	ErrMpesaConflict  = errors.New("mpesa transaction already recorded")
	ErrFailedToRecord = errors.New("failed to record mpesa observation")
	ErrMpesaNotFound  = errors.New("mpesa transaction not found")
	ErrFailedToPoll   = errors.New("failed to fetch due mpesa observations")
)

// MpesaTransactionRepository persists inbound M-Pesa observations.
//
// It exists to make confirm-before-credit enforceable, so Create is careful to
// give only the "recorded" state and Confirm marks the verified one.
type MpesaTransactionRepository interface {
	// Record inserts a new observation. A duplicate TransID returns
	// ErrMpesaConflict, which is the idempotency check the controller relies
	// on.
	Record(ctx context.Context, tx *models.MpesaTransaction) error

	// GetByTransID fetches one observation by receipt, e.g. to confirm a
	// callback against.
	GetByTransID(ctx context.Context, transID string) (*models.MpesaTransaction, error)

	// GetByCheckoutID fetches one observation by its STK checkout request ID,
	// e.g. to tie a query-confirmed payment back to its callback row.
	GetByCheckoutID(ctx context.Context, checkoutID string) (*models.MpesaTransaction, error)

	// DuePoll returns unconfirmed observations whose NextPollAt has come due,
	// newest last so a stuck poll does not starve newer ones.
	DuePoll(ctx context.Context, limit int) ([]*models.MpesaTransaction, error)

	// Confirm marks an observation verified and stamps how, which is what
	// moves it out of the poller's due set.
	Confirm(ctx context.Context, transID string, via models.MpesaTransactionConfirmVia, loanID string) error

	// UpdatePoll writes the next poll moment — the cadence lives in a column,
	// not in in-memory timers, per the mgpoller reasoning.
	UpdatePoll(ctx context.Context, transID string, at time.Time) error

	// StopPoll clears the poll moment, taking the observation out of the due
	// set for good: the terminal-failure path, where re-asking Daraja can never
	// change the answer.
	StopPoll(ctx context.Context, transID string) error

	// GetLoanIDByReference resolves a loan reference to a loan ID on the shared
	// platform DB. Raw SQL rather than the credit module's repository because
	// importing the lending module would invert the layering — the same
	// reasoning mgpoller documents for its loan status constants. Returns ""
	// when the reference resolves to nothing.
	GetLoanIDByReference(ctx context.Context, reference string) (string, error)

	// SetReversalState writes the reversal lifecycle state.
	SetReversalState(ctx context.Context, transID string, state models.MpesaTransactionReversal) error

	// UpsertFromPull records tx if Pull is the first thing to see it — the
	// callback was lost — or confirms the row a callback recorded, taking
	// the amount, reference and loan from Pull. A row already credited is
	// left as it is.
	UpsertFromPull(ctx context.Context, tx *models.MpesaTransaction) error

	// ListUnappliedConfirmed returns confirmed, loan-attributed observations
	// not yet converted toward a loan's repayment progress — the paybill
	// sweep's queue. Order is oldest first so a backlog drains in payment
	// order rather than newest-first. after, when set, resumes past that row
	// so rows the caller cannot apply yet do not hide the ones behind them.
	ListUnappliedConfirmed(ctx context.Context, after *models.MpesaTransaction, limit int) ([]*models.MpesaTransaction, error)

	// SetAppliedStroops records the converted figure for one observation.
	// Idempotent to call twice with the same value; the sweep never calls it
	// a second time for a row that already has one, since ListUnappliedConfirmed
	// would no longer return it.
	SetAppliedStroops(ctx context.Context, id string, stroops int64) error

	// SumAppliedStroopsByLoan totals every observation already converted for
	// a loan — the authoritative "how much has this loan received toward its
	// payoff so far" figure. Safe to call repeatedly; it is a pure aggregate,
	// never a running total that could drift from the rows it is summing.
	SumAppliedStroopsByLoan(ctx context.Context, loanID string) (int64, error)
}

type mpesaTransactionRepository struct {
	db *gorm.DB
}

// NewMpesaTransactionRepository creates a new MpesaTransactionRepository.
func NewMpesaTransactionRepository(db *gorm.DB) (MpesaTransactionRepository, error) {
	if db == nil {
		return nil, pkgErrors.ErrNilDB
	}
	return &mpesaTransactionRepository{db: db}, nil
}

// Record inserts an observation, converting a unique violation on trans_id
// into the idempotency sentinel.
func (r *mpesaTransactionRepository) Record(ctx context.Context, tx *models.MpesaTransaction) error {
	var pgErr *pgconn.PgError
	result := r.db.WithContext(ctx).Create(tx)
	if result.Error != nil {
		if errors.As(result.Error, &pgErr) && pgErr.Code == "23505" {
			return ErrMpesaConflict
		}
		slog.ErrorContext(ctx, "MpesaTransactionRepository.Record: database error", slog.Any("error", result.Error))
		return ErrFailedToRecord
	}
	return nil
}

// GetByTransID fetches one observation by receipt.
func (r *mpesaTransactionRepository) GetByTransID(ctx context.Context, transID string) (*models.MpesaTransaction, error) {
	var tx models.MpesaTransaction
	result := r.db.WithContext(ctx).Where("trans_id = ?", transID).First(&tx)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil, ErrMpesaNotFound
	}
	if result.Error != nil {
		slog.ErrorContext(ctx, "MpesaTransactionRepository.GetByTransID: database error", slog.Any("error", result.Error))
		return nil, ErrMpesaNotFound
	}
	return &tx, nil
}

// GetByCheckoutID fetches one observation by its STK checkout request ID.
func (r *mpesaTransactionRepository) GetByCheckoutID(ctx context.Context, checkoutID string) (*models.MpesaTransaction, error) {
	var tx models.MpesaTransaction
	result := r.db.WithContext(ctx).Where("checkout_request_id = ?", checkoutID).First(&tx)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil, ErrMpesaNotFound
	}
	if result.Error != nil {
		slog.ErrorContext(ctx, "MpesaTransactionRepository.GetByCheckoutID: database error", slog.Any("error", result.Error))
		return nil, ErrMpesaNotFound
	}
	return &tx, nil
}

// DuePoll returns unconfirmed observations whose NextPollAt has come due.
func (r *mpesaTransactionRepository) DuePoll(ctx context.Context, limit int) ([]*models.MpesaTransaction, error) {
	var txs []*models.MpesaTransaction
	result := r.db.WithContext(ctx).
		Where("confirmed = false AND next_poll_at IS NOT NULL AND next_poll_at <= ?", time.Now()).
		Order("next_poll_at").
		Limit(limit).
		Find(&txs)
	if result.Error != nil {
		return nil, ErrFailedToPoll
	}
	return txs, nil
}

// Confirm marks an observation verified and stamps how.
func (r *mpesaTransactionRepository) Confirm(ctx context.Context, transID string, via models.MpesaTransactionConfirmVia, loanID string) error {
	result := r.db.WithContext(ctx).
		Model(&models.MpesaTransaction{}).
		Where("trans_id = ?", transID).
		Updates(map[string]any{"confirmed": true, "confirmed_via": string(via), "loan_id": loanID, "next_poll_at": nil})
	if result.Error != nil {
		slog.ErrorContext(ctx, "MpesaTransactionRepository.Confirm: database error", slog.Any("error", result.Error))
		return ErrFailedToRecord
	}
	if result.RowsAffected == 0 {
		return ErrMpesaNotFound
	}
	return nil
}

// UpdatePoll writes the next poll moment.
func (r *mpesaTransactionRepository) UpdatePoll(ctx context.Context, transID string, at time.Time) error {
	result := r.db.WithContext(ctx).
		Model(&models.MpesaTransaction{}).
		Where("trans_id = ?", transID).
		Update("next_poll_at", at)
	if result.Error != nil {
		return ErrFailedToPoll
	}
	return nil
}

// SetReversalState writes the reversal lifecycle state.
// GetLoanIDByReference resolves a loan reference against the loans table,
// trying the current format first, then the legacy column.
func (r *mpesaTransactionRepository) GetLoanIDByReference(ctx context.Context, reference string) (string, error) {
	var loanID string
	result := r.db.WithContext(ctx).
		Raw(`SELECT id FROM loans
		     WHERE deleted_at IS NULL
		       AND (loan_reference = ? OR legacy_loan_reference = ?)
		     LIMIT 1`, reference, reference).
		Scan(&loanID)
	if result.Error != nil {
		slog.ErrorContext(ctx, "MpesaTransactionRepository.GetLoanIDByReference: database error", slog.Any("error", result.Error))
		return "", ErrFailedToRecord
	}
	return loanID, nil
}

// StopPoll clears the poll moment, taking the observation out of the due set.
func (r *mpesaTransactionRepository) StopPoll(ctx context.Context, transID string) error {
	result := r.db.WithContext(ctx).
		Model(&models.MpesaTransaction{}).
		Where("trans_id = ?", transID).
		Update("next_poll_at", nil)
	if result.Error != nil {
		return ErrFailedToPoll
	}
	return nil
}

func (r *mpesaTransactionRepository) SetReversalState(ctx context.Context, transID string, state models.MpesaTransactionReversal) error {
	result := r.db.WithContext(ctx).
		Model(&models.MpesaTransaction{}).
		Where("trans_id = ?", transID).
		Update("reversal_state", string(state))
	if result.Error != nil {
		return ErrFailedToRecord
	}
	return nil
}

// UpsertFromPull records tx as new, falling back to confirmFromPull when
// Record reports a conflict. This is what makes Pull catch payments whose
// confirmation callback was lost: those have no existing row, so Record
// succeeds.
func (r *mpesaTransactionRepository) UpsertFromPull(ctx context.Context, tx *models.MpesaTransaction) error {
	err := r.Record(ctx, tx)
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrMpesaConflict) {
		return err
	}
	return r.confirmFromPull(ctx, tx)
}

// confirmFromPull confirms a row a callback recorded, replacing what the
// callback claimed with what Pull reports. A row already confirmed another
// way keeps that and its loan; a row already credited is left as it is.
func (r *mpesaTransactionRepository) confirmFromPull(ctx context.Context, tx *models.MpesaTransaction) error {
	err := r.db.WithContext(ctx).Transaction(func(db *gorm.DB) error {
		var have models.MpesaTransaction
		if err := db.Clauses(clause.Locking{Strength: "UPDATE"}).Where("trans_id = ?", tx.TransID).Take(&have).Error; err != nil {
			return err
		}
		if have.AmountKes != tx.AmountKes || (have.BillRefNumber != "" && have.BillRefNumber != tx.BillRefNumber) {
			slog.ErrorContext(ctx, "mpesa callback disagrees with pull",
				slog.String("trans_id", tx.TransID), slog.Bool("already_credited", have.AppliedStroops != nil),
				slog.Int64("callback_amount_minor", have.AmountKes), slog.Int64("pull_amount_minor", tx.AmountKes))
		}
		if have.AppliedStroops != nil {
			return nil
		}
		fields := map[string]any{"msisdn_full": tx.MsidnFull, "amount_kes": tx.AmountKes}
		if tx.LoanID != nil || !have.Confirmed {
			fields["loan_id"] = tx.LoanID
		}
		if !have.Confirmed {
			fields["bill_ref_number"] = tx.BillRefNumber
			fields["trans_time"] = tx.TransTime
			fields["confirmed"] = tx.Confirmed
			fields["confirmed_via"] = tx.ConfirmedVia
		}
		return db.Model(&models.MpesaTransaction{}).Where("trans_id = ?", tx.TransID).Updates(fields).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrMpesaNotFound
	}
	if err != nil {
		slog.ErrorContext(ctx, "MpesaTransactionRepository.confirmFromPull: database error", slog.Any("error", err))
		return ErrFailedToRecord
	}
	return nil
}

// ListUnappliedConfirmed returns the paybill sweep's queue.
func (r *mpesaTransactionRepository) ListUnappliedConfirmed(ctx context.Context, after *models.MpesaTransaction, limit int) ([]*models.MpesaTransaction, error) {
	var txs []*models.MpesaTransaction
	q := r.db.WithContext(ctx).
		Where("confirmed = true AND loan_id IS NOT NULL AND applied_stroops IS NULL AND source IN (?, ?)",
			string(models.MpesaSourceC2BConfirmation), string(models.MpesaSourcePull))
	if after != nil {
		q = q.Where("(trans_time, id) > (?, ?)", after.TransTime, after.ID)
	}
	result := q.Order("trans_time ASC, id ASC").
		Limit(limit).
		Find(&txs)
	if result.Error != nil {
		slog.ErrorContext(ctx, "MpesaTransactionRepository.ListUnappliedConfirmed: database error", slog.Any("error", result.Error))
		return nil, ErrFailedToRecord
	}
	return txs, nil
}

// SetAppliedStroops records the converted figure for one observation.
func (r *mpesaTransactionRepository) SetAppliedStroops(ctx context.Context, id string, stroops int64) error {
	result := r.db.WithContext(ctx).
		Model(&models.MpesaTransaction{}).
		Where("id = ?", id).
		Update("applied_stroops", stroops)
	if result.Error != nil {
		return ErrFailedToRecord
	}
	if result.RowsAffected == 0 {
		return ErrMpesaNotFound
	}
	return nil
}

// SumAppliedStroopsByLoan totals every observation already converted for a
// loan. COALESCE guards the zero-rows case, where SUM would otherwise
// scan as NULL and Go's zero-valued int64 would read as "loan has an
// aggregate of zero" — which happens to be correct here, but only because
// of the COALESCE, not by accident.
func (r *mpesaTransactionRepository) SumAppliedStroopsByLoan(ctx context.Context, loanID string) (int64, error) {
	var total int64
	result := r.db.WithContext(ctx).
		Model(&models.MpesaTransaction{}).
		Where("loan_id = ? AND applied_stroops IS NOT NULL", loanID).
		Select("COALESCE(SUM(applied_stroops), 0)").
		Scan(&total)
	if result.Error != nil {
		slog.ErrorContext(ctx, "MpesaTransactionRepository.SumAppliedStroopsByLoan: database error", slog.Any("error", result.Error))
		return 0, ErrFailedToRecord
	}
	return total, nil
}
