package classic

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"
	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Shamba-Records-Limited/microvault/pkg/keys/keystest"
	stellartesting "github.com/Shamba-Records-Limited/microvault/pkg/stellar/testing"
	"github.com/Shamba-Records-Limited/microvault/pkg/stellar/types"
)

// Verify MockRPCClient implements RPCClient interface
var _ RPCClient = (*stellartesting.MockRPCClient)(nil)

// ============================================================================
// Test Setup
// ============================================================================

const testUSDCIssuer = "GBBD47IF6LWK7P7MDEVSCWR7DPUWV3NY3DTQEVFL4NAT4AQH3ZLLFLA5"

func newTestService(mockClient *stellartesting.MockRPCClient) Service {
	keys := stellartesting.NewTestKeys()
	return NewServiceWithClient(
		mockClient,
		stellartesting.TestNetworkPassphrase,
		keystest.Signer(keys.TreasurySecret),
		testUSDCIssuer,
	)
}

// ============================================================================
// CreateSponsoredAccount Tests
// ============================================================================

func TestCreateSponsoredAccount(t *testing.T) {
	keys := stellartesting.NewTestKeys()
	childKP := keypair.MustParseFull(keys.UserSecret)

	tests := []struct {
		name        string
		req         types.CreateAccountRequest
		setupMock   func(*stellartesting.MockRPCClient)
		wantErr     bool
		errContains string
	}{
		{
			name: "successful account creation without multisig",
			req: types.CreateAccountRequest{
				ChildKeypair:    childKP,
				StartingBalance: "0",
				EnableMultiSig:  false,
			},
			setupMock: func(m *stellartesting.MockRPCClient) {
				m.SendTransactionFunc = func(ctx context.Context, req protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error) {
					return stellartesting.NewSendTransactionResponse().
						WithHash("create_account_tx_hash").
						WithStatus("PENDING").
						Build(), nil
				}
				m.GetTransactionFunc = func(ctx context.Context, req protocol.GetTransactionRequest) (protocol.GetTransactionResponse, error) {
					return stellartesting.NewGetTransactionResponse().
						WithStatus(protocol.TransactionStatusSuccess).
						WithLedger(12345).
						Build(), nil
				}
			},
			wantErr: false,
		},
		{
			name: "successful account creation with multisig",
			req: types.CreateAccountRequest{
				ChildKeypair:    childKP,
				StartingBalance: "0",
				EnableMultiSig:  true,
				MultiSigConfig: &types.MultiSigConfig{
					TreasurySigner: keys.TreasuryPublic,
					TreasuryWeight: 1,
					ChildWeight:    0,
					LowThreshold:   1,
					MedThreshold:   1,
					HighThreshold:  1,
				},
			},
			setupMock: func(m *stellartesting.MockRPCClient) {
				m.SendTransactionFunc = func(ctx context.Context, req protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error) {
					return stellartesting.NewSendTransactionResponse().
						WithHash("create_multisig_account_tx_hash").
						Build(), nil
				}
				m.GetTransactionFunc = func(ctx context.Context, req protocol.GetTransactionRequest) (protocol.GetTransactionResponse, error) {
					return stellartesting.NewGetTransactionResponse().
						WithStatus(protocol.TransactionStatusSuccess).
						Build(), nil
				}
			},
			wantErr: false,
		},
		{
			name: "failed to load sponsor account",
			req: types.CreateAccountRequest{
				ChildKeypair:    childKP,
				StartingBalance: "0",
			},
			setupMock: func(m *stellartesting.MockRPCClient) {
				m.LoadAccountFunc = func(ctx context.Context, address string) (txnbuild.Account, error) {
					return nil, assert.AnError
				}
			},
			wantErr: true,
		},
		{
			name: "transaction rejected",
			req: types.CreateAccountRequest{
				ChildKeypair:    childKP,
				StartingBalance: "0",
			},
			setupMock: func(m *stellartesting.MockRPCClient) {
				m.SendTransactionFunc = func(ctx context.Context, req protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error) {
					return protocol.SendTransactionResponse{
						Status: "ERROR",
					}, nil
				}
			},
			wantErr: true,
		},
		{
			name: "transaction failed on ledger",
			req: types.CreateAccountRequest{
				ChildKeypair:    childKP,
				StartingBalance: "0",
			},
			setupMock: func(m *stellartesting.MockRPCClient) {
				m.SendTransactionFunc = func(ctx context.Context, req protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error) {
					return stellartesting.NewSendTransactionResponse().
						WithHash("failed_tx").
						Build(), nil
				}
				m.GetTransactionFunc = func(ctx context.Context, req protocol.GetTransactionRequest) (protocol.GetTransactionResponse, error) {
					return stellartesting.NewGetTransactionResponse().
						WithStatus(protocol.TransactionStatusFailed).
						Build(), nil
				}
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := stellartesting.NewMockRPCClient()
			tt.setupMock(mockClient)

			svc := newTestService(mockClient)
			err := svc.CreateSponsoredAccount(context.Background(), tt.req)

			if tt.wantErr {
				require.Error(t, err)
				if tt.errContains != "" {
					assert.Contains(t, err.Error(), tt.errContains)
				}
				return
			}

			require.NoError(t, err)
		})
	}
}

