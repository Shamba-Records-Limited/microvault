package adapters

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/stellar/go-stellar-sdk/keypair"
	"gorm.io/gorm"

	"github.com/Shamba-Records-Limited/microvault/pkg/account"
	"github.com/Shamba-Records-Limited/microvault/pkg/alerts"
	"github.com/Shamba-Records-Limited/microvault/pkg/background"
	"github.com/Shamba-Records-Limited/microvault/pkg/mobile/ussd"
	"github.com/Shamba-Records-Limited/microvault/pkg/models"
	"github.com/Shamba-Records-Limited/microvault/pkg/stellar"
	"github.com/Shamba-Records-Limited/microvault/pkg/user"

	"github.com/samber/oops"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// treasurySignerWeight is the treasury's weight on every borrower account.
// The account's own key gets weight 0, so no threshold may exceed this.
const treasurySignerWeight = 1

// WalletConfig is how borrower accounts are created on-chain.
type WalletConfig struct {
	// TreasuryPublicKey sponsors each account and is its multisig signer.
	TreasuryPublicKey string
	USDCIssuer        string
	EnableMultiSig    bool
	LowThreshold      uint32
	MediumThreshold   uint32
	HighThreshold     uint32
}

// AlertService escalates conditions that need a human. Optional — a nil
// service degrades to logging.
type AlertService = alerts.Service

// userAdapterErr starts an error builder for registration and child-account
// work. Key material is never an attribute — only addresses and indices are.
func userAdapterErr(op string) oops.OopsErrorBuilder {
	return oops.In(pkgErrors.DomainIdentity).
		Tags("registration").
		With(pkgErrors.AttrOperation, op)
}

// UserServiceAdapter adapts the user and account services to implement the USSD UserService interface
type UserServiceAdapter struct {
	userService    user.Service
	accountService account.Service
	stellarService stellar.Service
	networkMapper  *ussd.NetworkMapper
	logger         *slog.Logger
	alerts         AlertService
	// sleep is the retry backoff, injectable so tests do not wait it out.
	sleep        func(time.Duration)
	db           *gorm.DB
	walletConfig WalletConfig
}

// NewUserServiceAdapter creates a new user service adapter. logger and alerts
// may be nil; the logger then falls back to the default and alerts degrade to
// log lines.
func NewUserServiceAdapter(
	userService user.Service,
	accountService account.Service,
	stellarService stellar.Service,
	db *gorm.DB,
	walletCfg WalletConfig,
	logger *slog.Logger,
	alerts AlertService,
) (*UserServiceAdapter, error) {
	if walletCfg.TreasuryPublicKey == "" {
		return nil, userAdapterErr("new").Code(pkgErrors.CodeMissingDependency).Errorf("no treasury address configured")
	}
	if err := walletCfg.validateMultiSig(); err != nil {
		return nil, err
	}

	if logger == nil {
		logger = slog.Default()
	}

	return &UserServiceAdapter{
		userService:    userService,
		accountService: accountService,
		stellarService: stellarService,
		db:             db,
		walletConfig:   walletCfg,
		logger:         logger.With("component", "user_service_adapter"),
		alerts:         alerts,
	}, nil
}

// validateMultiSig refuses settings that would leave borrower accounts
// unusable. Creation keys are discarded, so the treasury must be a signer, and
// a threshold above its weight could never be met.
func (c WalletConfig) validateMultiSig() error {
	errb := userAdapterErr("new").Code(pkgErrors.CodeInvalidConfig)
	if !c.EnableMultiSig {
		return errb.Errorf("ENABLE_MULTI_SIG must be true: account creation keys are not kept")
	}
	for name, v := range map[string]uint32{
		"MULTI_SIG_LOW_THRESHOLD":    c.LowThreshold,
		"MULTI_SIG_MEDIUM_THRESHOLD": c.MediumThreshold,
		"MULTI_SIG_HIGH_THRESHOLD":   c.HighThreshold,
	} {
		if v < 1 || v > treasurySignerWeight {
			return errb.With("setting", name, "value", v, "treasury_weight", treasurySignerWeight).
				Errorf("multisig threshold must be at least 1 and at most the treasury's signer weight")
		}
	}
	return nil
}

// alertOps escalates to the ops team, falling back to a log line when no alert
// service is wired.
func (a *UserServiceAdapter) alertOps(ctx context.Context, subject, message string) {
	alerts.Raise(ctx, a.alerts, a.logger, subject, message)
}

