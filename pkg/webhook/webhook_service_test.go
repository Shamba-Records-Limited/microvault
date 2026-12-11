package webhook

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/Shamba-Records-Limited/microvault/pkg/contracts"
	"github.com/Shamba-Records-Limited/microvault/pkg/logging"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/yellowcard"
)

type fakeDisb struct {
	statuses         []string
	notifiedComplete bool
	notifiedFailed   bool
	completion       *contracts.CompletionFinancials
	direct           bool
	directErr        error
	updateErr        error
}

func (f *fakeDisb) UpdateDisbursementStatus(_ context.Context, _, status string) error {
	if f.updateErr != nil {
		return f.updateErr
	}
	f.statuses = append(f.statuses, status)
	return nil
}

func (f *fakeDisb) NotifyDisbursementComplete(context.Context, string) error {
	f.notifiedComplete = true
	return nil
}

func (f *fakeDisb) RecordDisbursementCompletion(_ context.Context, _ string, fin contracts.CompletionFinancials) error {
	f.completion = &fin
	return nil
}

func (f *fakeDisb) NotifyDisbursementFailed(context.Context, string) error {
	f.notifiedFailed = true
	return nil
}
func (f *fakeDisb) RepayVault(context.Context, string) error                  { return nil }
func (f *fakeDisb) SetSettlementMethod(context.Context, string, string) error { return nil }
func (f *fakeDisb) IsDirectSettlement(context.Context, string) (bool, error) {
	return f.direct, f.directErr
}

func (f *fakeDisb) last() string {
	if len(f.statuses) == 0 {
		return ""
	}
	return f.statuses[len(f.statuses)-1]
}

type fakeAlerts struct {
	count int
	attrs []slog.Attr
}

func (f *fakeAlerts) AlertOps(ctx context.Context, _, _ string) error {
	f.count++
	f.attrs = logging.Attrs(ctx)
	return nil
}