// ============================================================================
// EstablishSponsoredTrustline Tests
// ============================================================================

func TestEstablishSponsoredTrustline(t *testing.T) {
	keys := stellartesting.NewTestKeys()
	childKP := keypair.MustParseFull(keys.UserSecret)

	tests := []struct {
		name        string
		req         types.EstablishTrustlineRequest
		setupMock   func(*stellartesting.MockRPCClient)
		wantErr     bool
		errContains string
	}{
		{
			name: "successful trustline establishment",
			req:  types.EstablishTrustlineRequest{ChildKeypair: childKP},
			setupMock: func(m *stellartesting.MockRPCClient) {
				m.SendTransactionFunc = func(ctx context.Context, req protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error) {
					return stellartesting.NewSendTransactionResponse().
						WithHash("establish_trustline_tx_hash").
						WithStatus("PENDING").
						Build(), nil
				}
				m.GetTransactionFunc = func(ctx context.Context, req protocol.GetTransactionRequest) (protocol.GetTransactionResponse, error) {
					return stellartesting.NewGetTransactionResponse().
						WithStatus(protocol.TransactionStatusSuccess).
						WithLedger(12345).
						Build(), nil
				}
			},
			wantErr: false,
		},
		{
			name: "failed to load sponsor account",
			req:  types.EstablishTrustlineRequest{ChildKeypair: childKP},
			setupMock: func(m *stellartesting.MockRPCClient) {
				m.LoadAccountFunc = func(ctx context.Context, address string) (txnbuild.Account, error) {
					return nil, assert.AnError
				}
			},
			wantErr: true,
		},
		{
			name: "transaction rejected",
			req:  types.EstablishTrustlineRequest{ChildKeypair: childKP},
			setupMock: func(m *stellartesting.MockRPCClient) {
				m.SendTransactionFunc = func(ctx context.Context, req protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error) {
					return protocol.SendTransactionResponse{
						Status: "ERROR",
					}, nil
				}
			},
			wantErr: true,
		},
		{
			name: "transaction failed on ledger",
			req:  types.EstablishTrustlineRequest{ChildKeypair: childKP},
			setupMock: func(m *stellartesting.MockRPCClient) {
				m.SendTransactionFunc = func(ctx context.Context, req protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error) {
					return stellartesting.NewSendTransactionResponse().
						WithHash("failed_tx").
						Build(), nil
				}
				m.GetTransactionFunc = func(ctx context.Context, req protocol.GetTransactionRequest) (protocol.GetTransactionResponse, error) {
					return stellartesting.NewGetTransactionResponse().
						WithStatus(protocol.TransactionStatusFailed).
						Build(), nil
				}
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := stellartesting.NewMockRPCClient()
			tt.setupMock(mockClient)

			svc := newTestService(mockClient)
			err := svc.EstablishSponsoredTrustline(context.Background(), tt.req)

			if tt.wantErr {
				require.Error(t, err)
				if tt.errContains != "" {
					assert.Contains(t, err.Error(), tt.errContains)
				}
				return
			}

			require.NoError(t, err)
		})
	}
}

// ============================================================================
// SponsoredPaymentTransaction Tests
// ============================================================================