// GetUserWithAccounts retrieves a user and their accounts by ID or phone number
func (a *UserServiceAdapter) GetUserWithAccounts(ctx context.Context, userIDOrPhone string) (any, []any, error) {
	var userResp *user.UserResponse
	var err error

	// Check if input is a valid UUID - if so, try GetByID first
	if _, uuidErr := uuid.Parse(userIDOrPhone); uuidErr == nil {
		// Input is a valid UUID, try to get by ID
		userResp, err = a.userService.GetByID(ctx, userIDOrPhone)
		if err != nil {
			// If not found by ID, try by mobile number as fallback
			userResp, err = a.userService.GetByMobileNumber(ctx, userIDOrPhone)
			if err != nil {
				return nil, nil, err
			}
		}
	} else {
		// Input is not a UUID (likely a phone number), get by mobile number
		userResp, err = a.userService.GetByMobileNumber(ctx, userIDOrPhone)
		if err != nil {
			return nil, nil, err
		}
	}

	// Convert UserResponse to map for generic interface
	userMap := map[string]any{
		"id":                  userResp.ID,
		"mobile_number":       userResp.MobileNumber,
		"country_code":        userResp.CountryCode,
		"mobile_network_code": userResp.MobileNetworkCode,
		"momo_network_code":   userResp.MomoNetworkCode,
		"momo_network_name":   userResp.MomoNetworkName,
		"telco_name":          userResp.TelcoName,
		"full_name":           userResp.FullName,
		"national_id":         userResp.NationalID,
		"kyc_status":          userResp.KYCStatus,
		"status":              userResp.Status,
		"role":                userResp.Role,
		"preferred_language":  userResp.PreferredLanguage,
		"created_at":          userResp.CreatedAt,
		"updated_at":          userResp.UpdatedAt,
	}

	if userResp.BirthDate != nil {
		userMap["birth_date"] = userResp.BirthDate.Format("2006-01-02")
	}

	if userResp.Address != "" {
		userMap["address"] = userResp.Address
	}
	if userResp.City != "" {
		userMap["city"] = userResp.City
	}
	if userResp.PostalCode != "" {
		userMap["postal_code"] = userResp.PostalCode
	}

	if userResp.KYCVerifiedAt != nil {
		userMap["kyc_verified_at"] = *userResp.KYCVerifiedAt
	}

	// Get user's account
	accountResp, err := a.accountService.GetByUserID(ctx, userResp.ID)
	if err != nil {
		if !errors.Is(err, account.ErrAccountNotFound) {
			a.logger.ErrorContext(ctx, "could not load the user's account", slog.String("user_id", userResp.ID), slog.Any("error", err))
		}
		return userMap, []any{}, nil
	}

	// Convert AccountResponse to map
	accountMap := map[string]any{
		"id":            accountResp.ID,
		"user_id":       accountResp.UserID,
		"public_key":    accountResp.PublicKey,
		"account_index": accountResp.AccountIndex,
		"status":        accountResp.Status,
		"created_at":    accountResp.CreatedAt,
		"updated_at":    accountResp.UpdatedAt,
	}

	accounts := []any{accountMap}

	return userMap, accounts, nil
}

// buildSponsoredAccountReq assembles the sponsored-creation request for a child
// keypair, including multi-sig config when enabled. Shared by the registration
// path and EnsureOnChainAccount so both build identical account parameters.
// The child key signs only the creation transaction and is then dropped.
func (a *UserServiceAdapter) buildSponsoredAccountReq(childKP *keypair.Full) stellar.CreateAccountRequest {
	req := stellar.CreateAccountRequest{
		ChildKeypair:    childKP,
		StartingBalance: "0", // Fully sponsored
		EnableMultiSig:  a.walletConfig.EnableMultiSig,
	}
	if a.walletConfig.EnableMultiSig {
		req.MultiSigConfig = &stellar.MultiSigConfig{
			TreasurySigner: a.walletConfig.TreasuryPublicKey,
			TreasuryWeight: treasurySignerWeight,
			ChildWeight:    0,
			LowThreshold:   a.walletConfig.LowThreshold,
			MedThreshold:   a.walletConfig.MediumThreshold,
			HighThreshold:  a.walletConfig.HighThreshold,
		}
	}
	return req
}

