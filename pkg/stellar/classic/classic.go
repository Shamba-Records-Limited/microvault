package classic

import (
	"context"
	"encoding/base64"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/Shamba-Records-Limited/microvault/pkg/keys"
	"github.com/Shamba-Records-Limited/microvault/pkg/telemetry"

	"github.com/stellar/go-stellar-sdk/clients/rpcclient"
	"github.com/stellar/go-stellar-sdk/keypair"
	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/protocols/stellarcore"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/Shamba-Records-Limited/microvault/pkg/stellar/rpc"
	"github.com/Shamba-Records-Limited/microvault/pkg/stellar/sourcelock"
	"github.com/Shamba-Records-Limited/microvault/pkg/stellar/types"

	"github.com/samber/oops"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// RPCClient defines the interface for Stellar RPC operations
type RPCClient interface {
	LoadAccount(ctx context.Context, address string) (txnbuild.Account, error)
	SendTransaction(ctx context.Context, req protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error)
	GetTransaction(ctx context.Context, req protocol.GetTransactionRequest) (protocol.GetTransactionResponse, error)
	GetLedgerEntries(ctx context.Context, req protocol.GetLedgerEntriesRequest) (protocol.GetLedgerEntriesResponse, error)
}

// Ensure rpcclient.Client implements RPCClient
var _ RPCClient = (*rpcclient.Client)(nil)

// Service defines the interface for Stellar classic operations.
type Service interface {
	// CreateSponsoredAccount creates a new sponsored child account.
	CreateSponsoredAccount(ctx context.Context, req types.CreateAccountRequest) error

	// EstablishSponsoredTrustline adds a treasury-sponsored USDC trustline to an existing child account.
	EstablishSponsoredTrustline(ctx context.Context, req types.EstablishTrustlineRequest) error

	// SponsoredPaymentTransaction executes a sponsored payment from a child account.
	SponsoredPaymentTransaction(ctx context.Context, req types.SponsoredPaymentTransactionRequest) (*types.SponsoredPaymentTransactionResponse, error)

	// SendUSDC sends USDC directly from the treasury wallet to an external Stellar address with a memo.
	SendUSDC(ctx context.Context, req types.SendUSDCRequest) (*types.SendUSDCResponse, error)

	// CheckUSDCTrustline checks if an external address has a trustline for our USDC asset.
	CheckUSDCTrustline(ctx context.Context, address string) (bool, error)

	// AccountExists reports whether the given address is a funded/created account
	// on the Stellar network. A failed load is reported as "not present" so the
	// caller can attempt creation.
	AccountExists(ctx context.Context, address string) (bool, error)
}

// classicErr starts an error builder for non-Soroban Stellar work.
func classicErr(op string) oops.OopsErrorBuilder {
	return oops.In(pkgErrors.DomainStellarClassic).Tags("classic").With(pkgErrors.AttrOperation, op)
}

type service struct {
	rpcClient         RPCClient
	networkPassphrase string
	treasury          keys.Signer
	usdcIssuer        string
	logger            *slog.Logger
}

// NewService creates a new classic Stellar service
func NewService(
	rpcClient *rpcclient.Client,
	networkPassphrase string,
	treasury keys.Signer,
	usdcIssuer string,
) Service {
	return &service{
		rpcClient:         rpcClient,
		networkPassphrase: networkPassphrase,
		treasury:          treasury,
		usdcIssuer:        usdcIssuer,
		logger:            slog.Default().With(slog.String("service", "classic")),
	}
}

// NewServiceWithClient creates a new classic Stellar service with a custom RPC client
func NewServiceWithClient(
	rpcClient RPCClient,
	networkPassphrase string,
	treasury keys.Signer,
	usdcIssuer string,
) Service {
	return &service{
		rpcClient:         rpcClient,
		networkPassphrase: networkPassphrase,
		treasury:          treasury,
		usdcIssuer:        usdcIssuer,
		logger:            slog.Default().With(slog.String("service", "classic")),
	}
}

// sourceAddress is the account every classic submission here is sourced
// from, and so the key its submissions are serialised on.
func (s *service) sourceAddress() string {
	return s.treasury.Address()
}

// CreateSponsoredAccount implements the classic create account operation through sponsorship.
func (s *service) CreateSponsoredAccount(ctx context.Context, req types.CreateAccountRequest) error {
	ctx, span := telemetry.Tracer().Start(ctx, "stellar.CreateSponsoredAccount")
	defer span.End()
	err := sourcelock.Hold(ctx, s.sourceAddress(), func(ctx context.Context) error { return s.createSponsoredAccount(ctx, req) })
	telemetry.RecordError(span, err)
	return err
}

// createSponsoredAccount is CreateSponsoredAccount without the span.
func (s *service) createSponsoredAccount(ctx context.Context, req types.CreateAccountRequest) error {
	// 2. Get sponsor account from network
	sponsorAccount, err := s.rpcClient.LoadAccount(ctx, s.treasury.Address())
	if err != nil {
		return types.ErrFailedToLoadAccount
	}

	// 3. Bundle operations
	childPublicKey := req.ChildKeypair.Address()
	ops := []txnbuild.Operation{
		// Begin sponsorship of future reserves
		&txnbuild.BeginSponsoringFutureReserves{
			SponsoredID: childPublicKey,
		},

		// Create account
		&txnbuild.CreateAccount{
			Destination: childPublicKey,
			Amount:      req.StartingBalance,
		},
	}

	// Add multi-sig operations if enabled
	if req.EnableMultiSig && req.MultiSigConfig != nil {
		ops = append(ops,
			&txnbuild.SetOptions{
				SourceAccount: childPublicKey,
				Signer: &txnbuild.Signer{
					Address: req.MultiSigConfig.TreasurySigner,
					Weight:  txnbuild.Threshold(req.MultiSigConfig.TreasuryWeight),
				},
			},
			&txnbuild.SetOptions{
				SourceAccount:   childPublicKey,
				MasterWeight:    txnbuild.NewThreshold(txnbuild.Threshold(req.MultiSigConfig.ChildWeight)),
				LowThreshold:    txnbuild.NewThreshold(txnbuild.Threshold(req.MultiSigConfig.LowThreshold)),
				MediumThreshold: txnbuild.NewThreshold(txnbuild.Threshold(req.MultiSigConfig.MedThreshold)),
				HighThreshold:   txnbuild.NewThreshold(txnbuild.Threshold(req.MultiSigConfig.HighThreshold)),
			},
		)
	}

	// End sponsorship of future reserves
	ops = append(ops, &txnbuild.EndSponsoringFutureReserves{
		SourceAccount: childPublicKey,
	})

	// 4. Build transaction
	tx, err := txnbuild.NewTransaction(
		txnbuild.TransactionParams{
			SourceAccount:        sponsorAccount,
			IncrementSequenceNum: true,
			BaseFee:              txnbuild.MinBaseFee,
			Preconditions: txnbuild.Preconditions{
				TimeBounds: txnbuild.NewTimeout(int64(types.TxValidity.Seconds())),
			},
			Operations: ops,
		},
	)
	if err != nil {
		s.logger.ErrorContext(ctx, "CreateSponsoredAccount: failed to build transaction", slog.Any("error", err))
		return types.ErrFailedToBuildTransaction
	}

	// 5. Sign with the treasury
	tx, err = keys.SignTx(ctx, tx, s.networkPassphrase, s.treasury)
	if err != nil {
		s.logger.ErrorContext(ctx, "CreateSponsoredAccount: failed to sign transaction with sponsor key", slog.Any("error", err))
		return types.ErrFailedToSignWithSponsorKey
	}

	// 6. Sign with child keypair
	tx, err = tx.Sign(s.networkPassphrase, req.ChildKeypair)
	if err != nil {
		s.logger.ErrorContext(ctx, "CreateSponsoredAccount: failed to sign transaction with child key", slog.Any("error", err))
		return types.ErrFailedToSignTransaction
	}

	// 7. Convert transaction to XDR format
	xdrTx, err := tx.Base64()
	if err != nil {
		s.logger.ErrorContext(ctx, "CreateSponsoredAccount: failed to convert transaction to XDR", slog.Any("error", err))
		return types.ErrFailedToConvertTransaction
	}

	// 8. Submit to Stellar network using RPC client
	txResponse, err := s.rpcClient.SendTransaction(ctx, protocol.SendTransactionRequest{
		Transaction: xdrTx,
	})
	if err != nil {
		s.logger.ErrorContext(ctx, "CreateSponsoredAccount: failed to submit transaction", slog.Any("error", err))
		return types.ErrFailedToSubmitTransaction
	}

	// 9. Check submission status
	s.logger.InfoContext(ctx, "CreateSponsoredAccount: transaction submission status: hash", slog.String("status", txResponse.Status), slog.String("hash", txResponse.Hash))

	// Handle different submission statuses
	switch txResponse.Status {
	case stellarcore.TXStatusError:
		return rejectionError("CreateSponsoredAccount", txResponse)
	case stellarcore.TXStatusTryAgainLater:
		s.logger.InfoContext(ctx, "CreateSponsoredAccount: stellar-core is overloaded, try again later")
		return types.ErrStellarCoreOverloaded
	case stellarcore.TXStatusDuplicate:
		s.logger.InfoContext(ctx, "CreateSponsoredAccount: duplicate transaction detected")
	case stellarcore.TXStatusPending:
		s.logger.InfoContext(ctx, "CreateSponsoredAccount: transaction pending")
	default:
		s.logger.InfoContext(ctx, "CreateSponsoredAccount: unknown submission status", slog.String("status", txResponse.Status))
	}

	txHash := txResponse.Hash
	s.logger.InfoContext(ctx, "transaction submitted, waiting for confirmation",
		slog.String("operation", "CreateSponsoredAccount"),
		slog.String("tx_hash", txHash),
	)

	// 10. Wait for transaction to be applied to the ledger
	pollCfg := rpc.DefaultPollConfig()
	pollCfg.Logger = s.logger
	txResult, err := rpc.PollTransaction(ctx, s.rpcClient, txHash, pollCfg)
	if err != nil {
		s.logger.ErrorContext(ctx, "transaction failed",
			slog.String("operation", "CreateSponsoredAccount"),
			slog.String("tx_hash", txHash),
			slog.String("error", err.Error()),
		)
		return types.ErrTransactionFailed
	}

	if txResult.Status != protocol.TransactionStatusSuccess {
		s.logger.ErrorContext(ctx, "transaction not successful",
			slog.String("operation", "CreateSponsoredAccount"),
			slog.String("tx_hash", txHash),
			slog.String("status", txResult.Status),
		)
		return types.ErrTransactionNotSuccessful
	}

	s.logger.InfoContext(ctx, "account created successfully on Stellar",
		slog.String("operation", "CreateSponsoredAccount"),
		slog.String("account", childPublicKey),
		slog.String("tx_hash", txHash),
	)
	return nil
}

// EstablishSponsoredTrustline adds a USDC trustline to an existing child account, with the
// treasury sponsoring the trustline's reserve.
func (s *service) EstablishSponsoredTrustline(ctx context.Context, req types.EstablishTrustlineRequest) error {
	ctx, span := telemetry.Tracer().Start(ctx, "stellar.EstablishSponsoredTrustline")
	defer span.End()
	err := sourcelock.Hold(ctx, s.sourceAddress(), func(ctx context.Context) error { return s.establishSponsoredTrustline(ctx, req) })
	telemetry.RecordError(span, err)
	return err
}

// establishSponsoredTrustline is EstablishSponsoredTrustline without the span.
func (s *service) establishSponsoredTrustline(ctx context.Context, req types.EstablishTrustlineRequest) error {
	// 2. Get sponsor account from network
	sponsorAccount, err := s.rpcClient.LoadAccount(ctx, s.treasury.Address())
	if err != nil {
		return types.ErrFailedToLoadAccount
	}

	// 3. Define asset configuration
	usdcAsset := txnbuild.CreditAsset{
		Code:   "USDC",
		Issuer: s.usdcIssuer,
	}

	changeTrustAsset, err := usdcAsset.ToChangeTrustAsset()
	if err != nil {
		return types.ErrFailedToConvertCreditAsset
	}

	// 4. Bundle sponsored trustline operations
	childPublicKey := req.ChildKeypair.Address()
	ops := []txnbuild.Operation{
		&txnbuild.BeginSponsoringFutureReserves{
			SponsoredID: childPublicKey,
		},
		&txnbuild.ChangeTrust{
			Line:          changeTrustAsset,
			Limit:         txnbuild.MaxTrustlineLimit,
			SourceAccount: childPublicKey,
		},
		&txnbuild.EndSponsoringFutureReserves{
			SourceAccount: childPublicKey,
		},
	}

	// 5. Build transaction
	tx, err := txnbuild.NewTransaction(
		txnbuild.TransactionParams{
			SourceAccount:        sponsorAccount,
			IncrementSequenceNum: true,
			BaseFee:              txnbuild.MinBaseFee,
			Preconditions: txnbuild.Preconditions{
				TimeBounds: txnbuild.NewTimeout(int64(types.TxValidity.Seconds())),
			},
			Operations: ops,
		},
	)
	if err != nil {
		s.logger.ErrorContext(ctx, "EstablishSponsoredTrustline: failed to build transaction", slog.Any("error", err))
		return types.ErrFailedToBuildTransaction
	}

	// 6. Sign with the treasury
	tx, err = keys.SignTx(ctx, tx, s.networkPassphrase, s.treasury)
	if err != nil {
		s.logger.ErrorContext(ctx, "EstablishSponsoredTrustline: failed to sign transaction with sponsor key", slog.Any("error", err))
		return types.ErrFailedToSignWithSponsorKey
	}

	// 7. Sign with child keypair
	tx, err = tx.Sign(s.networkPassphrase, req.ChildKeypair)
	if err != nil {
		s.logger.ErrorContext(ctx, "EstablishSponsoredTrustline: failed to sign transaction with child key", slog.Any("error", err))
		return types.ErrFailedToSignTransaction
	}

	// 8. Convert transaction to XDR format
	xdrTx, err := tx.Base64()
	if err != nil {
		s.logger.ErrorContext(ctx, "EstablishSponsoredTrustline: failed to convert transaction to XDR", slog.Any("error", err))
		return types.ErrFailedToConvertTransaction
	}

	// 9. Submit to Stellar network using RPC client
	txResponse, err := s.rpcClient.SendTransaction(ctx, protocol.SendTransactionRequest{
		Transaction: xdrTx,
	})
	if err != nil {
		s.logger.ErrorContext(ctx, "EstablishSponsoredTrustline: failed to submit transaction", slog.Any("error", err))
		return types.ErrFailedToSubmitTransaction
	}

	// 10. Check submission status
	s.logger.InfoContext(ctx, "EstablishSponsoredTrustline: transaction submission status: hash", slog.String("status", txResponse.Status), slog.String("hash", txResponse.Hash))

	switch txResponse.Status {
	case stellarcore.TXStatusError:
		return rejectionError("EstablishSponsoredTrustline", txResponse)
	case stellarcore.TXStatusTryAgainLater:
		s.logger.InfoContext(ctx, "EstablishSponsoredTrustline: stellar-core is overloaded, try again later")
		return types.ErrStellarCoreOverloaded
	case stellarcore.TXStatusDuplicate:
		s.logger.InfoContext(ctx, "EstablishSponsoredTrustline: duplicate transaction detected")
	case stellarcore.TXStatusPending:
		s.logger.InfoContext(ctx, "EstablishSponsoredTrustline: transaction pending")
	default:
		s.logger.InfoContext(ctx, "EstablishSponsoredTrustline: unknown submission status", slog.String("status", txResponse.Status))
	}

	txHash := txResponse.Hash
	s.logger.InfoContext(ctx, "transaction submitted, waiting for confirmation",
		slog.String("operation", "EstablishSponsoredTrustline"),
		slog.String("tx_hash", txHash),
	)

	// 11. Wait for transaction to be applied to the ledger
	pollCfg := rpc.DefaultPollConfig()
	pollCfg.Logger = s.logger
	txResult, err := rpc.PollTransaction(ctx, s.rpcClient, txHash, pollCfg)
	if err != nil {
		s.logger.ErrorContext(ctx, "transaction failed",
			slog.String("operation", "EstablishSponsoredTrustline"),
			slog.String("tx_hash", txHash),
			slog.String("error", err.Error()),
		)
		return types.ErrTransactionFailed
	}

	if txResult.Status != protocol.TransactionStatusSuccess {
		s.logger.ErrorContext(ctx, "transaction not successful",
			slog.String("operation", "EstablishSponsoredTrustline"),
			slog.String("tx_hash", txHash),
			slog.String("status", txResult.Status),
		)
		return types.ErrTransactionNotSuccessful
	}

	s.logger.InfoContext(ctx, "sponsored USDC trustline established",
		slog.String("operation", "EstablishSponsoredTrustline"),
		slog.String("account", childPublicKey),
		slog.String("tx_hash", txHash),
	)
	return nil
}

// SponsoredPaymentTransaction implements the classic payment operation using sponsorship.
// Sourcing from a child account requires that child to already hold the asset, which means a
// trustline established via EstablishSponsoredTrustline first — child accounts are created without one.
func (s *service) SponsoredPaymentTransaction(ctx context.Context, req types.SponsoredPaymentTransactionRequest) (*types.SponsoredPaymentTransactionResponse, error) {
	ctx, span := telemetry.Tracer().Start(ctx, "stellar.SponsoredPaymentTransaction")
	defer span.End()
	var resp *types.SponsoredPaymentTransactionResponse
	err := sourcelock.Hold(ctx, s.sourceAddress(), func(ctx context.Context) (err error) {
		resp, err = s.sponsoredPaymentTransaction(ctx, req)
		return err
	})
	telemetry.RecordError(span, err)
	return resp, err
}

// sponsoredPaymentTransaction is SponsoredPaymentTransaction without the span.
func (s *service) sponsoredPaymentTransaction(ctx context.Context, req types.SponsoredPaymentTransactionRequest) (*types.SponsoredPaymentTransactionResponse, error) {
	// 1. Validate request
	destination, err := keypair.ParseAddress(req.Destination)
	if err != nil {
		s.logger.ErrorContext(ctx, "SponsoredPaymentTransaction: invalid stellar address", slog.String("destination", req.Destination))
		return nil, types.ErrInvalidStellarAddress
	}

	if req.Amount <= 0 {
		s.logger.ErrorContext(ctx, "SponsoredPaymentTransaction: invalid transaction amount", slog.Int64("amount", req.Amount))
		return nil, types.ErrInvalidTransactionAmount
	}

	// 2. Validate destination has asset trustline
	destinationAccount, err := s.rpcClient.LoadAccount(ctx, destination.Address())
	if err != nil {
		s.logger.ErrorContext(ctx, "SponsoredPaymentTransaction: failed to load destination account", slog.String("destination", req.Destination))
		return nil, types.ErrFailedToLoadAccount
	}
	result, err := hasAssetTrustline(ctx, s.rpcClient, destinationAccount.GetAccountID(), req.AssetCode, req.AssetIssuer)
	if err != nil {
		s.logger.ErrorContext(ctx, "SponsoredPaymentTransaction: failed to validate destination trustline", slog.String("asset_code", req.AssetCode), slog.String("destination", req.Destination))
		return nil, types.ErrFailedToValidateTrustline
	}

	if !result {
		s.logger.InfoContext(ctx, "SponsoredPaymentTransaction: destination has no trustline", slog.String("destination", req.Destination), slog.String("asset_code", req.AssetCode))
		return nil, types.ErrMissingTrustline
	}

	// 3. Build sponsored payment transaction operations

	sponsorAccount, err := s.rpcClient.LoadAccount(ctx, s.treasury.Address())
	if err != nil {
		return nil, types.ErrFailedToLoadAccount
	}

	paymentAsset := txnbuild.CreditAsset{
		Code:   req.AssetCode,
		Issuer: req.AssetIssuer,
	}

	ops := []txnbuild.Operation{
		&txnbuild.BeginSponsoringFutureReserves{
			SponsoredID: req.Source,
		},
		&txnbuild.Payment{
			Destination:   destination.Address(),
			Amount:        strconv.FormatInt(req.Amount, 10),
			Asset:         paymentAsset,
			SourceAccount: req.Source,
		},
		&txnbuild.EndSponsoringFutureReserves{
			SourceAccount: req.Source,
		},
	}

	// 4. Build transaction
	tx, err := txnbuild.NewTransaction(
		txnbuild.TransactionParams{
			SourceAccount:        sponsorAccount,
			IncrementSequenceNum: true,
			BaseFee:              txnbuild.MinBaseFee,
			Preconditions: txnbuild.Preconditions{
				TimeBounds: txnbuild.NewTimeout(int64(types.TxValidity.Seconds())),
			},
			Operations: ops,
		},
	)
	if err != nil {
		s.logger.ErrorContext(ctx, "SponsoredPaymentTransaction: failed to build transaction", slog.Any("error", err))
		return nil, types.ErrFailedToBuildTransaction
	}

	// 5. Sign transaction
	tx, err = keys.SignTx(ctx, tx, s.networkPassphrase, s.treasury)
	if err != nil {
		s.logger.ErrorContext(ctx, "SponsoredPaymentTransaction: failed to sign transaction with sponsor key", slog.Any("error", err))
		return nil, types.ErrFailedToSignWithSponsorKey
	}

	// 6. Convert transaction to XDR format
	xdrTx, err := tx.Base64()
	if err != nil {
		s.logger.ErrorContext(ctx, "SponsoredPaymentTransaction: failed to convert transaction to XDR", slog.Any("error", err))
		return nil, types.ErrFailedToConvertTransaction
	}

	// 7. Submit to Stellar network
	txResponse, err := s.rpcClient.SendTransaction(ctx, protocol.SendTransactionRequest{
		Transaction: xdrTx,
	})
	if err != nil {
		s.logger.ErrorContext(ctx, "SponsoredPaymentTransaction: failed to submit transaction", slog.Any("error", err))
		return nil, types.ErrFailedToSubmitTransaction
	}

	s.logger.InfoContext(ctx, "SponsoredPaymentTransaction: transaction submission status: hash", slog.String("status", txResponse.Status), slog.String("hash", txResponse.Hash))

	switch txResponse.Status {
	case stellarcore.TXStatusError:
		return nil, rejectionError("SponsoredPaymentTransaction", txResponse)
	case stellarcore.TXStatusTryAgainLater:
		s.logger.InfoContext(ctx, "SponsoredPaymentTransaction: stellar-core is overloaded, try again later")
		return nil, types.ErrStellarCoreOverloaded
	case stellarcore.TXStatusDuplicate:
		s.logger.InfoContext(ctx, "SponsoredPaymentTransaction: duplicate transaction detected")
	case stellarcore.TXStatusPending:
		s.logger.InfoContext(ctx, "SponsoredPaymentTransaction: transaction pending")
	default:
		s.logger.InfoContext(ctx, "SponsoredPaymentTransaction: unknown submission status", slog.String("status", txResponse.Status))
	}

	txHash := txResponse.Hash
	s.logger.InfoContext(ctx, "transaction submitted, waiting for confirmation",
		slog.String("operation", "SponsoredPaymentTransaction"),
		slog.String("tx_hash", txHash),
	)

	pollCfg := rpc.DefaultPollConfig()
	pollCfg.Logger = s.logger
	txResult, err := rpc.PollTransaction(ctx, s.rpcClient, txHash, pollCfg)
	if err != nil {
		s.logger.ErrorContext(ctx, "transaction failed",
			slog.String("operation", "SponsoredPaymentTransaction"),
			slog.String("tx_hash", txHash),
			slog.String("error", err.Error()),
		)
		return nil, types.ErrTransactionFailed
	}

	if txResult.Status != protocol.TransactionStatusSuccess {
		s.logger.ErrorContext(ctx, "transaction not successful",
			slog.String("operation", "SponsoredPaymentTransaction"),
			slog.String("tx_hash", txHash),
			slog.String("status", txResult.Status),
		)
		return nil, types.ErrTransactionNotSuccessful
	}

	s.logger.InfoContext(ctx, "payment successful",
		slog.String("operation", "SponsoredPaymentTransaction"),
		slog.String("source", req.Source),
		slog.String("destination", req.Destination),
		slog.String("tx_hash", txHash),
		slog.Uint64("ledger", uint64(txResult.Ledger)),
	)

	return &types.SponsoredPaymentTransactionResponse{
		TxHash: txHash,
		Ledger: int64(txResult.Ledger),
		Status: txResult.Status,
	}, nil
}

// CheckUSDCTrustline checks if an external address has a trustline for our USDC asset.
func (s *service) CheckUSDCTrustline(ctx context.Context, address string) (bool, error) {
	destination, err := keypair.ParseAddress(address)
	if err != nil {
		s.logger.ErrorContext(ctx, "CheckUSDCTrustline: invalid address", slog.String("address", address))
		return false, types.ErrInvalidStellarAddress
	}

	destinationAccount, err := s.rpcClient.LoadAccount(ctx, destination.Address())
	if err != nil {
		s.logger.ErrorContext(ctx, "CheckUSDCTrustline: failed to load account", slog.String("address", address))
		return false, types.ErrFailedToLoadAccount
	}

	return hasAssetTrustline(ctx, s.rpcClient, destinationAccount.GetAccountID(), "USDC", s.usdcIssuer)
}

// AccountExists reports whether address is a created account on the network.
// A load failure is treated as "not present" (false, nil) so callers can
// attempt sponsored creation; genuine outages surface downstream when the
// create is attempted and also fails.
func (s *service) AccountExists(ctx context.Context, address string) (bool, error) {
	if _, err := keypair.ParseAddress(address); err != nil {
		return false, types.ErrInvalidStellarAddress
	}
	//nolint:nilerr // an account that does not load does not exist, which is
	// exactly what this reports. Surfacing the RPC error would make "absent"
	// indistinguishable from "unreachable" at every call site.
	if _, err := s.rpcClient.LoadAccount(ctx, address); err != nil {
		return false, nil
	}
	return true, nil
}

// SendUSDC sends USDC directly from the treasury wallet to a destination Stellar address.
func (s *service) SendUSDC(ctx context.Context, req types.SendUSDCRequest) (*types.SendUSDCResponse, error) {
	ctx, span := telemetry.Tracer().Start(ctx, "stellar.SendUSDC")
	defer span.End()
	var resp *types.SendUSDCResponse
	err := sourcelock.Hold(ctx, s.sourceAddress(), func(ctx context.Context) (err error) {
		resp, err = s.sendUSDC(ctx, req)
		return err
	})
	telemetry.RecordError(span, err)
	return resp, err
}

// sendUSDC is SendUSDC without the span.
func (s *service) sendUSDC(ctx context.Context, req types.SendUSDCRequest) (*types.SendUSDCResponse, error) {
	// 1. Validate request
	destination, err := keypair.ParseAddress(req.Destination)
	if err != nil {
		s.logger.ErrorContext(ctx, "SendUSDC: invalid destination address", slog.String("destination", req.Destination))
		return nil, types.ErrInvalidStellarAddress
	}

	if req.Amount <= 0 {
		return nil, types.ErrInvalidTransactionAmount
	}

	var memo txnbuild.Memo
	if req.Memo != "" {
		if memo, err = paymentMemo(req.Memo, req.MemoType); err != nil {
			s.logger.ErrorContext(ctx, "SendUSDC: invalid memo", slog.String("memo_type", req.MemoType), slog.String("error", err.Error()))
			return nil, err
		}
	}

	// 2. Validate destination has USDC trustline
	destinationAccount, err := s.rpcClient.LoadAccount(ctx, destination.Address())
	if err != nil {
		s.logger.ErrorContext(ctx, "SendUSDC: failed to load destination account", slog.String("destination", req.Destination))
		return nil, types.ErrFailedToLoadAccount
	}

	hasTrustline, err := hasAssetTrustline(ctx, s.rpcClient, destinationAccount.GetAccountID(), "USDC", s.usdcIssuer)
	if err != nil {
		return nil, types.ErrFailedToValidateTrustline
	}
	if !hasTrustline {
		return nil, types.ErrMissingTrustline
	}

	// 3. Build treasury payment transaction

	treasuryAccount, err := s.rpcClient.LoadAccount(ctx, s.treasury.Address())
	if err != nil {
		return nil, types.ErrFailedToLoadAccount
	}

	usdcAsset := txnbuild.CreditAsset{
		Code:   "USDC",
		Issuer: s.usdcIssuer,
	}

	// Convert stroops to string amount (divide by 10^7). Trailing zeros are
	// trimmed so the transfer reads "23.43" rather than "23.4300000" — some
	// anchors' automated reconciliation compares the rendered amount.
	amountStr := strings.TrimRight(strings.TrimRight(
		strconv.FormatFloat(float64(req.Amount)/10_000_000, 'f', 7, 64), "0"), ".")

	ops := []txnbuild.Operation{
		&txnbuild.Payment{
			Destination: destination.Address(),
			Amount:      amountStr,
			Asset:       usdcAsset,
		},
	}

	txParams := txnbuild.TransactionParams{
		SourceAccount:        treasuryAccount,
		IncrementSequenceNum: true,
		BaseFee:              txnbuild.MinBaseFee,
		Preconditions: txnbuild.Preconditions{
			TimeBounds: txnbuild.NewTimeout(int64(types.TxValidity.Seconds())),
		},
		Operations: ops,
		Memo:       memo,
	}

	tx, err := txnbuild.NewTransaction(txParams)
	if err != nil {
		s.logger.ErrorContext(ctx, "SendUSDC: failed to build transaction", slog.String("error", err.Error()))
		return nil, types.ErrFailedToBuildTransaction
	}

	// 4. Sign with treasury key
	tx, err = keys.SignTx(ctx, tx, s.networkPassphrase, s.treasury)
	if err != nil {
		s.logger.ErrorContext(ctx, "SendUSDC: failed to sign transaction", slog.String("error", err.Error()))
		return nil, types.ErrFailedToSignWithSponsorKey
	}

	if req.OnSigned != nil {
		txHash, err := tx.HashHex(s.networkPassphrase)
		if err != nil {
			return nil, classicErr("send_usdc").Code(pkgErrors.CodeBuildFailed).Wrapf(err, "could not hash the signed payment")
		}
		if err := req.OnSigned(ctx, txHash, time.Unix(tx.Timebounds().MaxTime, 0)); err != nil {
			return nil, classicErr("send_usdc").Code(pkgErrors.CodeStateWriteFailed).With(pkgErrors.AttrTxHash, txHash).
				Wrapf(err, "signed payment could not be recorded; not submitted")
		}
	}

	// 5. Convert to XDR and submit
	xdrTx, err := tx.Base64()
	if err != nil {
		return nil, types.ErrFailedToConvertTransaction
	}

	txResponse, err := s.rpcClient.SendTransaction(ctx, protocol.SendTransactionRequest{
		Transaction: xdrTx,
	})
	if err != nil {
		s.logger.ErrorContext(ctx, "SendUSDC: failed to submit transaction", slog.String("error", err.Error()))
		return nil, types.ErrFailedToSubmitTransaction
	}

	// 6. Handle submission status
	switch txResponse.Status {
	case stellarcore.TXStatusError:
		return nil, rejectionError("SendUSDC", txResponse)
	case stellarcore.TXStatusTryAgainLater:
		return nil, types.ErrStellarCoreOverloaded
	}

	txHash := txResponse.Hash
	s.logger.InfoContext(ctx, "SendUSDC: transaction submitted, waiting for confirmation",
		slog.String("tx_hash", txHash),
		slog.String("destination", req.Destination),
		slog.String("memo", req.Memo),
		slog.Int64("amount_stroops", req.Amount),
	)

	// 7. Poll for confirmation
	pollCfg := rpc.DefaultPollConfig()
	pollCfg.Logger = s.logger
	txResult, err := rpc.PollTransaction(ctx, s.rpcClient, txHash, pollCfg)
	if err != nil {
		// Preserve the underlying reason: callers must distinguish a
		// definitive on-ledger failure (nothing moved, safe to retry) from an
		// unknown outcome such as a poll timeout, where retrying risks a
		// duplicate payment.
		return nil, classicErr("submit").Code(pkgErrors.CodeSubmitFailed).
			With("cause", err.Error()).With(pkgErrors.AttrTxHash, txHash).
			Wrapf(types.ErrTransactionFailed, "transaction did not succeed on ledger")
	}

	if txResult.Status != protocol.TransactionStatusSuccess {
		s.logger.ErrorContext(ctx, "SendUSDC: transaction not successful",
			slog.String("tx_hash", txHash),
			slog.String("status", txResult.Status),
		)
		return nil, types.ErrTransactionNotSuccessful
	}

	s.logger.InfoContext(ctx, "SendUSDC: payment successful",
		slog.String("tx_hash", txHash),
		slog.String("destination", req.Destination),
		slog.String("memo", req.Memo),
		slog.Int64("amount_stroops", req.Amount),
		slog.Uint64("ledger", uint64(txResult.Ledger)),
	)

	return &types.SendUSDCResponse{
		TxHash: txHash,
		Ledger: int64(txResult.Ledger),
		Status: txResult.Status,
	}, nil
}

// hasAssetTrustline checks if an account has an established trustline for the provided asset
func hasAssetTrustline(ctx context.Context, client RPCClient, accountID string, assetCode string, assetIssuer string) (bool, error) {
	asset := txnbuild.CreditAsset{
		Code:   assetCode,
		Issuer: assetIssuer,
	}

	trustlineAsset, err := asset.MustToTrustLineAsset().ToXDR()
	if err != nil {
		return false, classicErr("check_trustline").Code(pkgErrors.CodeEncodeFailed).
			Wrapf(err, "could not convert the asset to XDR")
	}

	ledgerKey := xdr.LedgerKey{
		Type: xdr.LedgerEntryTypeTrustline,
		TrustLine: &xdr.LedgerKeyTrustLine{
			AccountId: xdr.MustAddress(accountID),
			Asset:     trustlineAsset,
		},
	}

	keyB64, err := xdr.MarshalBase64(ledgerKey)
	if err != nil {
		return false, classicErr("check_trustline").Code(pkgErrors.CodeEncodeFailed).
			Wrapf(err, "could not marshal the ledger key")
	}

	resp, err := client.GetLedgerEntries(ctx, protocol.GetLedgerEntriesRequest{
		Keys: []string{keyB64},
	})
	if err != nil {
		return false, classicErr("check_trustline").Code(pkgErrors.CodeTransportFailed).
			Wrapf(err, "could not read ledger entries")
	}

	if len(resp.Entries) == 0 {
		return false, nil
	}

	return true, nil
}

func paymentMemo(value, memoType string) (txnbuild.Memo, error) {
	errb := func() oops.OopsErrorBuilder {
		return classicErr("build_memo").Code(pkgErrors.CodeInvalidMemo).With("memo_type", memoType)
	}
	switch memoType {
	case "text":
		if len(value) > 28 {
			return nil, errb().With("memo_bytes", len(value)).Wrapf(types.ErrInvalidMemo, "text memo exceeds 28 bytes")
		}
		return txnbuild.MemoText(value), nil
	case "id":
		id, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return nil, errb().With("memo", value).Wrapf(types.ErrInvalidMemo, "id memo is not an unsigned 64-bit integer")
		}
		return txnbuild.MemoID(id), nil
	case "hash":
		raw, err := base64.StdEncoding.DecodeString(value)
		if err != nil || len(raw) != 32 {
			return nil, errb().Wrapf(types.ErrInvalidMemo, "hash memo is not 32 base64-encoded bytes")
		}
		var h txnbuild.MemoHash
		copy(h[:], raw)
		return h, nil
	default:
		return nil, errb().Wrapf(types.ErrInvalidMemo, "unsupported memo type")
	}
}
