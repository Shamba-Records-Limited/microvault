package ussd

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// carrierLoanSvc adds the provider-pinned prompt surface to the repay fake,
// modelling a builder with both rails configured.
type carrierLoanSvc struct {
	promptingLoanSvc
	via      []string
	viaLoans []string
	viaErr   error
}

func (s *carrierLoanSvc) PromptRepaymentVia(_ context.Context, loanID, _, providerID string) (PromptedRepayment, error) {
	if s.viaErr != nil {
		return PromptedRepayment{}, s.viaErr
	}
	s.via = append(s.via, providerID)
	s.viaLoans = append(s.viaLoans, loanID)
	return PromptedRepayment{}, nil
}

// newCarrierHarness enables both prompt rails.
func newCarrierHarness(t *testing.T, svc *carrierLoanSvc, paybill string) *USSDHandler {
	t.Helper()
	h := newPromptHarness(t, &svc.promptingLoanSvc, paybill)
	h.carrierPrompter = svc
	h.airtelPromptOn = true
	return h
}

func carrierSvc() *carrierLoanSvc {
	svc := &carrierLoanSvc{}
	svc.loans = []any{loanRow("l1", "LN-1", "disbursed")}
	svc.quotes = map[string]*RepaymentQuote{
		"l1": {AmountUSDCStroops: aboveFloor, AmountLocalCents: 645000, LocalCurrency: "KES"},
	}
	return svc
}

// With no network reported and no recognisable prefix, both prompt rails are
// offered by name and the borrower picks.
func TestRepayRails_OffersBothCarriersByName(t *testing.T) {
	svc := carrierSvc()
	h := newCarrierHarness(t, svc, "247247")

	rails := h.mobileRepayRails(&Session{Data: map[string]any{}})

	keys := make([]string, 0, len(rails))
	for _, r := range rails {
		keys = append(keys, r.key)
	}
	want := []string{"mpesa", "airtel", "paybill"}
	if len(keys) != len(want) {
		t.Fatalf("rails = %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("rails = %v, want %v", keys, want)
		}
	}
}

// A builder with only M-Pesa configured must not show an Airtel option the
// registry cannot resolve.
func TestRepayRails_WithholdsAirtelWhenUnconfigured(t *testing.T) {
	svc := &promptingLoanSvc{}
	svc.loans = []any{loanRow("l1", "LN-1", "disbursed")}
	h := newPromptHarness(t, svc, "247247")

	for _, rail := range h.mobileRepayRails(&Session{Data: map[string]any{}}) {
		if rail.key == "airtel" {
			t.Fatal("the airtel rail was offered with no carrier prompter wired")
		}
	}
}

// An open repayment on any rail empties the list: the open one must settle or
// lapse before another is offered.
func TestRepayRails_OpenRepaymentWithholdsBoth(t *testing.T) {
	svc := carrierSvc()
	h := newCarrierHarness(t, svc, "247247")

	session := &Session{Data: map[string]any{"repay_mpesa_status": "initiated"}}
	if rails := h.mobileRepayRails(session); len(rails) != 0 {
		t.Fatalf("rails = %v, want none while a repayment is open", rails)
	}
}

func TestStartAirtelRepayment_PinsTheProvider(t *testing.T) {
	svc := carrierSvc()
	h := newCarrierHarness(t, svc, "247247")
	session := repaySession()

	resp, err := h.startAirtelRepayment(context.Background(), session, repayLoanChoice{
		ID: "l1", Reference: "LN-1", DisplayAmount: "KES 6,450",
	})
	if err != nil {
		t.Fatalf("startAirtelRepayment: %v", err)
	}

	if len(svc.via) != 1 || svc.via[0] != "airtel" {
		t.Fatalf("pinned provider = %v, want [airtel]", svc.via)
	}
	if len(svc.viaLoans) != 1 || svc.viaLoans[0] != "l1" {
		t.Fatalf("prompted loans = %v", svc.viaLoans)
	}
	if len(svc.prompted) != 0 {
		t.Fatal("the airtel rail must not fall through to the unpinned M-Pesa prompt")
	}
	if !strings.Contains(resp, "Airtel Money") {
		t.Fatalf("response does not name the rail: %q", resp)
	}

	// The session records which rail is in flight, so a borrower coming
	// straight back is told about the right one.
	if session.Data["repay_provider"] != "airtel" {
		t.Fatalf("repay_provider = %v, want airtel", session.Data["repay_provider"])
	}
	if session.Data["repay_mpesa_status"] != "initiated" {
		t.Fatalf("repay status = %v, want initiated", session.Data["repay_mpesa_status"])
	}
}

// A refused push must not leave the session claiming a repayment is open, or
// the borrower is locked out of every rail until it lapses.
func TestStartAirtelRepayment_RefusalLeavesNothingInFlight(t *testing.T) {
	svc := carrierSvc()
	svc.viaErr = errors.New("airtel declined")
	h := newCarrierHarness(t, svc, "247247")
	session := repaySession()

	if _, err := h.startAirtelRepayment(context.Background(), session, repayLoanChoice{
		ID: "l1", Reference: "LN-1", DisplayAmount: "KES 6,450",
	}); err != nil {
		t.Fatalf("startAirtelRepayment: %v", err)
	}

	if _, present := session.Data["repay_provider"]; present {
		t.Fatal("a refused push marked the session as in flight")
	}
}