// EnsureOnChainAccount guarantees the child account at address exists on the
// Stellar network and returns the address to use. The account is a fund-less
// on-chain identity used for tracking/auditing, so lending must not proceed
// without it. Creation keys are never kept, so an account that is not on-chain
// is created at a new random address, which replaces the stored one before
// submission. Idempotent and safe to call before each disbursement.
func (a *UserServiceAdapter) EnsureOnChainAccount(ctx context.Context, address string) (string, error) {
	if err := a.refuseConflict(ctx, address); err != nil {
		return "", err
	}

	exists, err := a.stellarService.AccountExists(ctx, address)
	if err != nil {
		return "", userAdapterErr("ensure_account").With(pkgErrors.AttrAddress, address).Code(pkgErrors.CodeTransportFailed).
			Wrapf(fmt.Errorf("%w: %w", account.ErrChainCheckUnavailable, err), "could not check whether the account exists on-chain")
	}
	if exists {
		return address, a.adoptExisting(ctx, address)
	}

	childKP, err := keypair.Random()
	if err != nil {
		return "", userAdapterErr("ensure_account").Code(pkgErrors.CodeBuildFailed).Wrapf(err, "could not generate an account key")
	}
	fresh := childKP.Address()
	if a.accountService != nil {
		if err := a.accountService.ReplaceUncreatedAddress(ctx, address, fresh); err != nil {
			return "", userAdapterErr("ensure_account").With(pkgErrors.AttrAddress, address).Code(pkgErrors.CodeStateWriteFailed).
				Wrapf(err, "could not store the new account address")
		}
	}

	if err := a.stellarService.CreateSponsoredAccount(ctx, a.buildSponsoredAccountReq(childKP)); err != nil {
		return "", userAdapterErr("ensure_account").With(pkgErrors.AttrAddress, fresh).Code(pkgErrors.CodeSubmitFailed).Wrapf(err, "could not create the on-chain account")
	}
	a.confirmChainStatus(ctx, fresh)
	a.logger.InfoContext(ctx, "created missing on-chain account",
		"previous_address", address, "address", fresh)
	return fresh, nil
}

// refuseConflict fails closed: an address whose derivation index was reused
// exists on-chain but belongs to another account, so the existence check
// below would wrongly confirm it. A failed lookup refuses too, since lending
// against an unchecked account is worse than cancelling one loan.
func (a *UserServiceAdapter) refuseConflict(ctx context.Context, address string) error {
	if a.accountService == nil {
		return nil
	}
	acct, err := a.accountService.GetByPublicKey(ctx, address)
	if err != nil {
		return userAdapterErr("ensure_account").With(pkgErrors.AttrAddress, address).
			Code(pkgErrors.CodeAccountLoadFailed).
			Wrapf(fmt.Errorf("%w: %w", account.ErrChainCheckUnavailable, err), "could not load the account to check for a derivation conflict")
	}
	if acct.ChainStatus == models.ChainStatusConflict {
		return userAdapterErr("ensure_account").With(pkgErrors.AttrAddress, address).
			Code(pkgErrors.CodeDerivationIndexReused).
			Hint("Re-issue this account at a fresh index; the address belongs to another account.").
			Wrap(account.ErrDerivationConflict)
	}
	return nil
}

// adoptExisting confirms an already-existing address for confirmed, pending
// and pre-tracking rows. A failed row means our creation was rejected, so an
// account at its address is someone else's: it is flagged conflict and refused.
func (a *UserServiceAdapter) adoptExisting(ctx context.Context, address string) error {
	if a.accountService == nil {
		return nil
	}
	acct, err := a.accountService.GetByPublicKey(ctx, address)
	if err != nil {
		return userAdapterErr("ensure_account").With(pkgErrors.AttrAddress, address).
			Code(pkgErrors.CodeAccountLoadFailed).
			Wrapf(fmt.Errorf("%w: %w", account.ErrChainCheckUnavailable, err), "could not load the account to check ownership")
	}
	switch acct.ChainStatus {
	case models.ChainStatusConfirmed:
		return nil
	case models.ChainStatusPending, models.ChainStatusUnknown:
		a.setChainStatus(ctx, acct.ID, models.ChainStatusConfirmed)
		return nil
	}
	a.setChainStatus(ctx, acct.ID, models.ChainStatusConflict)
	return userAdapterErr("ensure_account").With(pkgErrors.AttrAddress, address).
		With("chain_status", acct.ChainStatus).
		Code(pkgErrors.CodeDerivationIndexReused).
		Hint("Our creation of this address failed yet it exists on-chain; verify ownership or re-issue at a fresh index.").
		Wrap(account.ErrDerivationConflict)
}

