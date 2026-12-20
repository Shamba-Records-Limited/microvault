package repository

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
	"github.com/Shamba-Records-Limited/microvault/pkg/models"
)

// Common errors for AccountRepository
var (
	ErrAccountNotFound           = errors.New("account not found")
	ErrFailedToCreateAccount     = errors.New("failed to create account")
	ErrFailedToGetAccount        = errors.New("failed to get account")
	ErrFailedToGetAccountsByUser = errors.New("failed to get accounts by user")
	ErrFailedToGetNextIndex      = errors.New("failed to get next account index")
	ErrFailedToUpdateAccount     = errors.New("failed to update account")
	ErrAccountChainConflict      = errors.New("account chain status is conflict")
	ErrAccountNotConflict        = errors.New("account chain status is not conflict")
	ErrAccountOnChain            = errors.New("account is confirmed on-chain")
	ErrFailedToDeleteAccount     = errors.New("failed to delete account")
	ErrFailedToRestoreAccount    = errors.New("failed to restore account")
)

// AccountRepository defines the interface for account data access
type AccountRepository interface {
	// Create operations
	Create(ctx context.Context, account *models.Account) error
	CreateWithTx(ctx context.Context, tx *gorm.DB, account *models.Account) error

	// Read operations
	GetByID(ctx context.Context, id string) (*models.Account, error)
	GetByUserID(ctx context.Context, userID string) (*models.Account, error)
	GetByPublicKey(ctx context.Context, publicKey string) (*models.Account, error)
	GetNextAccountIndex(ctx context.Context, userID string) (int, error)
	GetNextAccountIndexWithTx(ctx context.Context, tx *gorm.DB) (int, error)
	// EnsureAccountIndexFloor advances account_index_seq so the next handed-out
	// index is >= floor. No-op when the sequence is already at or past floor.
	EnsureAccountIndexFloor(ctx context.Context, floor int64) error
	// MaxAccountIndex is the highest derivation index ever recorded, counting
	// soft-deleted rows. Returns -1 when the table holds none.
	MaxAccountIndex(ctx context.Context) (int64, error)
	// GetDueChainHeals returns accounts the chain reconciler should heal,
	// least recently checked first. See ChainHealDue.
	GetDueChainHeals(ctx context.Context, due ChainHealDue, limit int) ([]*models.Account, error)
	// EnsureAccountIndexIntegrity floors the sequence above both the recorded
	// high-water mark and the operator-supplied base, returning the index the
	// next allocation will hand out.
	EnsureAccountIndexIntegrity(ctx context.Context, base int64) (int64, error)

	// Update operations
	Update(ctx context.Context, account *models.Account) error
	UpdateChainStatus(ctx context.Context, id string, chainStatus string) error
	// RecordChainCheck stores the reconciler's attempt count and check time.
	RecordChainCheck(ctx context.Context, id string, attempts int, checkedAt time.Time) error
	// ReissueConflict moves a conflict account to a fresh index from
	// account_index_seq and the address derive returns for it, resetting the
	// row to pending with no attempts. Only a conflict row is moved; anything
	// else returns ErrAccountNotConflict. The old index stays spent.
	ReissueConflict(ctx context.Context, id string, derive func(index int) (string, error)) (*models.Account, error)
	// ReplaceUncreatedAddress moves the account at oldAddress to newAddress
	// and marks it pending, keeping its index. Refused with ErrAccountOnChain
	// for a confirmed row and ErrAccountChainConflict for a conflict row.
	ReplaceUncreatedAddress(ctx context.Context, oldAddress, newAddress string) error
	Restore(ctx context.Context, id string) error

	// Delete operations
	Delete(ctx context.Context, id string) error
}

// accountRepository is a repository for managing accounts
type accountRepository struct {
	db *gorm.DB
}

// NewAccountRepository creates a new AccountRepository
func NewAccountRepository(db *gorm.DB) (AccountRepository, error) {
	if db == nil {
		return nil, pkgErrors.ErrNilDB
	}
	return &accountRepository{db: db}, nil
}

// --- Create Operations ---

