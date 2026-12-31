package config

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Shamba-Records-Limited/microvault/pkg/loanref"
)

// TestMoneyGramSecretResolution documents the invariant that an explicitly
// configured MONEYGRAM_AUTH_SECRET / MONEYGRAM_FUNDS_SECRET overrides the
// TREASURY_SECRET_KEY default — it does not fall back to treasury when set.
// Mirrors the exact call sites in Load().
func TestMoneyGramSecretResolution(t *testing.T) {
	const treasury = "STREASURY"
	const dedicatedAuth = "SAUTHDEDICATED"
	const dedicatedFunds = "SFUNDSDEDICATED"

	tests := []struct {
		name      string
		envAuth   string
		envFunds  string
		wantAuth  string
		wantFunds string
	}{
		{
			name:      "both unset default to treasury",
			wantAuth:  treasury,
			wantFunds: treasury,
		},
		{
			name:      "explicit auth wins, funds still defaults",
			envAuth:   dedicatedAuth,
			wantAuth:  dedicatedAuth,
			wantFunds: treasury,
		},
		{
			name:      "explicit funds wins, auth still defaults",
			envFunds:  dedicatedFunds,
			wantAuth:  treasury,
			wantFunds: dedicatedFunds,
		},
		{
			name:      "both explicit override treasury",
			envAuth:   dedicatedAuth,
			envFunds:  dedicatedFunds,
			wantAuth:  dedicatedAuth,
			wantFunds: dedicatedFunds,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotAuth := firstNonEmpty(tc.envAuth, treasury)
			gotFunds := firstNonEmpty(tc.envFunds, treasury)
			if gotAuth != tc.wantAuth {
				t.Errorf("auth: got %q, want %q", gotAuth, tc.wantAuth)
			}
			if gotFunds != tc.wantFunds {
				t.Errorf("funds: got %q, want %q", gotFunds, tc.wantFunds)
			}
		})
	}
}

// The two issuers must name the same asset: the vault is built with
// USDC_ISSUER and refunds are repaid into it, so a MoneyGram override pointing
// elsewhere means every refund fails its on-ledger issuer check and the loan
// sits in refund_pending with no error explaining why.
func TestUSDCIssuerAlignment(t *testing.T) {
	const vault = "GBBD47IF6LWK7P7MDEVSCWR7DPUWV3NY3DTQEVFL4NAT4AQH3ZLLFLA5"
	const other = "GAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAWHF"

	tests := []struct {
		name      string
		moneygram string
		stellar   string
		wantErr   bool
	}{
		{name: "override unset inherits the vault issuer", stellar: vault},
		{name: "override matches", moneygram: vault, stellar: vault},
		{name: "override diverges", moneygram: other, stellar: vault, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateUSDCIssuerAlignment(tt.moneygram, tt.stellar)
			if tt.wantErr && err == nil {
				t.Fatal("a divergent issuer must fail at startup, not at refund time")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// An invalid LOAN_REFERENCE_PREFIX must fail startup, not the first repayment.
func TestNew_LoanReferencePrefixValidation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		ok    bool
	}{
		{"default unset", "", true},
		{"valid", "AA", true},
		{"too short", "A", false},
		{"too long", "AAA", false},
		{"lowercase", "aa", false},
		{"confusable I", "AI", false},
		{"confusable O", "OA", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRequiredEnv(t)
			if tc.value != "" {
				t.Setenv("LOAN_REFERENCE_PREFIX", tc.value)
			}
			cfg, err := New()
			if tc.ok {
				if err != nil {
					t.Fatalf("New() with %q: %v", tc.value, err)
				}
				want := loanref.DefaultPrefix
				if tc.value != "" {
					want = tc.value
				}
				if cfg.Payments.LoanReferencePrefix != want {
					t.Errorf("prefix = %q, want %q", cfg.Payments.LoanReferencePrefix, want)
				}
			} else if err == nil {
				t.Fatalf("New() with %q should have failed", tc.value)
			}
		})
	}
}

func TestPostgresConfig_DSN(t *testing.T) {
	tests := []struct {
		name     string
		password string
		want     string
	}{
		{name: "plain", password: "abc123", want: "password=abc123 "},
		{name: "space and quote", password: `a b'c\d`, want: `password='a b\'c\\d' `},
		{name: "empty", password: "", want: "password='' "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := PostgresConfig{Host: "db", User: "u", Password: tt.password, DBName: "n", Port: "5432", SSLMode: "disable", TimeZone: "UTC"}
			assert.Contains(t, c.DSN(), tt.want)
		})
	}
}

func TestPostgresConfig_MigrationURL(t *testing.T) {
	c := PostgresConfig{Host: "db", User: "owner", Password: "p@ss/w#rd", DBName: "n", Port: "5432", SSLMode: "disable"}
	u, err := url.Parse(c.MigrationURL("app_schema_migrations"))
	require.NoError(t, err)
	pw, _ := u.User.Password()
	assert.Equal(t, "p@ss/w#rd", pw)
	assert.Equal(t, "owner", u.User.Username())
	assert.Equal(t, "db:5432", u.Host)
	assert.Equal(t, "/n", u.Path)
	assert.Equal(t, "app_schema_migrations", u.Query().Get("x-migrations-table"))

	u, err = url.Parse(c.MigrationURL(""))
	require.NoError(t, err)
	assert.False(t, u.Query().Has("x-migrations-table"))
}

func TestPostgresConfig_ForMigrations(t *testing.T) {
	app := PostgresConfig{User: "app", Password: "apppw"}
	got := app.ForMigrations()
	assert.Equal(t, "app", got.User, "no owner login: migrations use the app login")
	assert.Equal(t, "apppw", got.Password)

	withOwner := PostgresConfig{User: "app", Password: "apppw", MigrateUser: "owner", MigratePassword: "ownerpw"}
	got = withOwner.ForMigrations()
	assert.Equal(t, "owner", got.User)
	assert.Equal(t, "ownerpw", got.Password)
	assert.Empty(t, got.MigrateUser)
	assert.Equal(t, "app", withOwner.User, "the receiver is not changed")
}

func TestNew_MigrateLoginReplacesAppPassword(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("DB_PASSWORD", "")
	_, err := New()
	require.ErrorContains(t, err, "DB_PASSWORD")

	t.Setenv("DB_MIGRATE_USER", "owner")
	_, err = New()
	require.ErrorContains(t, err, "DB_MIGRATE_PASSWORD")

	t.Setenv("DB_MIGRATE_PASSWORD", "ownerpw")
	cfg, err := New()
	require.NoError(t, err)
	m := cfg.Postgres.ForMigrations()
	assert.Equal(t, "owner", m.User)
	assert.Equal(t, "ownerpw", m.Password)
}