// confirmChainStatus marks the account behind address as present on-chain. Best
// effort: the account genuinely exists at this point, so a bookkeeping failure
// must not fail the caller — worst case a later ensure records it.
func (a *UserServiceAdapter) confirmChainStatus(ctx context.Context, address string) {
	if a.accountService == nil {
		return
	}
	acct, err := a.accountService.GetByPublicKey(ctx, address)
	if err != nil {
		a.logger.WarnContext(ctx, "could not resolve account to confirm chain status",
			"address", address, "error", err)
		return
	}
	if acct.ChainStatus == models.ChainStatusConfirmed || acct.ChainStatus == models.ChainStatusConflict {
		return
	}
	a.setChainStatus(ctx, acct.ID, models.ChainStatusConfirmed)
}

// createSponsoredAccountAsync submits the child account's sponsored-creation
// transaction off the USSD request path. It is detached from the turn's
// cancellation so it outlives it, retries transient failures, and records the
// outcome on accounts.chain_status so a failure is queryable rather than
// log-only.
func (a *UserServiceAdapter) createSponsoredAccountAsync(ctx context.Context, userID, accountID string, req stellar.CreateAccountRequest) {
	defer background.Recover(ctx, "sponsored_account")
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer cancel()

	address := req.ChildKeypair.Address()

	const attempts = 3
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err = a.stellarService.CreateSponsoredAccount(ctx, req); err == nil {
			a.setChainStatus(ctx, accountID, models.ChainStatusConfirmed)
			a.logger.InfoContext(ctx, "sponsored Stellar account created",
				"user_id", userID, "account_id", accountID, "address", address)
			return
		}
		a.logger.WarnContext(ctx, "sponsored account creation attempt failed",
			"user_id", userID, "account_id", accountID, "address", address,
			"attempt", attempt, "attempts", attempts, "error", err)

		// Bad signatures and failed operations are properties of the
		// transaction, not the network: the next attempt builds the same one.
		if errors.Is(err, stellar.ErrTransactionRejectedPermanent) {
			a.logger.ErrorContext(ctx, "rejection is permanent — abandoning retries",
				"user_id", userID, "account_id", accountID, "address", address, "error", err)
			break
		}
		if attempt < attempts {
			a.backoff(time.Duration(attempt) * 2 * time.Second)
		}
	}

	if acct, getErr := a.accountService.GetByPublicKey(ctx, address); getErr == nil && acct != nil && acct.ChainStatus == models.ChainStatusConfirmed {
		return
	}

	// Marked before alerting: the durable record is what a reconciler reads,
	// and it must survive whether or not the alert is delivered.
	a.setChainStatus(ctx, accountID, models.ChainStatusFailed)
	a.logger.ErrorContext(ctx, "sponsored account creation permanently failed — needs reconciliation",
		"user_id", userID, "account_id", accountID, "address", address, "error", err)
	a.alertOps(ctx, "Stellar account creation failed",
		fmt.Sprintf("User %s account %s (%s) has no on-chain account after %d attempts: %v. "+
			"chain_status=failed; lending is blocked until it is healed.",
			userID, accountID, address, attempts, err))
}

// backoff waits between creation attempts. Nil means the real clock.
func (a *UserServiceAdapter) backoff(d time.Duration) {
	if a.sleep != nil {
		a.sleep(d)
		return
	}
	time.Sleep(d)
}

// setChainStatus persists an observed on-chain state. Uses its own context so
// the write still lands when the caller's has expired mid-retry.
func (a *UserServiceAdapter) setChainStatus(ctx context.Context, accountID, status string) {
	if accountID == "" {
		return
	}
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
	}
	if err := a.accountService.UpdateChainStatus(ctx, accountID, status); err != nil {
		a.logger.ErrorContext(ctx, "failed to record account chain status",
			"account_id", accountID, "chain_status", status, "error", err)
	}
}