// Create creates a new stellar account
func (r *accountRepository) Create(ctx context.Context, account *models.Account) error {
	result := r.db.WithContext(ctx).Create(account)
	if result.Error != nil {
		slog.ErrorContext(ctx, "Create: database error", slog.Any("error", result.Error))
		return ErrFailedToCreateAccount
	}
	return nil
}

// CreateWithTx creates a new stellar account with a transaction
func (r *accountRepository) CreateWithTx(ctx context.Context, tx *gorm.DB, account *models.Account) error {
	result := tx.Create(account)
	if result.Error != nil {
		slog.ErrorContext(ctx, "CreateWithTx: database error", slog.Any("error", result.Error))
		return ErrFailedToCreateAccount
	}
	return nil
}

// --- Read Operations ---

// GetByID retrieves an account by its ID
func (r *accountRepository) GetByID(ctx context.Context, id string) (*models.Account, error) {
	var account models.Account
	result := r.db.WithContext(ctx).
		Where("id = ? AND deleted_at IS NULL", id).
		First(&account)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil, ErrAccountNotFound
	}
	if result.Error != nil {
		slog.ErrorContext(ctx, "GetByID: database error", slog.Any("error", result.Error))
		return nil, ErrFailedToGetAccount
	}
	return &account, nil
}

// GetByUserID retrieves account for a user
func (r *accountRepository) GetByUserID(ctx context.Context, userID string) (*models.Account, error) {
	var account models.Account
	result := r.db.WithContext(ctx).
		Where("user_id = ? AND deleted_at IS NULL", userID).
		First(&account)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil, ErrAccountNotFound
	}
	if result.Error != nil {
		slog.ErrorContext(ctx, "GetByUserID: database error", slog.Any("error", result.Error))
		return nil, ErrFailedToGetAccount
	}
	return &account, nil
}

// GetByPublicKey retrieves an account by its public key
func (r *accountRepository) GetByPublicKey(ctx context.Context, publicKey string) (*models.Account, error) {
	var account models.Account
	result := r.db.WithContext(ctx).
		Where("public_key = ? AND deleted_at IS NULL", publicKey).
		First(&account)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil, ErrAccountNotFound
	}
	if result.Error != nil {
		slog.ErrorContext(ctx, "GetByPublicKey: database error", slog.Any("error", result.Error))
		return nil, ErrFailedToGetAccount
	}
	return &account, nil
}

// GetByStatus retrieves accounts by status
func (r *accountRepository) GetByStatus(ctx context.Context, status string) (*models.Account, error) {
	var account models.Account
	result := r.db.WithContext(ctx).
		Where("status = ? AND deleted_at IS NULL", status).
		First(&account)
	if result.Error != nil {
		slog.ErrorContext(ctx, "GetByStatus: database error", slog.Any("error", result.Error))
		return nil, ErrFailedToGetAccount
	}
	return &account, nil
}

// GetNextAccountIndex allocates the next BIP44 derivation index from
// account_index_seq. The sequence is monotonic and never rewinds on row
// deletion or transaction rollback, so an index whose Stellar account may
// already exist on-chain is never reused. Index 0 is reserved for the
// admin/master account at m/44'/148'/0'.
func (r *accountRepository) GetNextAccountIndex(ctx context.Context, userID string) (int, error) {
	var idx int64
	if err := r.db.WithContext(ctx).Raw("SELECT nextval('account_index_seq')").Scan(&idx).Error; err != nil {
		slog.ErrorContext(ctx, "GetNextAccountIndex: database error", slog.Any("error", err))
		return 0, ErrFailedToGetNextIndex
	}
	return int(idx), nil
}

// GetNextAccountIndexWithTx is [GetNextAccountIndex] scoped to tx. nextval is
// not rolled back with the surrounding transaction, which is intended: a
// failed registration burns its index rather than handing it to the next user.
func (r *accountRepository) GetNextAccountIndexWithTx(ctx context.Context, tx *gorm.DB) (int, error) {
	var idx int64
	if err := tx.WithContext(ctx).Raw("SELECT nextval('account_index_seq')").Scan(&idx).Error; err != nil {
		slog.ErrorContext(ctx, "GetNextAccountIndexWithTx: database error", slog.Any("error", err))
		return 0, ErrFailedToGetNextIndex
	}
	return int(idx), nil
}

