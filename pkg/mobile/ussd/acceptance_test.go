package ussd

import (
	"strings"
	"testing"
	"time"
)

func TestAcceptanceFor(t *testing.T) {
	if _, ok := AcceptanceFor(&LoanRequest{}, "MV7Q2K9XA"); ok {
		t.Error("record built with no disclosure shown")
	}
	now := time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC)
	d := NewLoanDisclosure("en", "KES", 1000, 30, now, LoanTerms{MaxAPRBps: 3600})
	req := &LoanRequest{
		PhoneNumber: "+254700000000", NationalID: "12345678", FirstName: "Wanjiru",
		LocalAmount: 100000, LocalCurrency: "KES", DurationDays: 30,
		Language: "en", AcceptedAt: now, Disclosure: &d,
	}
	a, ok := AcceptanceFor(req, "MV7Q2K9XA")
	if !ok {
		t.Fatal("no record for a shown disclosure")
	}
	sealed, err := a.Seal()
	if err != nil {
		t.Fatal(err)
	}
	for _, personal := range []string{"254700000000", "12345678", "Wanjiru"} {
		if strings.Contains(string(sealed.Bytes), personal) {
			t.Errorf("record carries personal data %q: %s", personal, sealed.Bytes)
		}
	}
	if a.Template != d.Template || a.MaxRepaymentLocal != d.MaxRepaymentLocal || a.DueDate != "2027-01-10" {
		t.Errorf("record = %+v", a)
	}
}
