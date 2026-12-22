package adapters

import (
	"context"
	"log/slog"

	"github.com/Shamba-Records-Limited/microvault/pkg/payment/offramp"
	"github.com/Shamba-Records-Limited/microvault/pkg/stellar/types"

	"github.com/samber/oops"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// StellarSendUSDC is the subset of the Stellar service needed for treasury USDC transfers.
type StellarSendUSDC interface {
	// SendUSDC sends USDC from the treasury wallet to the destination specified in the request.
	SendUSDC(ctx context.Context, req types.SendUSDCRequest) (*types.SendUSDCResponse, error)
	// CheckUSDCTrustline checks if an address has a trustline for our USDC asset.
	CheckUSDCTrustline(ctx context.Context, address string) (bool, error)
}

// StellarTreasuryTransfer adapts the Stellar service's SendUSDC method
// to the TreasuryTransfer interface used by the OffRamp adapter.
type StellarTreasuryTransfer struct {
	stellar StellarSendUSDC
	logger  *slog.Logger
}

// NewStellarTreasuryTransfer creates a new TreasuryTransfer backed by the Stellar service.
func NewStellarTreasuryTransfer(stellar StellarSendUSDC, logger *slog.Logger) *StellarTreasuryTransfer {
	if logger == nil {
		logger = slog.Default()
	}
	return &StellarTreasuryTransfer{
		stellar: stellar,
		logger:  logger.With("component", "treasury_transfer"),
	}
}

var _ offramp.TreasuryTransfer = (*StellarTreasuryTransfer)(nil)

// SendUSDC sends USDC from the treasury wallet to a destination address.
func (t *StellarTreasuryTransfer) SendUSDC(ctx context.Context, destination string, memo offramp.Memo, amount int64) (string, error) {
	return t.SendUSDCSigned(ctx, destination, memo, amount, nil)
}

// SendUSDCSigned is SendUSDC with onSigned run between signing and
// submission.
func (t *StellarTreasuryTransfer) SendUSDCSigned(ctx context.Context, destination string, memo offramp.Memo, amount int64, onSigned types.SignedHook) (string, error) {
	t.logger.InfoContext(ctx, "initiating treasury USDC transfer",
		"destination", destination,
		"memo", memo.Value,
		"memo_type", memo.Type,
		"amount_stroops", amount,
		"amount_usdc", float64(amount)/1e7,
	)

	resp, err := t.stellar.SendUSDC(ctx, types.SendUSDCRequest{
		Destination: destination,
		Memo:        memo.Value,
		MemoType:    string(memo.Type),
		Amount:      amount,
		OnSigned:    onSigned,
	})
	if err != nil {
		return "", oops.In(pkgErrors.DomainStellarClassic).Tags("treasury").
			With(pkgErrors.AttrOperation, "transfer_usdc").
			With("destination", destination).With("memo", memo.Value).With("memo_type", memo.Type).With(pkgErrors.AttrAmountStroops, amount).
			Code(pkgErrors.CodeSubmitFailed).
			Wrapf(err, "treasury USDC transfer failed")
	}

	t.logger.InfoContext(ctx, "treasury USDC transfer succeeded",
		"tx_hash", resp.TxHash,
		"ledger", resp.Ledger,
		"status", resp.Status,
		"destination", destination,
		"memo", memo.Value,
		"memo_type", memo.Type,
		"amount_stroops", amount,
		"amount_usdc", float64(amount)/1e7,
	)
	return resp.TxHash, nil
}

// CheckUSDCTrustline checks if an external address has a trustline for our USDC asset.
func (t *StellarTreasuryTransfer) CheckUSDCTrustline(ctx context.Context, address string) (bool, error) {
	return t.stellar.CheckUSDCTrustline(ctx, address)
}