func TestStartAirtelRepayment_NoPrompterIsAnError(t *testing.T) {
	svc := carrierSvc()
	h := newCarrierHarness(t, svc, "247247")
	h.carrierPrompter = nil

	resp, err := h.startAirtelRepayment(context.Background(), repaySession(), repayLoanChoice{ID: "l1"})
	if err != nil {
		t.Fatalf("startAirtelRepayment: %v", err)
	}
	if strings.Contains(resp, "Airtel Money request") {
		t.Fatalf("an unwired rail reported success: %q", resp)
	}
}

// Every string the repay rails render must survive GSM-7, or the screen is
// mangled on a real handset.
func TestRepayRailStrings_AreGSM7(t *testing.T) {
	keys := []string{
		"repay_rail_mpesa", "repay_rail_airtel", "repay_mobile_paybill",
		"repay_mpesa_sent", "repay_airtel_sent", "repay_mpesa_inflight",
		"repay_rail_with_fee", "repay_mpesa_sent_fee", "repay_airtel_sent_fee",
	}
	for _, lang := range []string{"en", "sw", "fr"} {
		for _, k := range keys {
			msg := GetLocalizedMessage(lang, k)
			if msg == "" {
				t.Errorf("%s %s: missing translation", lang, k)
				continue
			}
			for _, r := range msg {
				if r > 0x7F && !strings.ContainsRune("àäöñüèéùìòÇØøÅåÆæßÉÄÖÑÜ§¿¡£$¥¤…", r) {
					t.Errorf("%s %s: %q may not survive the USSD display:\n%s", lang, k, r, msg)
				}
			}
		}
	}
}

func railKeys(rails []repayRail) []string {
	keys := make([]string, 0, len(rails))
	for _, r := range rails {
		keys = append(keys, r.key)
	}
	return keys
}

func TestRepayRails_RoutesByReportedNetwork(t *testing.T) {
	h := newCarrierHarness(t, carrierSvc(), "247247")
	cases := map[string]struct {
		networkCode string
		phone       string
		want        []string
	}{
		"safaricom sim gets only the mpesa prompt":            {"63902", "254733000111", []string{"mpesa", "paybill"}},
		"airtel sim gets only the airtel prompt":              {"63903", "254722000111", []string{"airtel", "paybill"}},
		"telkom sim gets no prompt":                           {"63907", "254772000111", []string{"paybill"}},
		"equitel sim gets no prompt":                          {"63999", "254764000111", []string{"paybill"}},
		"no network code: airtel prefix is listed first":      {"", "254733000111", []string{"airtel", "mpesa", "paybill"}},
		"no network code: safaricom prefix keeps mpesa first": {"", "254722000111", []string{"mpesa", "airtel", "paybill"}},
		"sandbox code falls back to the prefix":               {"99999", "254733000111", []string{"airtel", "mpesa", "paybill"}},
		"foreign network code falls back to the prefix":       {"64101", "254722000111", []string{"mpesa", "airtel", "paybill"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			session := &Session{Data: map[string]any{}, NetworkCode: tc.networkCode, PhoneNumber: tc.phone}
			got := railKeys(h.mobileRepayRails(session))
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("rails = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRepayRails_ReportedAirtelWithRailOffShowsPaybillOnly(t *testing.T) {
	h := newCarrierHarness(t, carrierSvc(), "247247")
	h.carrierPrompter = nil

	got := railKeys(h.mobileRepayRails(&Session{Data: map[string]any{}, NetworkCode: "63903", PhoneNumber: "254733000111"}))

	if strings.Join(got, ",") != "paybill" {
		t.Fatalf("rails = %v, want only paybill", got)
	}
}

// Without a paybill (Daraja not configured) a prompt rail still offers
// mobile money, with no paybill line.
func TestRepayRails_PromptOnlyWithoutPaybill(t *testing.T) {
	svc := &promptingLoanSvc{}
	svc.loans = []any{loanRow("l1", "LN-1", "disbursed")}
	h := newPromptHarness(t, svc, "")

	if got := railKeys(h.repayRails(&Session{Data: map[string]any{}}, repayLoanChoice{})); strings.Join(got, ",") != "mobile" {
		t.Fatalf("rails = %v, want mobile", got)
	}
	if got := railKeys(h.mobileRepayRails(&Session{Data: map[string]any{}})); strings.Join(got, ",") != "mpesa" {
		t.Fatalf("mobile rails = %v, want only mpesa", got)
	}
}

// With no paybill and no prompt the borrower's network can take, the mobile
// menu ends rather than rendering an empty list.
func TestRepayMobileMenu_NothingOfferedEnds(t *testing.T) {
	svc := &promptingLoanSvc{}
	svc.loans = []any{loanRow("l1", "LN-1", "disbursed")}
	h := newPromptHarness(t, svc, "")

	session := &Session{Data: map[string]any{}, NetworkCode: "63903", PhoneNumber: "254733000111"}
	resp, err := h.showRepayMobileMenu(session, repayLoanChoice{ID: "l1", DisplayAmount: "KES 100.00"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resp, "END ") {
		t.Fatalf("resp = %q, want END", resp)
	}
}

// With neither a paybill nor a prompt rail, mobile money is not offered.
func TestRepayRails_NoMobileWithoutPaybillOrPrompt(t *testing.T) {
	h := newRepayHarness(t, &repayLoanSvc{}, "")
	for _, r := range h.repayRails(&Session{Data: map[string]any{}}, repayLoanChoice{}) {
		if r.key == "mobile" {
			t.Fatal("mobile money was offered with no way to pay")
		}
	}
}