// EnsureAccountIndexFloor implements the interface — see its contract.
//
// The next handed-out index must be >= floor regardless of whether the
// sequence has ever been called. We compute the value to setval such that the
// following nextval returns floor, taking the current position into account so
// the call is a no-op (never rewinds) when the sequence is already ahead.
//
//	never called (is_called=false): next nextval returns last_value; set
//		last_value=floor, is_called=false so next returns floor.
//	already called: set last_value=GREATEST(last_value, floor-1),
//		is_called=true so next returns at least floor.
func (r *accountRepository) EnsureAccountIndexFloor(ctx context.Context, floor int64) error {
	if floor <= 0 {
		return nil
	}
	sql := `SELECT CASE
		WHEN NOT (SELECT is_called FROM account_index_seq)
			THEN setval('account_index_seq', GREATEST((SELECT last_value FROM account_index_seq), ?), false)
		ELSE setval('account_index_seq', GREATEST((SELECT last_value FROM account_index_seq), ? - 1), true)
	END`
	if err := r.db.WithContext(ctx).Exec(sql, floor, floor).Error; err != nil {
		slog.ErrorContext(ctx, "EnsureAccountIndexFloor: database error", slog.Any("error", err))
		return ErrFailedToGetNextIndex
	}
	return nil
}

// MaxAccountIndex implements the interface — see its contract.
//
// Unscoped is deliberate: deleting the row does not delete the Stellar account
// the index derives, so a soft-deleted index is still spent forever.
func (r *accountRepository) MaxAccountIndex(ctx context.Context) (int64, error) {
	var highest *int64
	if err := r.db.WithContext(ctx).
		Unscoped().
		Model(&models.Account{}).
		Select("MAX(account_index)").
		Scan(&highest).Error; err != nil {
		slog.ErrorContext(ctx, "MaxAccountIndex: database error", slog.Any("error", err))
		return 0, ErrFailedToGetNextIndex
	}
	if highest == nil {
		return -1, nil
	}
	return *highest, nil
}

// EnsureAccountIndexIntegrity implements the interface — see its contract.
//
// A sequence sitting below an index the table has already issued means it was
// rewound out from under us — a restored dump, a recreated database, a manual
// setval. Handing that index out again derives a keypair whose Stellar account
// already exists and is no longer self-signable, so the floor is re-armed from
// whichever evidence is higher: the rows we can still see, or the base the
// operator supplies for the rows we cannot.
func (r *accountRepository) EnsureAccountIndexIntegrity(ctx context.Context, base int64) (int64, error) {
	highWater, err := r.MaxAccountIndex(ctx)
	if err != nil {
		return 0, err
	}

	if floor := max(base, highWater+1); floor > 0 {
		if err := r.EnsureAccountIndexFloor(ctx, floor); err != nil {
			return 0, err
		}
	}

	// Report what the sequence will actually hand out, not the floor we asked
	// for: when it was already ahead the two differ, and the boot log that
	// reads this is the only place the real position is ever printed.
	return r.peekAccountIndex(ctx)
}

// peekAccountIndex is the index the next nextval would return, without
// consuming one. An untouched sequence returns last_value itself; a used one
// has already handed that out.
func (r *accountRepository) peekAccountIndex(ctx context.Context) (int64, error) {
	var next int64
	sql := `SELECT CASE WHEN is_called THEN last_value + 1 ELSE last_value END
		FROM account_index_seq`
	if err := r.db.WithContext(ctx).Raw(sql).Scan(&next).Error; err != nil {
		slog.ErrorContext(ctx, "peekAccountIndex: database error", slog.Any("error", err))
		return 0, ErrFailedToGetNextIndex
	}
	return next, nil
}

// --- Update Operations ---