// UpdateBio sets the optional SEP-9 bio fields on an existing user. Only
// non-empty fields are applied; a malformed birth date is skipped.
func (a *UserServiceAdapter) UpdateBio(ctx context.Context, userID string, bio ussd.BioUpdate) error {
	req := user.UpdateUserRequest{}
	if bio.Address != "" {
		req.Address = &bio.Address
	}
	if bio.City != "" {
		req.City = &bio.City
	}
	if bio.PostalCode != "" {
		req.PostalCode = &bio.PostalCode
	}
	if bio.BirthDate != "" {
		if t, err := time.Parse("2006-01-02", bio.BirthDate); err == nil {
			req.BirthDate = &models.Date{Time: t}
		}
	}
	_, err := a.userService.Update(ctx, userID, req)
	return err
}

// GetUserIDByNationalID resolves the account behind a national ID, or "" if none.
func (a *UserServiceAdapter) GetUserIDByNationalID(ctx context.Context, nationalID string) (string, error) {
	userResp, err := a.userService.GetByNationalID(ctx, nationalID)
	if err != nil {
		if errors.Is(err, user.ErrUserNotFound) {
			return "", nil
		}
		return "", err
	}
	return userResp.ID, nil
}

// RebindMobileNumber moves an account to a new MSISDN (new-SIM recovery).
func (a *UserServiceAdapter) RebindMobileNumber(ctx context.Context, userID, mobileNumber string) error {
	return a.userService.RebindMobileNumber(ctx, userID, mobileNumber)
}