func TestSponsoredPaymentTransaction(t *testing.T) {
	keys := stellartesting.NewTestKeys()

	tests := []struct {
		name        string
		req         types.SponsoredPaymentTransactionRequest
		setupMock   func(*stellartesting.MockRPCClient)
		wantErr     bool
		errContains string
	}{
		{
			name: "successful sponsored payment",
			req: types.SponsoredPaymentTransactionRequest{
				Destination: keys.UserPublic,
				Amount:      1000000000, // 100 USDC
				Source:      keys.TreasuryPublic,
				AssetCode:   "USDC",
				AssetIssuer: testUSDCIssuer,
			},
			setupMock: func(m *stellartesting.MockRPCClient) {
				// Mock trustline check
				m.GetLedgerEntriesFunc = func(ctx context.Context, req protocol.GetLedgerEntriesRequest) (protocol.GetLedgerEntriesResponse, error) {
					return protocol.GetLedgerEntriesResponse{
						Entries: []protocol.LedgerEntryResult{{}}, // Has trustline
					}, nil
				}
				m.SendTransactionFunc = func(ctx context.Context, req protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error) {
					return stellartesting.NewSendTransactionResponse().
						WithHash("payment_tx_hash").
						Build(), nil
				}
				m.GetTransactionFunc = func(ctx context.Context, req protocol.GetTransactionRequest) (protocol.GetTransactionResponse, error) {
					return stellartesting.NewGetTransactionResponse().
						WithStatus(protocol.TransactionStatusSuccess).
						WithLedger(12345).
						Build(), nil
				}
			},
			wantErr: false,
		},
		{
			name: "invalid destination address",
			req: types.SponsoredPaymentTransactionRequest{
				Destination: "invalid_address",
				Amount:      1000000000,
				Source:      keys.TreasuryPublic,
				AssetCode:   "USDC",
				AssetIssuer: testUSDCIssuer,
			},
			setupMock: func(m *stellartesting.MockRPCClient) {},
			wantErr:   true,
		},
		{
			name: "invalid amount - zero",
			req: types.SponsoredPaymentTransactionRequest{
				Destination: keys.UserPublic,
				Amount:      0,
				Source:      keys.TreasuryPublic,
				AssetCode:   "USDC",
				AssetIssuer: testUSDCIssuer,
			},
			setupMock: func(m *stellartesting.MockRPCClient) {},
			wantErr:   true,
		},
		{
			name: "invalid amount - negative",
			req: types.SponsoredPaymentTransactionRequest{
				Destination: keys.UserPublic,
				Amount:      -100,
				Source:      keys.TreasuryPublic,
				AssetCode:   "USDC",
				AssetIssuer: testUSDCIssuer,
			},
			setupMock: func(m *stellartesting.MockRPCClient) {},
			wantErr:   true,
		},
		{
			name: "missing trustline",
			req: types.SponsoredPaymentTransactionRequest{
				Destination: keys.UserPublic,
				Amount:      1000000000,
				Source:      keys.TreasuryPublic,
				AssetCode:   "USDC",
				AssetIssuer: testUSDCIssuer,
			},
			setupMock: func(m *stellartesting.MockRPCClient) {
				m.GetLedgerEntriesFunc = func(ctx context.Context, req protocol.GetLedgerEntriesRequest) (protocol.GetLedgerEntriesResponse, error) {
					return protocol.GetLedgerEntriesResponse{
						Entries: []protocol.LedgerEntryResult{}, // No trustline
					}, nil
				}
			},
			wantErr: true,
		},
		{
			name: "transaction rejected",
			req: types.SponsoredPaymentTransactionRequest{
				Destination: keys.UserPublic,
				Amount:      1000000000,
				Source:      keys.TreasuryPublic,
				AssetCode:   "USDC",
				AssetIssuer: testUSDCIssuer,
			},
			setupMock: func(m *stellartesting.MockRPCClient) {
				m.GetLedgerEntriesFunc = func(ctx context.Context, req protocol.GetLedgerEntriesRequest) (protocol.GetLedgerEntriesResponse, error) {
					return protocol.GetLedgerEntriesResponse{
						Entries: []protocol.LedgerEntryResult{{}},
					}, nil
				}
				m.SendTransactionFunc = func(ctx context.Context, req protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error) {
					return protocol.SendTransactionResponse{
						Status: "ERROR",
					}, nil
				}
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := stellartesting.NewMockRPCClient()
			tt.setupMock(mockClient)

			svc := newTestService(mockClient)
			resp, err := svc.SponsoredPaymentTransaction(context.Background(), tt.req)

			if tt.wantErr {
				require.Error(t, err)
				if tt.errContains != "" {
					assert.Contains(t, err.Error(), tt.errContains)
				}
				return
			}

			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.NotEmpty(t, resp.TxHash)
			assert.Equal(t, protocol.TransactionStatusSuccess, resp.Status)
		})
	}
}

