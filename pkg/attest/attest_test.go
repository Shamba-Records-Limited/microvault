package attest

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func sample() Acceptance {
	return NewAcceptance("MV7Q2K9XA", "Max APR 36%.\n1. Accept", "loan_terms/en/0123456789ab", "en",
		100000, "KES", 30, 103000,
		time.Date(2027, 1, 10, 15, 4, 0, 0, time.FixedZone("EAT", 3*3600)),
		time.Date(2026, 12, 11, 12, 30, 0, 0, time.FixedZone("EAT", 3*3600)))
}

// TestEncodeIsStable pins the exact bytes: a change here is a new record
// version, never a silent edit.
func TestEncodeIsStable(t *testing.T) {
	raw, err := sample().Encode()
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"version":"microvault-loan-acceptance-v1","loanReference":"MV7Q2K9XA",` +
		`"disclosureSha256":"` + "%s" + `","template":"loan_terms/en/0123456789ab","language":"en",` +
		`"principalLocal":100000,"currency":"KES","durationDays":30,"maxRepaymentLocal":103000,` +
		`"dueDate":"2027-01-10","acceptedAt":"2026-12-11T09:30:00Z"}`
	if got := string(raw); got != strings.Replace(want, "%s", sample().DisclosureSHA256, 1) {
		t.Errorf("Encode() =\n%s", got)
	}
	h1, _ := sample().SHA256()
	h2, _ := sample().SHA256()
	if h1 != h2 || len(h1) != 64 {
		t.Errorf("SHA256 not stable: %s %s", h1, h2)
	}
}

func TestDisclosureDigestChangesWithText(t *testing.T) {
	a := sample()
	b := NewAcceptance(a.LoanReference, "Max APR 37%.\n1. Accept", a.Template, a.Language,
		a.PrincipalLocal, a.Currency, a.DurationDays, a.MaxRepaymentLocal, time.Now(), time.Now())
	if a.DisclosureSHA256 == b.DisclosureSHA256 {
		t.Error("different disclosure text gave the same digest")
	}
}

func TestValidate(t *testing.T) {
	cases := map[string]func(*Acceptance){
		"version":       func(a *Acceptance) { a.Version = "v0" },
		"loan ref":      func(a *Acceptance) { a.LoanReference = " " },
		"digest":        func(a *Acceptance) { a.DisclosureSHA256 = "abc" },
		"upper digest":  func(a *Acceptance) { a.DisclosureSHA256 = strings.ToUpper(a.DisclosureSHA256) },
		"currency":      func(a *Acceptance) { a.Currency = "" },
		"principal":     func(a *Acceptance) { a.PrincipalLocal = 0 },
		"max below":     func(a *Acceptance) { a.MaxRepaymentLocal = a.PrincipalLocal - 1 },
		"due date":      func(a *Acceptance) { a.DueDate = "10/01/2027" },
		"accepted time": func(a *Acceptance) { a.AcceptedAt = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			a := sample()
			mutate(&a)
			if _, err := a.Encode(); !errors.Is(err, ErrInvalidAcceptance) {
				t.Errorf("err = %v, want ErrInvalidAcceptance", err)
			}
		})
	}
	if err := sample().Validate(); err != nil {
		t.Errorf("valid record rejected: %v", err)
	}
}