// NationalIDExists reports whether a user is already registered with nationalID.
func (a *UserServiceAdapter) NationalIDExists(ctx context.Context, nationalID string) (bool, error) {
	if _, err := a.userService.GetByNationalID(ctx, nationalID); err != nil {
		if errors.Is(err, user.ErrUserNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// RegisterUser registers a new user and auto-creates a Stellar account
func (a *UserServiceAdapter) RegisterUser(ctx context.Context, req *ussd.RegisterUserRequest) (any, []any, error) {
	// Map Africa's Talking network code to MoMo network info
	var momoNetworkCode, momoNetworkName, telcoName string
	var countryCode string

	if req.NetworkCode != "" && a.networkMapper != nil {
		networkInfo, err := a.networkMapper.MapMobileNetworkCode(req.NetworkCode)
		if err != nil {
			if a.logger != nil {
				a.logger.WarnContext(ctx, "failed to map mobile network code",
					slog.String("mobile_network_code", req.NetworkCode),
					slog.String("error", err.Error()),
				)
			} else {
				a.logger.ErrorContext(ctx, "failed to map mobile network code", slog.String("network_code", req.NetworkCode), slog.Any("error", err))
			}
		} else {
			momoNetworkCode = networkInfo.MomoNetworkCode
			momoNetworkName = networkInfo.MomoNetworkName
			telcoName = networkInfo.TelcoName
			countryCode = networkInfo.Country

			if a.logger != nil {
				a.logger.InfoContext(ctx, "mapped mobile network code",
					slog.String("at_network_code", req.NetworkCode),
					slog.String("momo_network_code", networkInfo.MomoNetworkCode),
					slog.String("momo_network_name", networkInfo.MomoNetworkName),
					slog.String("country", networkInfo.Country),
				)
			}
		}
	}

	// 2. Convert USSD RegisterUserRequest to user service CreateUserRequest
	createReq := user.CreateUserRequest{
		MobileNumber:      req.MobileNumber,
		CountryCode:       countryCode,
		MobileNetworkCode: req.NetworkCode,
		MomoNetworkCode:   momoNetworkCode,
		MomoNetworkName:   momoNetworkName,
		TelcoName:         telcoName,
		FullName:          req.FullName,
		NationalID:        req.NationalID,
		PreferredLanguage: req.PreferredLanguage,
		Role:              "user",
		Address:           req.Address,
		City:              req.City,
		PostalCode:        req.PostalCode,
	}
	if req.PinHash != "" {
		createReq.PinHash = &req.PinHash
		createReq.PinSetAt = req.PinSetAt
	}
	if req.BirthDate != "" {
		if t, err := time.Parse("2006-01-02", req.BirthDate); err == nil {
			createReq.BirthDate = &models.Date{Time: t}
		}
	}

	// Set default language if not provided
	if createReq.PreferredLanguage == "" {
		createReq.PreferredLanguage = "en"
	}

	// 3. BEGIN DATABASE TRANSACTION - Ensure atomic user + account creation
	tx := a.db.Begin()
	if tx.Error != nil {
		return nil, nil, userAdapterErr("register").Code(pkgErrors.CodeStateWriteFailed).Wrapf(tx.Error, "could not begin the registration transaction")
	}

	// Ensure rollback on panic
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
			a.logger.ErrorContext(ctx, "Panic during user registration, rolled back transaction", slog.Any("r", r))
		}
	}()

	// Create user in transaction context
	userResp, err := a.userService.CreateWithTx(ctx, tx, createReq)
	if err != nil {
		tx.Rollback()
		return nil, nil, userAdapterErr("register").Code(pkgErrors.CodeStateWriteFailed).Wrapf(err, "could not create the user")
	}

	// The global account index identifies the account to anchors (see
	// stellaranchor.ChildAccountMemo).
	accountIndex, err := a.accountService.GetNextAccountIndexWithTx(ctx, tx)
	if err != nil {
		tx.Rollback()
		return nil, nil, userAdapterErr("register").Code(pkgErrors.CodeStateWriteFailed).Wrapf(err, "could not reserve the next account index")
	}
	a.logger.InfoContext(ctx, "assigned global account index", slog.Int("account_index", accountIndex), slog.String("user_id", userResp.ID))

	childKP, err := keypair.Random()
	if err != nil {
		tx.Rollback()
		return nil, nil, userAdapterErr("register").Code(pkgErrors.CodeBuildFailed).Wrapf(err, "could not generate an account key")
	}

	// Build the sponsored-account creation request. The on-chain submit is
	// deferred to a background goroutine after commit: it takes several seconds
	// to confirm and the USSD gateway ends sessions on multi-second turns.
	stellarReq := a.buildSponsoredAccountReq(childKP)

	// Create account record in database with transaction
	accountResp, err := a.accountService.CreateWithTx(ctx, tx, account.CreateAccountRequest{
		UserID:       userResp.ID,
		PublicKey:    childKP.Address(),
		AccountIndex: &accountIndex,
	})
	if err != nil {
		tx.Rollback()
		return nil, nil, userAdapterErr("register").With(pkgErrors.AttrUserID, userResp.ID).Code(pkgErrors.CodeStateWriteFailed).Wrapf(err, "could not create the account record")
	}

	// COMMIT TRANSACTION - user + account row created atomically
	if err := tx.Commit().Error; err != nil {
		return nil, nil, userAdapterErr("register").With(pkgErrors.AttrUserID, userResp.ID).Code(pkgErrors.CodeStateWriteFailed).Wrapf(err, "could not commit the registration transaction")
	}

	// Submit the on-chain sponsored-account creation off the USSD request path
	// so the turn returns immediately and the gateway session survives.
	go a.createSponsoredAccountAsync(ctx, userResp.ID, accountResp.ID, stellarReq)

	a.logger.InfoContext(ctx, "registered user, on-chain creation dispatched", slog.String("user_id", userResp.ID), slog.String("address", childKP.Address()), slog.Int("account_index", accountIndex))

	// Convert UserResponse to map
	userMap := map[string]any{
		"id":                  userResp.ID,
		"mobile_number":       userResp.MobileNumber,
		"country_code":        userResp.CountryCode,
		"mobile_network_code": userResp.MobileNetworkCode,
		"momo_network_code":   userResp.MomoNetworkCode,
		"momo_network_name":   userResp.MomoNetworkName,
		"telco_name":          userResp.TelcoName,
		"full_name":           userResp.FullName,
		"national_id":         userResp.NationalID,
		"kyc_status":          userResp.KYCStatus,
		"status":              userResp.Status,
		"role":                userResp.Role,
		"preferred_language":  userResp.PreferredLanguage,
		"created_at":          userResp.CreatedAt,
		"updated_at":          userResp.UpdatedAt,
	}

	// Convert account to map
	accountMap := map[string]any{
		"id":            accountResp.ID,
		"user_id":       accountResp.UserID,
		"public_key":    accountResp.PublicKey,
		"account_index": accountResp.AccountIndex,
		"status":        accountResp.Status,
		"created_at":    accountResp.CreatedAt,
		"updated_at":    accountResp.UpdatedAt,
	}

	return userMap, []any{accountMap}, nil
}
