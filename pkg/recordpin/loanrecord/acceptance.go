package loanrecord

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/Shamba-Records-Limited/microvault/pkg/recordpin"
)

// Acceptance records the terms a borrower was shown and accepted. It is
// always the first record of its loan.
type Acceptance struct {
	Header
	// DisclosureSHA256 is the hex SHA-256 of the disclosure text exactly as
	// shown on the handset, in UTF-8.
	DisclosureSHA256 string `json:"disclosureSha256"`
	// Template identifies the disclosure wording.
	Template string `json:"template"`
	Language string `json:"language"`
	// PrincipalLocal and MaxRepaymentLocal are in minor units of Currency.
	PrincipalLocal    int64  `json:"principalLocal"`
	Currency          string `json:"currency"`
	DurationDays      int    `json:"durationDays"`
	MaxRepaymentLocal int64  `json:"maxRepaymentLocal"`
	// DueDate is a calendar date, YYYY-MM-DD.
	DueDate string `json:"dueDate"`
	// AcceptedAt is when the PIN confirmed the loan, by the platform's clock.
	AcceptedAt string `json:"acceptedAt"`
}

// AcceptanceTerms are the figures and wording the borrower accepted.
type AcceptanceTerms struct {
	DisclosureText    string
	Template          string
	Language          string
	PrincipalLocal    int64
	Currency          string
	DurationDays      int
	MaxRepaymentLocal int64
	DueDate           time.Time
	AcceptedAt        time.Time
}

// NewAcceptance builds the first record of a loan.
func NewAcceptance(loanReference string, t AcceptanceTerms) Acceptance {
	sum := sha256.Sum256([]byte(t.DisclosureText))
	return Acceptance{
		Header:            newHeader(AcceptanceVersion, loanReference, Link{}),
		DisclosureSHA256:  hex.EncodeToString(sum[:]),
		Template:          t.Template,
		Language:          t.Language,
		PrincipalLocal:    t.PrincipalLocal,
		Currency:          t.Currency,
		DurationDays:      t.DurationDays,
		MaxRepaymentLocal: t.MaxRepaymentLocal,
		DueDate:           t.DueDate.UTC().Format(time.DateOnly),
		AcceptedAt:        timestamp(t.AcceptedAt),
	}
}

// Validate rejects a record that could not be checked later.
func (a Acceptance) Validate() error {
	const v = AcceptanceVersion
	if err := a.validate(v); err != nil {
		return err
	}
	switch {
	case a.Seq != 0:
		return invalid(v, "an acceptance is always the first record")
	case !recordpin.IsSHA256(a.DisclosureSHA256):
		return invalid(v, "disclosure digest is not a SHA-256")
	case strings.TrimSpace(a.Template) == "" || strings.TrimSpace(a.Language) == "":
		return invalid(v, "template and language are required")
	case !currencyPattern.MatchString(a.Currency):
		return invalid(v, "currency %q is not ISO 4217", a.Currency)
	case a.PrincipalLocal <= 0 || a.DurationDays <= 0 || a.MaxRepaymentLocal < a.PrincipalLocal:
		return invalid(v, "principal, duration or max repayment out of range")
	}
	if _, err := time.Parse(time.DateOnly, a.DueDate); err != nil {
		return invalid(v, "due date is not YYYY-MM-DD")
	}
	return validateTimestamp(v, "acceptedAt", a.AcceptedAt)
}

// Seal validates and encodes the record.
func (a Acceptance) Seal() (Sealed, error) {
	if err := a.Validate(); err != nil {
		return Sealed{}, err
	}
	return seal(AcceptanceVersion, a.Seq, a)
}
