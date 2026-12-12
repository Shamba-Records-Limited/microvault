package loanrecord

import (
	"time"

	"github.com/samber/oops"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// Disbursement records the loan reaching the borrower.
type Disbursement struct {
	Header
	// Rail is the payout provider, e.g. "yellowcard".
	Rail string `json:"rail"`
	// AmountLocal is in minor units of Currency.
	AmountLocal       int64  `json:"amountLocal"`
	Currency          string `json:"currency"`
	AmountUSDCStroops int64  `json:"amountUsdcStroops"`
	// PaymentRefDigest is the keyed digest of the provider's payment reference.
	PaymentRefDigest string `json:"paymentRefDigest"`
	// VaultTxHash is the on-chain transaction that drew the loan.
	VaultTxHash string `json:"vaultTxHash"`
	DisbursedAt string `json:"disbursedAt"`
}

// Repayment records one repayment applied to the loan.
type Repayment struct {
	Header
	// Rail is the collection provider, e.g. "mpesa".
	Rail string `json:"rail"`
	// AmountLocal is in minor units of Currency. Both are empty when the rail
	// does not report the local amount; AmountUSDCStroops always applies.
	AmountLocal       int64  `json:"amountLocal"`
	Currency          string `json:"currency"`
	AmountUSDCStroops int64  `json:"amountUsdcStroops"`
	// PaymentRefDigest is the keyed digest of the provider's payment reference.
	PaymentRefDigest string `json:"paymentRefDigest"`
	// VaultTxHash is the on-chain transaction that repaid the vault.
	VaultTxHash string `json:"vaultTxHash"`
	// SettlesLoan is true when this repayment closed the loan.
	SettlesLoan bool   `json:"settlesLoan"`
	PaidAt      string `json:"paidAt"`
}

// Payment is a movement of money on a loan, before it becomes a record.
type Payment struct {
	Rail   string
	Amount Money
	// PaymentRef is the provider's raw reference; only its digest is recorded.
	PaymentRef  string
	VaultTxHash string
	At          time.Time
}

// NewDisbursement builds a disbursement record. d digests the payment
// reference and must not be nil.
func NewDisbursement(loanReference string, link Link, p Payment, d *RefDigester) (Disbursement, error) {
	if d == nil {
		return Disbursement{}, missingDigester(DisbursementVersion)
	}
	return Disbursement{
		Header:            newHeader(DisbursementVersion, loanReference, link),
		Rail:              p.Rail,
		AmountLocal:       p.Amount.Local,
		Currency:          p.Amount.Currency,
		AmountUSDCStroops: p.Amount.USDCStroops,
		PaymentRefDigest:  d.Digest(loanReference, p.PaymentRef),
		VaultTxHash:       p.VaultTxHash,
		DisbursedAt:       timestamp(p.At),
	}, nil
}

// NewRepayment builds a repayment record. d digests the payment reference
// and must not be nil.
func NewRepayment(loanReference string, link Link, p Payment, settlesLoan bool, d *RefDigester) (Repayment, error) {
	if d == nil {
		return Repayment{}, missingDigester(RepaymentVersion)
	}
	return Repayment{
		Header:            newHeader(RepaymentVersion, loanReference, link),
		Rail:              p.Rail,
		AmountLocal:       p.Amount.Local,
		Currency:          p.Amount.Currency,
		AmountUSDCStroops: p.Amount.USDCStroops,
		PaymentRefDigest:  d.Digest(loanReference, p.PaymentRef),
		VaultTxHash:       p.VaultTxHash,
		SettlesLoan:       settlesLoan,
		PaidAt:            timestamp(p.At),
	}, nil
}

// Validate rejects a record that could not be checked later.
func (r Disbursement) Validate() error {
	const v = DisbursementVersion
	return validatePayment(v, r.Header, r.Rail, Money{Local: r.AmountLocal, Currency: r.Currency, USDCStroops: r.AmountUSDCStroops},
		false, r.PaymentRefDigest, r.VaultTxHash, "disbursedAt", r.DisbursedAt)
}

// Seal validates and encodes the record.
func (r Disbursement) Seal() (Sealed, error) {
	if err := r.Validate(); err != nil {
		return Sealed{}, err
	}
	return seal(DisbursementVersion, r.Seq, r)
}

// Validate rejects a record that could not be checked later.
func (r Repayment) Validate() error {
	const v = RepaymentVersion
	return validatePayment(v, r.Header, r.Rail, Money{Local: r.AmountLocal, Currency: r.Currency, USDCStroops: r.AmountUSDCStroops},
		true, r.PaymentRefDigest, r.VaultTxHash, "paidAt", r.PaidAt)
}

// Seal validates and encodes the record.
func (r Repayment) Seal() (Sealed, error) {
	if err := r.Validate(); err != nil {
		return Sealed{}, err
	}
	return seal(RepaymentVersion, r.Seq, r)
}

func validatePayment(v string, h Header, rail string, m Money, localOptional bool, digest, txHash, atField, at string) error {
	for _, err := range []error{
		h.validate(v),
		validateRail(v, rail),
		m.validate(v, localOptional),
		validateDigest(v, digest),
		validateTxHash(v, "vaultTxHash", txHash),
		validateTimestamp(v, atField, at),
	} {
		if err != nil {
			return err
		}
	}
	return nil
}

func missingDigester(version string) error {
	return oops.In(pkgErrors.DomainRecordPinning).With("record_version", version).
		Code(pkgErrors.CodeMissingDependency).Errorf("a payment record needs a reference digester")
}
