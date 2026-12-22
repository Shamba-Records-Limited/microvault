//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Shamba-Records-Limited/microvault/pkg/models"
)

func pullRow(transID string, amount int64, loanID *string) *models.MpesaTransaction {
	via := models.MpesaConfirmViaPull
	msisdn := "254700000000"
	return &models.MpesaTransaction{
		TransID: transID, Source: models.MpesaSourcePull, Confirmed: true, ConfirmedVia: &via, BillRefNumber: "REAL",
		LoanID: loanID, AmountKes: amount, MsidnFull: &msisdn, TransTime: time.Now(), RawPayload: []byte(`{}`), Reversal: models.MpesaReversalNone,
	}
}

func TestUpsertFromPull_ReplacesWhatTheCallbackClaimed(t *testing.T) {
	repo, err := NewMpesaTransactionRepository(testDB)
	require.NoError(t, err)
	ctx := context.Background()
	id, claimed, paid := uuid.NewString()[:12], uuid.NewString(), uuid.NewString()

	forged := pullRow(id, 1_000_000, &claimed)
	forged.Source, forged.Confirmed, forged.ConfirmedVia, forged.BillRefNumber = models.MpesaSourceC2BConfirmation, false, nil, "FORGED"
	require.NoError(t, repo.Record(ctx, forged))
	require.NoError(t, repo.UpsertFromPull(ctx, pullRow(id, 1_000, &paid)))

	got, err := repo.GetByTransID(ctx, id)
	require.NoError(t, err)
	assert.True(t, got.Confirmed)
	assert.Equal(t, int64(1_000), got.AmountKes)
	assert.Equal(t, "REAL", got.BillRefNumber)
	assert.Equal(t, paid, *got.LoanID)
	assert.Equal(t, models.MpesaConfirmViaPull, *got.ConfirmedVia)
}

func TestUpsertFromPull_UnresolvedReferenceDropsTheClaimedLoan(t *testing.T) {
	repo, err := NewMpesaTransactionRepository(testDB)
	require.NoError(t, err)
	ctx := context.Background()
	id, claimed := uuid.NewString()[:12], uuid.NewString()

	forged := pullRow(id, 1_000, &claimed)
	forged.Source, forged.Confirmed, forged.ConfirmedVia = models.MpesaSourceC2BConfirmation, false, nil
	require.NoError(t, repo.Record(ctx, forged))
	require.NoError(t, repo.UpsertFromPull(ctx, pullRow(id, 1_000, nil)))

	got, err := repo.GetByTransID(ctx, id)
	require.NoError(t, err)
	assert.Nil(t, got.LoanID)
}

func TestUpsertFromPull_KeepsAnSTKConfirmation(t *testing.T) {
	repo, err := NewMpesaTransactionRepository(testDB)
	require.NoError(t, err)
	ctx := context.Background()
	id, loanID := uuid.NewString()[:12], uuid.NewString()

	stk := pullRow(id, 1_000, nil)
	stk.Source, stk.Confirmed, stk.ConfirmedVia, stk.BillRefNumber = models.MpesaSourceSTKCallback, false, nil, ""
	require.NoError(t, repo.Record(ctx, stk))
	require.NoError(t, repo.Confirm(ctx, id, models.MpesaConfirmViaSTKQuery, loanID))
	require.NoError(t, repo.UpsertFromPull(ctx, pullRow(id, 1_000, nil)))

	got, err := repo.GetByTransID(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, loanID, *got.LoanID)
	assert.Equal(t, models.MpesaConfirmViaSTKQuery, *got.ConfirmedVia)
}

func TestUpsertFromPull_LeavesACreditedRow(t *testing.T) {
	repo, err := NewMpesaTransactionRepository(testDB)
	require.NoError(t, err)
	ctx := context.Background()
	id, loanID := uuid.NewString()[:12], uuid.NewString()
	row := pullRow(id, 1_000, &loanID)
	require.NoError(t, repo.UpsertFromPull(ctx, row))
	require.NoError(t, repo.SetAppliedStroops(ctx, row.ID, 77))
	require.NoError(t, repo.UpsertFromPull(ctx, pullRow(id, 9_000, &loanID)))

	got, err := repo.GetByTransID(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, int64(1_000), got.AmountKes)
}

func TestConfirmFromPull_CorrectsARowConfirmedMeanwhile(t *testing.T) {
	repo, err := NewMpesaTransactionRepository(testDB)
	require.NoError(t, err)
	ctx := context.Background()
	id, loanID := uuid.NewString()[:12], uuid.NewString()
	row := pullRow(id, 1_000_000, nil)
	row.Confirmed, row.ConfirmedVia = false, nil
	require.NoError(t, repo.Record(ctx, row))

	other := testDB.Begin()
	require.NoError(t, other.Error)
	t.Cleanup(func() { other.Rollback() })
	otherRepo, err := NewMpesaTransactionRepository(other)
	require.NoError(t, err)
	require.NoError(t, otherRepo.Confirm(ctx, id, models.MpesaConfirmViaSTKQuery, loanID))

	done := make(chan error, 1)
	pull := &mpesaTransactionRepository{db: testDB}
	go func() { done <- pull.confirmFromPull(ctx, pullRow(id, 1_000, nil)) }()
	require.Eventually(t, func() bool {
		var waiting int64
		err := testDB.Raw("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&waiting).Error
		return err == nil && waiting > 0
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, other.Commit().Error)
	require.NoError(t, <-done)

	got, err := repo.GetByTransID(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, int64(1_000), got.AmountKes)
	assert.Equal(t, loanID, *got.LoanID)
	assert.Equal(t, models.MpesaConfirmViaSTKQuery, *got.ConfirmedVia)
}

func TestListUnappliedConfirmed_ResumesPastEarlierRows(t *testing.T) {
	repo, err := NewMpesaTransactionRepository(testDB)
	require.NoError(t, err)
	ctx := context.Background()
	loanID := uuid.NewString()
	at := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	var want []string
	for i, offset := range []time.Duration{0, 0, time.Second} {
		row := pullRow(uuid.NewString()[:12], int64(1_000+i), &loanID)
		row.TransTime = at.Add(offset)
		require.NoError(t, repo.UpsertFromPull(ctx, row))
		got, err := repo.GetByTransID(ctx, row.TransID)
		require.NoError(t, err)
		want = append(want, got.ID)
	}

	var seen []string
	var after *models.MpesaTransaction
	for range 1_000 {
		page, err := repo.ListUnappliedConfirmed(ctx, after, 2)
		require.NoError(t, err)
		for _, tx := range page {
			if tx.LoanID != nil && *tx.LoanID == loanID {
				seen = append(seen, tx.ID)
			}
		}
		if len(page) < 2 {
			break
		}
		after = page[len(page)-1]
	}
	assert.ElementsMatch(t, want, seen, "every row is read once across pages")
	assert.Len(t, seen, 3)
}
