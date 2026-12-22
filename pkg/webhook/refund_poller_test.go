package webhook

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/Shamba-Records-Limited/microvault/pkg/payment/offramp"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/yellowcard"
)

type fakeRefunds struct {
	pending   []RefundPendingRecord
	denied    bool
	claimErr  error
	claims    []string
	recorded  []string
	recordErr error
}

func (f *fakeRefunds) GetRefundPendingDisbursements(context.Context) ([]RefundPendingRecord, error) {
	return f.pending, nil
}

func (f *fakeRefunds) ClaimFiatRetry(_ context.Context, _, _, retry string) (bool, error) {
	if f.claimErr != nil || f.denied {
		return false, f.claimErr
	}
	f.claims = append(f.claims, retry)
	f.pending = nil
	return true, nil
}

func (f *fakeRefunds) RecordFiatRetry(_ context.Context, _, paymentID string) error {
	f.recorded = append(f.recorded, paymentID)
	return f.recordErr
}

type fakeOffRamp struct {
	offramp.Provider
	refunds *fakeRefunds
	err     error
	reqs    []offramp.Request
	claimed bool
}

func (f *fakeOffRamp) Initiate(_ context.Context, req offramp.Request) (*offramp.Result, error) {
	f.reqs = append(f.reqs, req)
	f.claimed = len(f.refunds.claims) == 1
	if f.err != nil {
		return nil, f.err
	}
	return &offramp.Result{RequestID: "pay-2"}, nil
}

func refundPoller(disb *fakeDisb, status string) (*RefundPoller, *fakeRefunds, *fakeOffRamp, *fakeAlerts) {
	refunds := &fakeRefunds{pending: []RefundPendingRecord{{SequenceID: "seq-1", PaymentID: "pay-1", LoanID: "loan-1"}}}
	ramp, alerts := &fakeOffRamp{refunds: refunds}, &fakeAlerts{}
	payments := &fakePayments{details: &yellowcard.PaymentDetails{Status: status}}
	return NewRefundPoller(payments, ramp, refunds, disb, alerts, nil, DefaultRefundPollerConfig()), refunds, ramp, alerts
}

func TestRefundPoller_RefundedDirectPayoutIsRetriedOnceWithTheLoanOpen(t *testing.T) {
	disb := &fakeDisb{direct: true}
	p, refunds, ramp, alerts := refundPoller(disb, yellowcard.StatusRefunded)

	p.poll(context.Background())
	p.poll(context.Background())

	if assert.Len(t, ramp.reqs, 1) {
		assert.Equal(t, "seq-1_fiat", ramp.reqs[0].IdempotencyKey)
	}
	assert.True(t, ramp.claimed, "the loan must point at the retry before it is submitted")
	assert.Equal(t, []string{"seq-1_fiat"}, refunds.claims)
	assert.Equal(t, []string{"pay-2"}, refunds.recorded)
	assert.Empty(t, disb.statuses, "the loan stays open until the retry has an outcome")
	assert.Zero(t, disb.repays)
	assert.Zero(t, alerts.count)
}

func TestRefundPoller_FailedRetryClosesTheLoanAndRepaysTheVault(t *testing.T) {
	disb := &fakeDisb{direct: true}
	p, _, ramp, alerts := refundPoller(disb, yellowcard.StatusRefunded)
	ramp.err = assert.AnError

	p.poll(context.Background())

	assert.Equal(t, []string{yellowcard.DisbursementFailed}, disb.statuses)
	assert.Equal(t, 1, disb.repays)
	assert.True(t, disb.notifiedFailed)
	assert.Equal(t, 1, alerts.count)
}

func TestRefundPoller_RefundedFiatPayoutIsNotRetried(t *testing.T) {
	disb := &fakeDisb{}
	p, _, ramp, alerts := refundPoller(disb, yellowcard.StatusRefunded)

	p.poll(context.Background())

	assert.Empty(t, ramp.reqs)
	assert.Equal(t, []string{yellowcard.DisbursementFailed}, disb.statuses)
	assert.Equal(t, 1, disb.repays)
	assert.Equal(t, 1, alerts.count)
}

func TestRefundPoller_WithoutAClaimNothingIsPaid(t *testing.T) {
	for name, set := range map[string]func(*fakeRefunds){
		"loan moved on": func(f *fakeRefunds) { f.denied = true },
		"write failed":  func(f *fakeRefunds) { f.claimErr = assert.AnError },
	} {
		t.Run(name, func(t *testing.T) {
			disb := &fakeDisb{direct: true}
			p, refunds, ramp, _ := refundPoller(disb, yellowcard.StatusRefunded)
			set(refunds)
			p.poll(context.Background())
			assert.Empty(t, ramp.reqs)
			assert.Empty(t, disb.statuses)
		})
	}
}

func TestRefundPoller_UnsavedPaymentIDAlerts(t *testing.T) {
	disb := &fakeDisb{direct: true}
	p, refunds, _, alerts := refundPoller(disb, yellowcard.StatusRefunded)
	refunds.recordErr = assert.AnError
	p.poll(context.Background())
	assert.Equal(t, 1, alerts.count)
	assert.Empty(t, disb.statuses)
}
