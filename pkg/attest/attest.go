// Package attest is the port for signed records of what a borrower accepted.
//
// A record states the exact loan terms a borrower was shown and accepted,
// without personal data: a loan reference, a digest of the disclosure text and
// the figures it stated. The platform keeps the record bytes next to the loan.
// A provider signs and anchors only the record's SHA-256, so the borrower, a
// lender or a reviewer holding the record can later check it was not changed.
//
// Providers live in their own packages, are selected by name from
// configuration, and are off by default. A record never gates the loan: the
// caller records after the decision and treats a failure as non-fatal.
package attest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AcceptanceVersion names the record format. It changes whenever a field is
// added, removed or reinterpreted.
const AcceptanceVersion = "microvault-loan-acceptance-v1"

// Acceptance is the record of one borrower accepting one loan's terms. It
// holds no phone number, name, national ID or user ID. Field order is the
// encoding order, so the same values always produce the same bytes.
type Acceptance struct {
	Version string `json:"version"`
	// LoanReference is the loan's short reference (pkg/loanref).
	LoanReference string `json:"loanReference"`
	// DisclosureSHA256 is the hex SHA-256 of the disclosure text exactly as
	// shown on the handset, in UTF-8.
	DisclosureSHA256 string `json:"disclosureSha256"`
	// Template identifies the disclosure wording (ussd.DisclosureTemplate).
	Template string `json:"template"`
	Language string `json:"language"`
	// PrincipalLocal and MaxRepaymentLocal are in minor units of Currency.
	PrincipalLocal    int64  `json:"principalLocal"`
	Currency          string `json:"currency"`
	DurationDays      int    `json:"durationDays"`
	MaxRepaymentLocal int64  `json:"maxRepaymentLocal"`
	// DueDate is a calendar date, YYYY-MM-DD.
	DueDate string `json:"dueDate"`
	// AcceptedAt is when the PIN confirmed the loan, RFC 3339 in UTC, as
	// declared by the platform.
	AcceptedAt string `json:"acceptedAt"`
}

// NewAcceptance builds a record from the disclosure the borrower saw.
func NewAcceptance(loanReference, disclosureText, template, language string,
	principalLocal int64, currency string, durationDays int,
	maxRepaymentLocal int64, dueDate, acceptedAt time.Time,
) Acceptance {
	sum := sha256.Sum256([]byte(disclosureText))
	return Acceptance{
		Version:           AcceptanceVersion,
		LoanReference:     loanReference,
		DisclosureSHA256:  hex.EncodeToString(sum[:]),
		Template:          template,
		Language:          language,
		PrincipalLocal:    principalLocal,
		Currency:          currency,
		DurationDays:      durationDays,
		MaxRepaymentLocal: maxRepaymentLocal,
		DueDate:           dueDate.UTC().Format(time.DateOnly),
		AcceptedAt:        acceptedAt.UTC().Format(time.RFC3339),
	}
}

// ErrInvalidAcceptance reports a record that is missing what makes it
// checkable later. Callers test for it with errors.Is.
var ErrInvalidAcceptance = errors.New("attest: invalid acceptance record")

// Validate rejects a record that could not be checked later.
func (a Acceptance) Validate() error {
	switch {
	case a.Version != AcceptanceVersion:
		return fmt.Errorf("%w: version %q", ErrInvalidAcceptance, a.Version)
	case strings.TrimSpace(a.LoanReference) == "":
		return fmt.Errorf("%w: no loan reference", ErrInvalidAcceptance)
	case !isHexSHA256(a.DisclosureSHA256):
		return fmt.Errorf("%w: disclosure digest is not a SHA-256", ErrInvalidAcceptance)
	case a.Template == "" || a.Language == "" || a.Currency == "":
		return fmt.Errorf("%w: template, language and currency are required", ErrInvalidAcceptance)
	case a.PrincipalLocal <= 0 || a.DurationDays <= 0 || a.MaxRepaymentLocal < a.PrincipalLocal:
		return fmt.Errorf("%w: principal, duration or max repayment out of range", ErrInvalidAcceptance)
	}
	if _, err := time.Parse(time.DateOnly, a.DueDate); err != nil {
		return fmt.Errorf("%w: due date: %w", ErrInvalidAcceptance, err)
	}
	if _, err := time.Parse(time.RFC3339, a.AcceptedAt); err != nil {
		return fmt.Errorf("%w: accepted at: %w", ErrInvalidAcceptance, err)
	}
	return nil
}

// Encode returns the record bytes that get hashed and stored.
func (a Acceptance) Encode() ([]byte, error) {
	if err := a.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(a)
}

// SHA256 returns the hex SHA-256 of Encode: the value a provider anchors.
func (a Acceptance) SHA256() (string, error) {
	raw, err := a.Encode()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// Receipt is what a provider returns for one recorded acceptance. Record is
// what the platform stores next to the loan and can hand to the borrower or a
// lender; RecordSHA256 is what was signed and anchored.
type Receipt struct {
	Provider     string
	Record       []byte
	RecordSHA256 string
	// Signer is the public key that signed the record's hash.
	Signer string
	// Reference locates the anchored hash at the provider (for example an
	// IPFS CID), so anyone can look it up without asking the platform.
	Reference string
}

// Recorder signs and anchors an acceptance record.
//
// Implementations must send only the record's hash to any third party, never
// the record, and must not retry on their own: the caller decides.
type Recorder interface {
	RecordAcceptance(ctx context.Context, a Acceptance) (*Receipt, error)
}

func isHexSHA256(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}
