package ussd

import (
	"context"
	"strings"
	"testing"
)

func feeOnMpesa(rail string, amountMinor int64, currency string) (int64, bool) {
	if rail != "mpesa" || currency != "KES" {
		return 0, false
	}
	return amountMinor * 15 / 1000, true
}

func TestRepayMobileMenu_ShowsTheTotalOnlyForARailWithAFee(t *testing.T) {
	svc := carrierSvc()
	svc.quotes["l1"].AmountLocalCents = 99_950
	h := newCarrierHarness(t, svc, "247247")
	h.promptFee = feeOnMpesa

	session := repaySession()
	if _, err := h.handleRepayLoan(context.Background(), session, "1"); err != nil {
		t.Fatalf("select: %v", err)
	}
	resp, err := h.showRepayMobileMenu(session, repayLoanChoice{ID: "l1", DisplayAmount: "KES 999.50"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resp, "M-PESA prompt: KES 1015.00 incl. fee") {
		t.Errorf("M-Pesa line should carry the whole-shilling payoff plus the fee:\n%s", resp)
	}
	if !strings.Contains(resp, "Airtel Money prompt\n") || strings.Count(resp, "incl. fee") != 1 {
		t.Errorf("a rail without a fee keeps its plain label:\n%s", resp)
	}
}

func TestRepayMobileMenu_NoEstimatorNoFee(t *testing.T) {
	svc := carrierSvc()
	h := newCarrierHarness(t, svc, "247247")
	session := repaySession()
	if _, err := h.handleRepayLoan(context.Background(), session, "1"); err != nil {
		t.Fatalf("select: %v", err)
	}
	resp, _ := h.showRepayMobileMenu(session, repayLoanChoice{ID: "l1", DisplayAmount: "KES 6450.00"})
	if strings.Contains(resp, "fee") {
		t.Errorf("operator rails show no fee:\n%s", resp)
	}
}

func TestPromptedMessage_NotesTheFee(t *testing.T) {
	withFee := promptedMessage("en", "repay_mpesa_sent", PromptedRepayment{AmountMinor: 101_500, Currency: "KES", FeeMinor: 1_500}, "KES 1000.00")
	if want := "An M-Pesa request for KES 1015.00 incl. fee was sent to your phone. Enter your PIN to pay."; withFee != want {
		t.Errorf("got %q, want %q", withFee, want)
	}
	plain := promptedMessage("en", "repay_mpesa_sent", PromptedRepayment{AmountMinor: 100_000, Currency: "KES"}, "KES 1000.00")
	if strings.Contains(plain, "fee") || !strings.Contains(plain, "KES 1000.00") {
		t.Errorf("a prompt without a fee reads as before: %q", plain)
	}
}