// Update updates an existing account
func (r *accountRepository) Update(ctx context.Context, account *models.Account) error {
	result := r.db.WithContext(ctx).
		Model(account).
		Where("id = ? AND deleted_at IS NULL", account.ID).
		Updates(map[string]interface{}{
			"status":     account.Status,
			"updated_at": time.Now(),
		})
	if result.RowsAffected == 0 {
		return ErrAccountNotFound
	}
	if result.Error != nil {
		slog.ErrorContext(ctx, "Update: database error", slog.Any("error", result.Error))
		return ErrFailedToUpdateAccount
	}
	return nil
}

// ChainHealDue selects the chain reconciler's work. failed and unknown rows
// are due once RetryAfter has passed since their last check, or RetryBackoff
// once they have reached MaxAttempts. A pending row is only considered once
// it is PendingAfter old, so the registration goroutine is not raced.
// conflict and confirmed rows are never due.
type ChainHealDue struct {
	Now          time.Time
	RetryAfter   time.Duration
	RetryBackoff time.Duration
	PendingAfter time.Duration
	MaxAttempts  int
}

// GetDueChainHeals implements AccountRepository.
func (r *accountRepository) GetDueChainHeals(ctx context.Context, due ChainHealDue, limit int) ([]*models.Account, error) {
	if limit <= 0 {
		limit = 20
	}
	retryCutoff := due.Now.Add(-due.RetryAfter)
	backoffCutoff := due.Now.Add(-due.RetryBackoff)
	var accounts []*models.Account
	result := r.db.WithContext(ctx).
		Where("deleted_at IS NULL").
		Where(r.db.
			Where("chain_status IN ?", []string{models.ChainStatusFailed, models.ChainStatusUnknown}).
			Or("chain_status = ? AND created_at <= ?", models.ChainStatusPending, due.Now.Add(-due.PendingAfter))).
		Where(r.db.
			Where("chain_checked_at IS NULL").
			Or("chain_attempts < ? AND chain_checked_at <= ?", due.MaxAttempts, retryCutoff).
			Or("chain_attempts >= ? AND chain_checked_at <= ?", due.MaxAttempts, backoffCutoff)).
		Order("chain_checked_at ASC NULLS FIRST").
		Limit(limit).
		Find(&accounts)
	if result.Error != nil {
		slog.ErrorContext(ctx, "GetDueChainHeals: database error", slog.Any("error", result.Error))
		return nil, ErrFailedToGetAccount
	}
	return accounts, nil
}

// RecordChainCheck implements AccountRepository.
func (r *accountRepository) RecordChainCheck(ctx context.Context, id string, attempts int, checkedAt time.Time) error {
	result := r.db.WithContext(ctx).
		Model(&models.Account{}).
		Where("id = ? AND deleted_at IS NULL", id).
		Updates(map[string]interface{}{
			"chain_attempts":   attempts,
			"chain_checked_at": checkedAt,
			"updated_at":       time.Now(),
		})
	if result.Error != nil {
		slog.ErrorContext(ctx, "RecordChainCheck: database error", slog.Any("error", result.Error))
		return ErrFailedToUpdateAccount
	}
	if result.RowsAffected == 0 {
		return ErrAccountNotFound
	}
	return nil
}

// ReissueConflict implements AccountRepository. The row is locked for the
// whole move, and nextval is consumed even if the move rolls back, so a
// failed re-issue burns its index rather than handing it out twice.
func (r *accountRepository) ReissueConflict(ctx context.Context, id string, derive func(index int) (string, error)) (*models.Account, error) {
	var out models.Account
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var acct models.Account
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND deleted_at IS NULL", id).
			Take(&acct).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrAccountNotFound
			}
			return err
		}
		if acct.ChainStatus != models.ChainStatusConflict {
			return ErrAccountNotConflict
		}

		index, err := r.GetNextAccountIndexWithTx(ctx, tx)
		if err != nil {
			return err
		}
		address, err := derive(index)
		if err != nil {
			return err
		}

		if err := tx.Model(&models.Account{}).
			Where("id = ?", id).
			Updates(map[string]interface{}{
				"account_index":    index,
				"public_key":       address,
				"chain_status":     models.ChainStatusPending,
				"chain_attempts":   0,
				"chain_checked_at": nil,
				"updated_at":       time.Now(),
			}).Error; err != nil {
			return err
		}
		return tx.Where("id = ?", id).Take(&out).Error
	})
	if err != nil {
		if !errors.Is(err, ErrAccountNotFound) && !errors.Is(err, ErrAccountNotConflict) {
			slog.ErrorContext(ctx, "ReissueConflict: database error", slog.Any("error", err))
		}
		return nil, err
	}
	return &out, nil
}