// ============================================================================
// Mock Call Tracking Tests
// ============================================================================

func TestMockCallTracking(t *testing.T) {
	mockClient := stellartesting.NewMockRPCClient()
	keys := stellartesting.NewTestKeys()

	// Configure successful responses
	mockClient.SendTransactionFunc = func(ctx context.Context, req protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error) {
		return stellartesting.NewSendTransactionResponse().Build(), nil
	}
	mockClient.GetTransactionFunc = func(ctx context.Context, req protocol.GetTransactionRequest) (protocol.GetTransactionResponse, error) {
		return stellartesting.NewGetTransactionResponse().
			WithStatus(protocol.TransactionStatusSuccess).
			Build(), nil
	}

	svc := newTestService(mockClient)
	childKP := keypair.MustParseFull(keys.UserSecret)

	err := svc.CreateSponsoredAccount(context.Background(), types.CreateAccountRequest{
		ChildKeypair:    childKP,
		StartingBalance: "0",
	})
	require.NoError(t, err)

	// Verify calls were tracked
	assert.Len(t, mockClient.LoadAccountCalls, 1)
	assert.Equal(t, keys.TreasuryPublic, mockClient.LoadAccountCalls[0])
	assert.Len(t, mockClient.SendTransactionCalls, 1)
	assert.Len(t, mockClient.GetTransactionCalls, 1)
}

func TestPaymentMemo(t *testing.T) {
	hashBytes := [32]byte{1, 2, 3}
	hash := base64.StdEncoding.EncodeToString(hashBytes[:])

	tests := []struct {
		name, value, kind string
		want              txnbuild.Memo
		ok                bool
	}{
		{"text", "memo-42", "text", txnbuild.MemoText("memo-42"), true},
		{"id", "4242", "id", txnbuild.MemoID(4242), true},
		{"hash", hash, "hash", txnbuild.MemoHash(hashBytes), true},
		{"id not numeric", "MG-4242", "id", nil, false},
		{"missing type", "4242", "", nil, false},
		{"text over limit", "12345678901234567890123456789", "text", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := paymentMemo(tt.value, tt.kind)
			if !tt.ok {
				assert.ErrorIs(t, err, types.ErrInvalidMemo)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSendUSDCRecordsTheSignedPayment(t *testing.T) {
	keys := stellartesting.NewTestKeys()
	mock := func(envelope *string) *stellartesting.MockRPCClient {
		m := stellartesting.NewMockRPCClient()
		m.GetLedgerEntriesFunc = func(context.Context, protocol.GetLedgerEntriesRequest) (protocol.GetLedgerEntriesResponse, error) {
			return protocol.GetLedgerEntriesResponse{Entries: []protocol.LedgerEntryResult{{}}}, nil
		}
		m.SendTransactionFunc = func(_ context.Context, req protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error) {
			*envelope = req.Transaction
			return stellartesting.NewSendTransactionResponse().WithHash("h").Build(), nil
		}
		m.GetTransactionFunc = func(context.Context, protocol.GetTransactionRequest) (protocol.GetTransactionResponse, error) {
			return stellartesting.NewGetTransactionResponse().WithStatus(protocol.TransactionStatusSuccess).Build(), nil
		}
		return m
	}

	t.Run("hook sees the hash of the submitted envelope", func(t *testing.T) {
		var envelope, hooked string
		_, err := newTestService(mock(&envelope)).SendUSDC(t.Context(), types.SendUSDCRequest{
			Destination: keys.UserPublic, Amount: 1000000000,
			OnSigned: func(_ context.Context, hash string, _ time.Time) error {
				require.Empty(t, envelope, "hook must run before submission")
				hooked = hash
				return nil
			},
		})
		require.NoError(t, err)
		generic, err := txnbuild.TransactionFromXDR(envelope)
		require.NoError(t, err)
		tx, ok := generic.Transaction()
		require.True(t, ok)
		want, err := tx.HashHex(stellartesting.TestNetworkPassphrase)
		require.NoError(t, err)
		assert.Equal(t, want, hooked)
	})

	t.Run("hook error aborts before submission", func(t *testing.T) {
		var envelope string
		_, err := newTestService(mock(&envelope)).SendUSDC(t.Context(), types.SendUSDCRequest{
			Destination: keys.UserPublic, Amount: 1000000000,
			OnSigned: func(context.Context, string, time.Time) error { return errors.New("db down") },
		})
		require.Error(t, err)
		assert.Empty(t, envelope)
	})
}