func TestProcessYellowCardEvent_Table(t *testing.T) {
	cases := []struct {
		name         string
		event        string
		status       string
		direct       bool
		wantStatus   string // last status update ("" = none expected)
		wantComplete bool
		wantFailed   bool
		wantAlert    bool
	}{
		{"disbursement complete", yellowcard.EventDisbursementComplete, "", false, yellowcard.DisbursementComplete, true, false, false},
		{"payment complete", yellowcard.EventPaymentComplete, "", false, yellowcard.DisbursementComplete, true, false, false},
		{"disbursement failed (direct)", yellowcard.EventDisbursementFailed, "", true, yellowcard.DisbursementRefundPending, false, false, true},
		{"disbursement failed (fiat)", yellowcard.EventDisbursementFailed, "", false, yellowcard.DisbursementFailed, false, true, true},
		{"status complete", "", yellowcard.StatusComplete, false, yellowcard.DisbursementComplete, true, false, false},
		{"status failed (direct)", "", yellowcard.StatusFailed, true, yellowcard.DisbursementRefundPending, false, false, true},
		{"status failed (fiat)", "", yellowcard.StatusFailed, false, yellowcard.DisbursementFailed, false, true, true},
		{"status expired (fiat)", "", yellowcard.StatusExpired, false, yellowcard.DisbursementFailed, false, true, true},
		{"pending liquidity", "", yellowcard.StatusPendingLiquidity, false, "", false, false, true},
		{"pending refund", "", yellowcard.StatusPendingRefund, false, yellowcard.DisbursementRefundPending, false, false, false},
		{"refunded", "", yellowcard.StatusRefunded, false, yellowcard.DisbursementRefundReceived, false, false, false},
		{"refund failed", "", yellowcard.StatusRefundFailed, false, yellowcard.DisbursementFailed, false, false, true},
		{"processing", "", yellowcard.StatusProcessing, false, yellowcard.DisbursementProcessing, false, false, false},
		{"pending settlement", "", yellowcard.StatusPendingSettlement, false, yellowcard.DisbursementDirectSubmitted, false, false, false},
		{"pending confirmation", "", yellowcard.StatusPendingConfirmation, false, yellowcard.DisbursementDirectSubmitted, false, false, false},
		{"unknown status", "", "who-knows", false, "", false, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			disb := &fakeDisb{direct: c.direct}
			alerts := &fakeAlerts{}
			svc := NewService(disb, alerts, nil, nil)

			err := svc.ProcessYellowCardEvent(context.Background(), yellowcard.WebhookEvent{
				Event: c.event, Status: c.status, SequenceID: "seq-1", PaymentID: "pay-1",
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if disb.last() != c.wantStatus {
				t.Errorf("last status = %q, want %q", disb.last(), c.wantStatus)
			}
			if disb.notifiedComplete != c.wantComplete {
				t.Errorf("notifiedComplete = %v, want %v", disb.notifiedComplete, c.wantComplete)
			}
			if disb.notifiedFailed != c.wantFailed {
				t.Errorf("notifiedFailed = %v, want %v", disb.notifiedFailed, c.wantFailed)
			}
			if (alerts.count > 0) != c.wantAlert {
				t.Errorf("alert fired = %v, want %v", alerts.count > 0, c.wantAlert)
			}
		})
	}
}

type fakePayments struct {
	details *yellowcard.PaymentDetails
	err     error
}

func (f *fakePayments) LookupPayment(context.Context, string) (*yellowcard.PaymentDetails, error) {
	return f.details, f.err
}

func TestProcessComplete_RecordsFinancials(t *testing.T) {
	disb := &fakeDisb{}
	payments := &fakePayments{details: &yellowcard.PaymentDetails{
		ConvertedAmount:       5000,
		ServiceFeeAmountUSD:   1.5,
		ServiceFeeAmountLocal: 200,
		PartnerFeeAmountUSD:   0.5,
		PartnerFeeAmountLocal: 60,
	}}
	svc := NewService(disb, nil, nil, payments)

	if err := svc.ProcessYellowCardEvent(context.Background(), yellowcard.WebhookEvent{
		Event: yellowcard.EventPaymentComplete, SequenceID: "seq-1", PaymentID: "pay-1",
	}); err != nil {
		t.Fatal(err)
	}
	if disb.completion == nil {
		t.Fatal("completion financials not recorded")
	}
	if disb.completion.ConvertedAmountLocal != 5000 || disb.completion.ServiceFeeAmountLocal != 200 {
		t.Errorf("financials mapped wrong: %+v", *disb.completion)
	}
}

func TestFailedEvent_DirectLookupError(t *testing.T) {
	disb := &fakeDisb{directErr: errors.New("db down")}
	svc := NewService(disb, &fakeAlerts{}, nil, nil)
	err := svc.ProcessYellowCardEvent(context.Background(), yellowcard.WebhookEvent{
		Event: yellowcard.EventDisbursementFailed, SequenceID: "seq-1",
	})
	if err == nil {
		t.Error("expected error when IsDirectSettlement fails")
	}
}

func TestUpdateStatusError_Propagates(t *testing.T) {
	disb := &fakeDisb{updateErr: errors.New("write failed")}
	svc := NewService(disb, nil, nil, nil)
	err := svc.ProcessYellowCardEvent(context.Background(), yellowcard.WebhookEvent{
		Event: yellowcard.EventDisbursementComplete, SequenceID: "seq-1",
	})
	if err == nil {
		t.Error("expected UpdateDisbursementStatus error to propagate")
	}
}

func (f *fakeDisb) NotifyCashPickupReady(context.Context, string) error   { return nil }
func (f *fakeDisb) NotifyRefundReceived(context.Context, string) error    { return nil }
func (f *fakeDisb) RepayVaultAmount(context.Context, string, int64) error { return nil }
func (f *fakeDisb) LoanRefs(context.Context, string) (string, string, error) {
	return "loan-1", "REF-1", nil
}

// The webhook only knows the sequence ID; an alert it raises must still be
// attributable to the loan, or OpenObserve cannot group it per loan.
func TestAlert_CarriesTheLoanResolvedFromTheSequence(t *testing.T) {
	alerts := &fakeAlerts{}
	svc := NewService(&fakeDisb{}, alerts, nil, nil)

	err := svc.ProcessYellowCardEvent(context.Background(), yellowcard.WebhookEvent{
		Status: yellowcard.StatusPendingLiquidity, SequenceID: "seq-1", PaymentID: "pay-1",
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := map[string]string{}
	for _, a := range alerts.attrs {
		got[a.Key] = a.Value.String()
	}
	if got["loan_id"] != "loan-1" || got["loan_reference"] != "REF-1" {
		t.Errorf("alert context = %v, want loan_id=loan-1 loan_reference=REF-1", got)
	}
}
