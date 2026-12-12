package loanrecord

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/samber/oops"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

const testRefKey = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

var eat = time.FixedZone("EAT", 3*3600)

func sampleAcceptance() Acceptance {
	a := NewAcceptance("MV7Q2K9XA", AcceptanceTerms{
		DisclosureText: "Max APR 36%.\n1. Accept", Template: "loan_terms/en/0123456789ab", Language: "en",
		PrincipalLocal: 100000, Currency: "KES", DurationDays: 30, MaxRepaymentLocal: 103000,
		DueDate:    time.Date(2027, 1, 10, 15, 4, 0, 0, eat),
		AcceptedAt: time.Date(2026, 12, 11, 12, 30, 0, 0, eat),
	})
	a.Nonce = "NONCENONCENONCENONCENONCE2"
	return a
}

func digester(t *testing.T) *RefDigester {
	t.Helper()
	d, err := NewRefDigester(testRefKey)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func samplePayment() Payment {
	return Payment{
		Rail:        "yellowcard",
		Amount:      Money{Local: 100000, Currency: "KES", USDCStroops: 77_500_000},
		PaymentRef:  "b8593670-ef8b-5f2c-b4b0-1f21317ddbd9",
		VaultTxHash: strings.Repeat("ab", 32),
		At:          time.Date(2026, 12, 11, 12, 31, 5, 900, eat),
	}
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	var oe oops.OopsError
	if !errors.As(err, &oe) || oe.Code() != code {
		t.Fatalf("err = %v, want code %s", err, code)
	}
}

// TestAcceptance_EncodingIsPinned fixes the exact bytes: a change here is a
// new record version, never a silent edit.
func TestAcceptance_EncodingIsPinned(t *testing.T) {
	a := sampleAcceptance()
	s, err := a.Seal()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"version":"microvault-loan-acceptance-v1","loanReference":"MV7Q2K9XA","seq":0,"prev":"",` +
		`"nonce":"NONCENONCENONCENONCENONCE2","disclosureSha256":"` + a.DisclosureSHA256 + `",` +
		`"template":"loan_terms/en/0123456789ab","language":"en","principalLocal":100000,"currency":"KES",` +
		`"durationDays":30,"maxRepaymentLocal":103000,"dueDate":"2027-01-10","acceptedAt":"2026-12-11T09:30:00Z"}`
	if string(s.Bytes) != want {
		t.Errorf("bytes =\n%s\nwant\n%s", s.Bytes, want)
	}
	sum := sha256.Sum256(s.Bytes)
	if s.Record.SHA256 != hex.EncodeToString(sum[:]) || s.Record.Tag != AcceptanceVersion || s.Seq != 0 {
		t.Errorf("sealed = %+v", s.Record)
	}
}

func TestNonce_DiffersPerRecord(t *testing.T) {
	a := NewAcceptance("MV7Q2K9XA", AcceptanceTerms{AcceptedAt: time.Now()})
	b := NewAcceptance("MV7Q2K9XA", AcceptanceTerms{AcceptedAt: time.Now()})
	if a.Nonce == b.Nonce || len(a.Nonce) < 16 {
		t.Errorf("nonces %q and %q", a.Nonce, b.Nonce)
	}
}

func TestChain_LinksEachRecordToTheOneBefore(t *testing.T) {
	d := digester(t)
	first, err := sampleAcceptance().Seal()
	if err != nil {
		t.Fatal(err)
	}
	disb, err := NewDisbursement("MV7Q2K9XA", After(first), samplePayment(), d)
	if err != nil {
		t.Fatal(err)
	}
	second, err := disb.Seal()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := NewRepayment("MV7Q2K9XA", After(second), samplePayment(), true, d)
	if err != nil {
		t.Fatal(err)
	}
	third, err := rep.Seal()
	if err != nil {
		t.Fatal(err)
	}
	if disb.Seq != 1 || disb.Prev != first.Record.SHA256 || rep.Seq != 2 || rep.Prev != second.Record.SHA256 {
		t.Errorf("chain broken: disb %d %s, rep %d %s", disb.Seq, disb.Prev, rep.Seq, rep.Prev)
	}
	if third.Record.Tag != RepaymentVersion || !strings.Contains(string(third.Bytes), `"settlesLoan":true`) {
		t.Errorf("repayment = %s", third.Bytes)
	}
	if disb.DisbursedAt != "2026-12-11T09:31:05Z" {
		t.Errorf("disbursedAt = %s, want UTC to the second", disb.DisbursedAt)
	}
}

func TestPaymentRecords_NeverCarryTheRawReference(t *testing.T) {
	d := digester(t)
	p := samplePayment()
	disb, err := NewDisbursement("MV7Q2K9XA", Link{}, p, d)
	if err != nil {
		t.Fatal(err)
	}
	s, err := disb.Seal()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(s.Bytes), p.PaymentRef) {
		t.Errorf("record carries the raw payment reference: %s", s.Bytes)
	}
	if disb.PaymentRefDigest != d.Digest("MV7Q2K9XA", p.PaymentRef) {
		t.Error("digest does not match the digester")
	}
}

func TestRefDigester(t *testing.T) {
	if _, err := NewRefDigester("abcd"); err == nil {
		t.Error("short key accepted")
	}
	if _, err := NewRefDigester(strings.Repeat("zz", 32)); err == nil {
		t.Error("non-hex key accepted")
	}
	d := digester(t)
	if d.Digest("MV1", "ref") == d.Digest("MV2", "ref") {
		t.Error("same reference digests the same on two loans")
	}
	other, err := NewRefDigester(testRefKey)
	if err != nil {
		t.Fatal(err)
	}
	if d.Digest("MV1", "ref") != other.Digest("MV1", "ref") {
		t.Error("digest is not stable for one key")
	}
	if d.Digest("MV1", "") != "" {
		t.Error("empty reference produced a digest")
	}
}

func TestPaymentRecords_NeedADigester(t *testing.T) {
	_, err := NewDisbursement("MV7Q2K9XA", Link{}, samplePayment(), nil)
	requireCode(t, err, pkgErrors.CodeMissingDependency)
	_, err = NewRepayment("MV7Q2K9XA", Link{}, samplePayment(), false, nil)
	requireCode(t, err, pkgErrors.CodeMissingDependency)
}

func TestAcceptance_Validate(t *testing.T) {
	cases := map[string]func(*Acceptance){
		"version":      func(a *Acceptance) { a.Version = "v0" },
		"loan ref":     func(a *Acceptance) { a.LoanReference = " " },
		"not first":    func(a *Acceptance) { a.Seq = 1; a.Prev = strings.Repeat("a", 64) },
		"no nonce":     func(a *Acceptance) { a.Nonce = "" },
		"digest":       func(a *Acceptance) { a.DisclosureSHA256 = "abc" },
		"upper digest": func(a *Acceptance) { a.DisclosureSHA256 = strings.ToUpper(a.DisclosureSHA256) },
		"currency":     func(a *Acceptance) { a.Currency = "kes" },
		"principal":    func(a *Acceptance) { a.PrincipalLocal = 0 },
		"max below":    func(a *Acceptance) { a.MaxRepaymentLocal = a.PrincipalLocal - 1 },
		"due date":     func(a *Acceptance) { a.DueDate = "10/01/2027" },
		"accepted at":  func(a *Acceptance) { a.AcceptedAt = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			a := sampleAcceptance()
			mutate(&a)
			_, err := a.Seal()
			requireCode(t, err, pkgErrors.CodeInvalidRecord)
		})
	}
}

func TestRepayment_LocalAmountIsOptionalAsAPair(t *testing.T) {
	p := samplePayment()
	p.Amount.Local, p.Amount.Currency = 0, ""
	r, err := NewRepayment("MV7Q2K9XA", Link{}, p, true, digester(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Seal(); err != nil {
		t.Errorf("repayment without a local amount rejected: %v", err)
	}
	r.Currency = "KES"
	_, err = r.Seal()
	requireCode(t, err, pkgErrors.CodeInvalidRecord)

	d, err := NewDisbursement("MV7Q2K9XA", Link{}, p, digester(t))
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Seal()
	requireCode(t, err, pkgErrors.CodeInvalidRecord)
}

func TestPayment_Validate(t *testing.T) {
	cases := map[string]func(*Repayment){
		"first with prev": func(r *Repayment) { r.Seq = 0; r.Prev = strings.Repeat("a", 64) },
		"later no prev":   func(r *Repayment) { r.Prev = "" },
		"negative seq":    func(r *Repayment) { r.Seq = -1 },
		"rail":            func(r *Repayment) { r.Rail = "M-Pesa" },
		"amount":          func(r *Repayment) { r.AmountLocal = 0 },
		"stroops":         func(r *Repayment) { r.AmountUSDCStroops = 0 },
		"currency":        func(r *Repayment) { r.Currency = "KSH1" },
		"digest":          func(r *Repayment) { r.PaymentRefDigest = "nope" },
		"tx hash":         func(r *Repayment) { r.VaultTxHash = "0xabc" },
		"paid at":         func(r *Repayment) { r.PaidAt = "yesterday" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r, err := NewRepayment("MV7Q2K9XA", Link{Seq: 2, Prev: strings.Repeat("b", 64)}, samplePayment(), false, digester(t))
			if err != nil {
				t.Fatal(err)
			}
			mutate(&r)
			_, err = r.Seal()
			requireCode(t, err, pkgErrors.CodeInvalidRecord)
		})
	}
}