// ReplaceUncreatedAddress implements AccountRepository.
func (r *accountRepository) ReplaceUncreatedAddress(ctx context.Context, oldAddress, newAddress string) error {
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var acct models.Account
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("public_key = ? AND deleted_at IS NULL", oldAddress).
			Take(&acct).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrAccountNotFound
			}
			return err
		}
		switch acct.ChainStatus {
		case models.ChainStatusConfirmed:
			return ErrAccountOnChain
		case models.ChainStatusConflict:
			return ErrAccountChainConflict
		}
		return tx.Model(&models.Account{}).
			Where("id = ?", acct.ID).
			Updates(map[string]interface{}{
				"public_key":   newAddress,
				"chain_status": models.ChainStatusPending,
				"updated_at":   time.Now(),
			}).Error
	})
	if err != nil && !errors.Is(err, ErrAccountNotFound) && !errors.Is(err, ErrAccountOnChain) && !errors.Is(err, ErrAccountChainConflict) {
		slog.ErrorContext(ctx, "ReplaceUncreatedAddress: database error", slog.Any("error", err))
		return ErrFailedToUpdateAccount
	}
	return err
}

// UpdateChainStatus sets only the on-chain lifecycle state. Kept separate from
// Update so a background reconciler can record what it observed on the network
// without racing the row's other columns. A conflict row is never moved out of
// conflict; the write is refused with ErrAccountChainConflict.
func (r *accountRepository) UpdateChainStatus(ctx context.Context, id, chainStatus string) error {
	query := r.db.WithContext(ctx).
		Model(&models.Account{}).
		Where("id = ? AND deleted_at IS NULL", id)
	if chainStatus != models.ChainStatusConflict {
		query = query.Where("chain_status <> ?", models.ChainStatusConflict)
	}
	result := query.Updates(map[string]interface{}{
		"chain_status": chainStatus,
		"updated_at":   time.Now(),
	})
	if result.Error != nil {
		slog.ErrorContext(ctx, "UpdateChainStatus: database error", slog.Any("error", result.Error))
		return ErrFailedToUpdateAccount
	}
	if result.RowsAffected == 0 {
		var conflicts int64
		if err := r.db.WithContext(ctx).Model(&models.Account{}).
			Where("id = ? AND deleted_at IS NULL AND chain_status = ?", id, models.ChainStatusConflict).
			Count(&conflicts).Error; err == nil && conflicts > 0 {
			return ErrAccountChainConflict
		}
		return ErrAccountNotFound
	}
	return nil
}

// Restore restores a soft-deleted account
func (r *accountRepository) Restore(ctx context.Context, id string) error {
	result := r.db.WithContext(ctx).
		Unscoped().
		Model(&models.Account{}).
		Where("id = ?", id).
		Update("deleted_at", nil)
	if result.RowsAffected == 0 {
		return ErrAccountNotFound
	}
	if result.Error != nil {
		slog.ErrorContext(ctx, "Restore: database error", slog.Any("error", result.Error))
		return ErrFailedToRestoreAccount
	}
	return nil
}

// --- Delete Operations ---

// Delete soft deletes an existing stellar account
func (r *accountRepository) Delete(ctx context.Context, id string) error {
	result := r.db.WithContext(ctx).
		Model(&models.Account{}).
		Where("id = ? AND deleted_at IS NULL", id).
		Update("deleted_at", time.Now())
	if result.RowsAffected == 0 {
		return ErrAccountNotFound
	}
	if result.Error != nil {
		slog.ErrorContext(ctx, "Delete: database error", slog.Any("error", result.Error))
		return ErrFailedToDeleteAccount
	}
	return nil
}
