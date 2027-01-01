package config

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Shamba-Records-Limited/microvault/pkg/telemetry"

	"github.com/govalues/decimal"
	"github.com/stellar/go-stellar-sdk/clients/rpcclient"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/network"
	"github.com/stellar/go-stellar-sdk/strkey"

	"github.com/Shamba-Records-Limited/microvault/pkg/loanref"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/airtel"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/chipper"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/mpesa"
)

// Config holds all configuration for the application, composed of sub-configs.
type Config struct {
	Postgres    PostgresConfig
	Redis       RedisConfig
	Server      ServerConfig
	Stellar     StellarConfig
	Payments    PaymentsConfig
	Mobile      MobileConfig
	Auth        AuthConfig
	Shortener   ShortenerConfig
	Compliance  ComplianceConfig
	Attestation AttestationConfig
	Keys        KeysConfig
}

// Key sources, from KEY_SOURCE.
const (
	// KeySourceEnv reads Stellar secret seeds from the environment. Not
	// allowed on the public network.
	KeySourceEnv = "env"
	// KeySourceOpenBao signs with keys held in OpenBao Transit.
	KeySourceOpenBao = "openbao"
)

// seedVariables are the environment variables that hold Stellar secret seeds.
// None may be set when keys come from OpenBao.
var seedVariables = []string{
	"TREASURY_SECRET_KEY",
	"SERVER_SECRET_KEY",
	"COMPLIANCE_ROLE_SECRET_KEY",
	"NIRIUM_RECORD_SECRET_KEY",
	"MONEYGRAM_AUTH_SECRET",
	"MONEYGRAM_FUNDS_SECRET",
}

// KeysConfig says where the platform's Stellar keys come from.
type KeysConfig struct {
	// Source is KeySourceEnv or KeySourceOpenBao, from KEY_SOURCE; default env.
	Source  string
	OpenBao OpenBaoConfig
}

// OpenBaoConfig is how to reach OpenBao when Source is KeySourceOpenBao.
type OpenBaoConfig struct {
	// Address is OpenBao's base URL, from OPENBAO_ADDR.
	Address string
	// RoleID and SecretID are this process's AppRole credentials, from
	// OPENBAO_ROLE_ID and OPENBAO_SECRET_ID.
	RoleID   string
	SecretID string
	// SecretIDFile holds the secret ID instead of SecretID, from
	// OPENBAO_SECRET_ID_FILE.
	SecretIDFile string
	// CACertFile is the CA for OpenBao's certificate, from OPENBAO_CA_CERT.
	CACertFile string
	// Mount is the Transit mount, from OPENBAO_TRANSIT_MOUNT; default transit.
	Mount string
}

// OpenBaoFromEnv reads how to reach OpenBao from the environment.
func OpenBaoFromEnv() OpenBaoConfig {
	return OpenBaoConfig{
		Address:      strings.TrimSpace(os.Getenv("OPENBAO_ADDR")),
		RoleID:       strings.TrimSpace(os.Getenv("OPENBAO_ROLE_ID")),
		SecretID:     strings.TrimSpace(os.Getenv("OPENBAO_SECRET_ID")),
		SecretIDFile: strings.TrimSpace(os.Getenv("OPENBAO_SECRET_ID_FILE")),
		CACertFile:   strings.TrimSpace(os.Getenv("OPENBAO_CA_CERT")),
		Mount:        strings.TrimSpace(os.Getenv("OPENBAO_TRANSIT_MOUNT")),
	}
}

func loadKeysConfig() (KeysConfig, error) {
	cfg := KeysConfig{
		Source:  strings.ToLower(strings.TrimSpace(os.Getenv("KEY_SOURCE"))),
		OpenBao: OpenBaoFromEnv(),
	}
	switch cfg.Source {
	case "", KeySourceEnv:
		cfg.Source = KeySourceEnv
	case KeySourceOpenBao:
		var set []string
		for _, k := range seedVariables {
			if os.Getenv(k) != "" {
				set = append(set, k)
			}
		}
		if len(set) > 0 {
			return KeysConfig{}, fmt.Errorf("KEY_SOURCE=openbao: remove secret seeds from the environment: %s", strings.Join(set, ", "))
		}
	default:
		return KeysConfig{}, fmt.Errorf("KEY_SOURCE must be %q or %q", KeySourceEnv, KeySourceOpenBao)
	}
	return cfg, nil
}

// AttestationConfig selects the provider that attests loan record hashes
// (pkg/attest). Off when Provider is empty.
type AttestationConfig struct {
	// Provider is the provider name, from ATTESTATION_PROVIDER; empty is off.
	Provider string
	// AllowMainnet must be true to attest on the public network, from
	// ATTESTATION_ALLOW_MAINNET.
	AllowMainnet bool
	// RefKey is the hex key that digests payment references in records, from
	// ATTESTATION_REF_KEY.
	RefKey string
	// NiriumAuditURL is the Nirium node, from NIRIUM_AUDIT_URL; empty uses
	// the testnet node, and is refused on mainnet.
	NiriumAuditURL string
	// NiriumRecordSecretKey is the record key seed, from
	// NIRIUM_RECORD_SECRET_KEY. A key used for nothing else.
	NiriumRecordSecretKey string
}

// PostgresConfig holds all database-related configuration.
type PostgresConfig struct {
	Host     string
	User     string
	Password string
	DBName   string
	Port     string
	SSLMode  string
	TimeZone string
	// MigrateUser and MigratePassword, from DB_MIGRATE_USER and
	// DB_MIGRATE_PASSWORD, are the schema owner's login. Unset, migrations
	// use User and Password.
	MigrateUser     string
	MigratePassword string
}

// DSN returns the connection string for Postgres.
func (c *PostgresConfig) DSN() string {
	return fmt.Sprintf("host=%s user=%s password=%s dbname=%s port=%s sslmode=%s TimeZone=%s",
		dsnValue(c.Host), dsnValue(c.User), dsnValue(c.Password), dsnValue(c.DBName),
		dsnValue(c.Port), dsnValue(c.SSLMode), dsnValue(c.TimeZone),
	)
}

// ForMigrations returns c with the schema owner's login when one is set.
func (c PostgresConfig) ForMigrations() PostgresConfig {
	if c.MigrateUser != "" {
		c.User, c.Password = c.MigrateUser, c.MigratePassword
	}
	c.MigrateUser, c.MigratePassword = "", ""
	return c
}

// MigrationURL returns the golang-migrate URL for c, recording versions in
// table when it is not empty.
func (c *PostgresConfig) MigrationURL(table string) string {
	q := url.Values{}
	q.Set("sslmode", c.SSLMode)
	if table != "" {
		q.Set("x-migrations-table", table)
	}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(c.User, c.Password),
		Host:     net.JoinHostPort(c.Host, c.Port),
		Path:     "/" + c.DBName,
		RawQuery: q.Encode(),
	}
	return u.String()
}

func dsnValue(v string) string {
	if v != "" && !strings.ContainsAny(v, ` '\`) {
		return v
	}
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

// RedisConfig holds all Redis-related configuration.
type RedisConfig struct {
	Host           string
	Port           string
	Password       string
	DBNumber       int
	IdempotencyTTL time.Duration
}

// GetIdempotencyTTL returns the configured TTL or default of 24 hours
func (c *RedisConfig) GetIdempotencyTTL() time.Duration {
	if c.IdempotencyTTL == 0 {
		return 24 * time.Hour
	}
	return c.IdempotencyTTL
}

// Addr returns the host:port address for Redis.
func (c *RedisConfig) Addr() string {
	host := strings.TrimPrefix(c.Host, "redis://")
	return fmt.Sprintf("%s:%s", host, c.Port)
}

// ServerConfig holds all server-related configuration.
type ServerConfig struct {
	ServerEnvironment string
	ServerHost        string
	CoreServerPort    string
	CreditServerPort  string
	// PublicBaseURL is the externally-reachable origin used to build SMS
	// short-links (e.g. https://microvault.outray.app). No trailing slash.
	PublicBaseURL string
	// PortalBaseURL is the admin portal's origin; the API servers redirect
	// /login there. PORTAL_BASE_URL overrides the per-network default. No
	// trailing slash.
	PortalBaseURL string

	// TrustedProxyCIDRs are the ingress hops whose X-Forwarded-For may be
	// believed. Both binaries sit behind the same tunnel, so both read the
	// same list.
	//
	// This is what makes the Daraja callback allowlist mean anything. Reading
	// the header without it lets anyone who can reach the port name their own
	// source address; leaving it empty makes c.IP() the tunnel's address, so
	// the allowlist matches the tunnel rather than Safaricom. Neither is a
	// half-measure of the other — the pair is the control.
	TrustedProxyCIDRs []string
}

// ShortenerConfig configures the optional dub link shortener used for
// outbound cash-pickup SMS links. When APIKey is empty the shortener is off
// and links fall back to the self-hosted /r/{code} redirect.
type ShortenerConfig struct {
	// APIKey is the dub workspace API key (from DUB_API_KEY). Presence
	// enables the shortener.
	APIKey string
	// BaseURL is the dub API origin (from DUB_API_URL), set to point at a
	// self-hosted instance. Empty uses the SDK default, https://api.dub.co.
	BaseURL string
	// Domain is the short-link domain links are created under (from
	// DUB_DOMAIN). Optional; empty lets the workspace default apply.
	Domain string
	// PreviewTitle overrides the og:title in dub Custom Link Previews (from
	// DUB_PREVIEW_TITLE). Optional; empty derives it from the destination host.
	PreviewTitle string
	// PreviewDescription overrides the og:description (from
	// DUB_PREVIEW_DESCRIPTION). Optional; empty derives it from the
	// destination host and path.
	PreviewDescription string
	// ImagePreviewURL is the og:image shown in dub Custom Link Previews
	// (from DUB_IMAGE_PREVIEW_URL). Optional.
	ImagePreviewURL string
}

// Enabled reports whether the dub shortener should be used.
func (c *ShortenerConfig) Enabled() bool {
	return c.APIKey != ""
}

// CoreAddr returns the host:port address for the core server to listen on.
func (c *ServerConfig) CoreAddr() string {
	return fmt.Sprintf("%s:%s", c.ServerHost, c.CoreServerPort)
}

// CreditAddr returns the host:port address for the credit server to listen on.
func (c *ServerConfig) CreditAddr() string {
	return fmt.Sprintf("%s:%s", c.ServerHost, c.CreditServerPort)
}

// StellarConfig holds all stellar-related configuration.
type StellarConfig struct {
	RpcURL string
	// AdminPublicKey is the portal's root operator, from ADMIN_PUBLIC_KEY. Its
	// key is held by staff; the server never signs with it.
	AdminPublicKey          string
	TreasurySecretKey       string
	ServerSecretKey         string
	NetworkPassphrase       string
	EnableMultiSig          bool
	MultiSigLowThreshold    uint32
	MultiSigMediumThreshold uint32
	MultiSigHighThreshold   uint32
	USDCIssuer              string
	ContractID              string

	// AccountIndexBase advances account_index_seq at boot so a freshly rebuilt
	// (testnet) database hands out BIP44 derivation indices above any burned
	// on-chain. 0 (the default) leaves the sequence untouched. From
	// ACCOUNT_INDEX_BASE.
	AccountIndexBase int64

	// VaultWatchInterval is how often the vault watcher polls for new
	// contract events. From VAULT_WATCH_INTERVAL, default 5 minutes.
	VaultWatchInterval time.Duration

	// ReserveAddress is the reserve account that receives penalty income and
	// the origination-fee share, and funds write-off cushions. From
	// RESERVE_ADDRESS; empty holds reserve credits in the ledger unsent.
	ReserveAddress string

	// VaultRepayMaxAttempts caps the inline treasury-to-vault repay attempts
	// for an unwound disbursement before the reconciler takes the loan over.
	// From VAULT_REPAY_MAX_ATTEMPTS, default 5.
	VaultRepayMaxAttempts int
	// VaultRepaySettlementWindow is how long a failed or in-flight repay is
	// left to the off-ramp pollers before the reconciler acts on it. From
	// VAULT_REPAY_SETTLEMENT_WINDOW (seconds), default 1 hour.
	VaultRepaySettlementWindow time.Duration
	// VaultRepayRetryBackoff spaces the reconciler's retries once a loan has
	// exhausted VaultRepayMaxAttempts. From VAULT_REPAY_RETRY_BACKOFF
	// (seconds), default 1 hour.
	VaultRepayRetryBackoff time.Duration
	// VaultRepayReconcileInterval is how often the reconciler looks for due
	// repays. From VAULT_REPAY_RECONCILE_INTERVAL (seconds), default 10 minutes.
	VaultRepayReconcileInterval time.Duration

	// AccountHealMaxAttempts is how many failed heals an account may have
	// before the one-time alert and the longer backoff. From
	// ACCOUNT_HEAL_MAX_ATTEMPTS, default 5.
	AccountHealMaxAttempts int
	// AccountHealRetryAfter spaces heals below the cap. From
	// ACCOUNT_HEAL_RETRY_AFTER (seconds), default 15 minutes.
	AccountHealRetryAfter time.Duration
	// AccountHealRetryBackoff spaces heals at or past the cap. From
	// ACCOUNT_HEAL_RETRY_BACKOFF (seconds), default 1 hour.
	AccountHealRetryBackoff time.Duration
	// AccountHealPendingAfter is how old a pending account must be before the
	// reconciler treats its registration goroutine as lost. From
	// ACCOUNT_HEAL_PENDING_AFTER (seconds), default 15 minutes.
	AccountHealPendingAfter time.Duration
	// AccountHealInterval is how often the reconciler runs. From
	// ACCOUNT_HEAL_INTERVAL (seconds), default 10 minutes.
	AccountHealInterval time.Duration
}

// NewRpcClient creates a new instance of Stellar RPC Client to connect with Stellar's RPC Server
func (c *StellarConfig) NewRpcClient() *rpcclient.Client {
	// Create a HTTP client
	httpClient := telemetry.Client(&http.Client{
		Timeout: 15 * time.Second,
	})

	// Create RPC Client
	client := rpcclient.NewClient(c.RpcURL, httpClient)
	return client
}

// YellowCardConfig holds all YellowCard-related configuration
type YellowCardConfig struct {
	PublicKey    string
	SecretKey    string
	BaseURL      string
	BusinessID   string // Registered business ID with YellowCard
	BusinessName string // Registered business name with YellowCard
}

// Enabled reports whether YellowCard credentials are set.
func (c YellowCardConfig) Enabled() bool { return c.PublicKey != "" && c.SecretKey != "" }

// Validate requires the API key pair, which also verifies YellowCard webhooks.
func (c YellowCardConfig) Validate() error {
	if !c.Enabled() {
		return errors.New("YELLOW_CARD_PUBLIC_KEY and YELLOW_CARD_SECRET_KEY are required")
	}
	return nil
}

// FonbnkConfig holds all Fonbnk-related configuration
type FonbnkConfig struct {
	ClientID      string
	ClientSecret  string
	BaseURL       string
	WebhookSecret string
}

// Enabled reports whether Fonbnk credentials are set.
func (c FonbnkConfig) Enabled() bool { return c.ClientID != "" && c.ClientSecret != "" }

// ChipperConfig configures the Chipper off-ramp. DepositAddress and
// DepositMemo are the dashboard's Stellar USDC deposit target, pinned per
// environment. MethodCodes maps a mobile money network code to a Chipper
// payout method, e.g. MPESA=ke_mpesa.
type ChipperConfig struct {
	APIKey         string
	BaseURL        string
	WebhookSecret  string
	DepositAddress string
	DepositMemo    string
	MethodCodes    map[string]string
	FeeSchedule    *chipper.FeeSchedule
	// FloatAlertUSDC is the USDC balance below which ops are alerted; nil
	// leaves the float alert off.
	FloatAlertUSDC *decimal.Decimal
	// FeeReconcileInterval paces the fee reconciliation (default 24h).
	FeeReconcileInterval time.Duration
	// CollectionWatchInterval paces the re-read of settled repayments'
	// collections for reversals and disputes (default 6h).
	CollectionWatchInterval time.Duration
}

// Enabled reports whether a Chipper API key is set.
func (c ChipperConfig) Enabled() bool { return c.APIKey != "" }

// Validate requires the full Chipper setup once a key is set, since a
// half-configured provider would deposit treasury funds it cannot pay out.
func (c *ChipperConfig) Validate(serverEnv string) error {
	if !c.Enabled() {
		return nil
	}
	missing := []string{}
	for key, value := range map[string]string{
		"CHIPPER_WEBHOOK_SECRET":  c.WebhookSecret,
		"CHIPPER_DEPOSIT_ADDRESS": c.DepositAddress,
		"CHIPPER_DEPOSIT_MEMO":    c.DepositMemo,
	} {
		if value == "" {
			missing = append(missing, key)
		}
	}
	if len(c.MethodCodes) == 0 {
		missing = append(missing, "CHIPPER_METHOD_CODES")
	}
	if c.FeeSchedule == nil {
		missing = append(missing, "CHIPPER_FEE_SCHEDULE")
	}
	if serverEnv == "production" && os.Getenv("CHIPPER_BASE_URL") == "" {
		missing = append(missing, "CHIPPER_BASE_URL")
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("CHIPPER_API_KEY is set but %s are not", strings.Join(missing, ", "))
	}
	return nil
}

// parseFloatAlert reads a non-negative USDC amount; set is false when raw is
// empty, which turns the alert off.
func parseFloatAlert(raw string) (amount decimal.Decimal, set bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return decimal.Zero, false, nil
	}
	d, err := decimal.Parse(raw)
	if err != nil || d.IsNeg() {
		return decimal.Zero, false, fmt.Errorf("CHIPPER_FLOAT_ALERT_USDC: expected a non-negative amount, got %q", raw)
	}
	return d, true, nil
}

// parseMethodCodes reads "MPESA=ke_mpesa,AIRTEL=ke_airtel".
func parseMethodCodes(raw string) (map[string]string, error) {
	codes := map[string]string{}
	for pair := range strings.SplitSeq(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		momo, code, ok := strings.Cut(pair, "=")
		momo, code = strings.TrimSpace(momo), strings.TrimSpace(code)
		if !ok || momo == "" || code == "" {
			return nil, fmt.Errorf("CHIPPER_METHOD_CODES entry %q is not NETWORK=method_code", pair)
		}
		codes[strings.ToUpper(momo)] = strings.ToLower(code)
	}
	return codes, nil
}

// ComplianceConfig holds the Elliptic AML client's configuration. Empty
// values are valid at boot — matching every other provider's pattern here —
// so screening simply fails until real credentials are set: onboarding
// stalls, nothing already approved changes.
type ComplianceConfig struct {
	EllipticAPIKey    string
	EllipticAPISecret string
	// EllipticBaseURL overrides the client's default; empty uses it.
	EllipticBaseURL string
	// ScreeningValidity is how long a screening stays current before the
	// address counts as expired. Empty/zero uses the service's own default
	// (90 days).
	ScreeningValidity time.Duration

	// ComplianceRoleSecretKey signs allow_depositor/disallow_depositor —
	// deliberately a distinct key from the admin and treasury keys, which
	// keeps the freeze key away from the configuration key. Held by the credit backend's on-chain writer
	// worker only, never by cmd/admin — see pkg/services/compliance's
	// OnchainWriter doc comment.
	ComplianceRoleSecretKey string

	// OnchainWriterInterval is how often the on-chain writer worker polls
	// for approvals/revocations still waiting on a chain write. Empty/zero
	// uses a 1-minute default — this is the fast path (revocation cannot
	// wait), so it ticks far more often than the
	// rescreening sweep.
	OnchainWriterInterval time.Duration

	// RescreenSweepInterval is how often the rescreening sweep looks for
	// lapsed approvals. Empty/zero uses a 1-hour default.
	RescreenSweepInterval time.Duration

	// ScreeningProviders selects wallet and transaction screening: one or
	// more of ScreeningProviderNames; several means the stricter verdict
	// wins. Defaults to elliptic.
	ScreeningProviders []string

	MerkleAPIKey      string
	MerkleBaseURL     string
	MerkleReviewLevel int
	MerkleRejectLevel int
	// MerkleWebhookSecret is the key Compass sends in X-WEBHOOK-KEY.
	MerkleWebhookSecret string

	// Didit runs lender KYB and, when selected, wallet screening through
	// the provider connected in Didit's console.
	DiditAPIKey        string
	DiditBaseURL       string
	DiditKYBWorkflowID string
	DiditWebhookSecret string
	DiditReviewScore   int
	DiditRejectScore   int
}

// Screening provider names for COMPLIANCE_SCREENING_PROVIDERS.
const (
	ScreeningElliptic = "elliptic"
	ScreeningMerkle   = "merkle"
	ScreeningDidit    = "didit"
)

// ScreeningProviderNames are the accepted COMPLIANCE_SCREENING_PROVIDERS values.
var ScreeningProviderNames = []string{ScreeningElliptic, ScreeningMerkle, ScreeningDidit}

// screeningProviders reads COMPLIANCE_SCREENING_PROVIDERS. Credentials are
// checked by ValidateScreening where screening runs.
func screeningProviders() ([]string, error) {
	names := splitEnv("COMPLIANCE_SCREENING_PROVIDERS", ",")
	if len(names) == 0 {
		return []string{ScreeningElliptic}, nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.ToLower(n)
		if !slices.Contains(ScreeningProviderNames, n) {
			return nil, fmt.Errorf("COMPLIANCE_SCREENING_PROVIDERS: unknown provider %q (want %s)", n, strings.Join(ScreeningProviderNames, ", "))
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out, nil
}

// ValidateScreening checks each provider in ScreeningProviders has its
// credentials.
func (c ComplianceConfig) ValidateScreening() error {
	for _, n := range c.ScreeningProviders {
		switch n {
		case ScreeningMerkle:
			if c.MerkleAPIKey == "" {
				return fmt.Errorf("COMPLIANCE_SCREENING_PROVIDERS selects merkle but MERKLE_API_KEY is not set")
			}
		case ScreeningDidit:
			if c.DiditAPIKey == "" {
				return fmt.Errorf("COMPLIANCE_SCREENING_PROVIDERS selects didit but DIDIT_API_KEY is not set")
			}
		}
	}
	return nil
}

func levelInRange(key string, v, lo, hi int) error {
	if v != 0 && (v < lo || v > hi) {
		return fmt.Errorf("%s must be between %d and %d, got %d", key, lo, hi, v)
	}
	return nil
}

// MoneyGramConfig holds all MoneyGram-related configuration.
type MoneyGramConfig struct {
	// SEP-1 / 9 / 10 / 24 — Stellar anchor protocol
	HomeDomain        string // e.g. "stellar.moneygram.com"
	ServerSigningKey  string // pinned from TOML, validated at boot
	NetworkPassphrase string // matches StellarConfig.NetworkPassphrase
	USDCIssuer        string // matches StellarConfig.USDCIssuer
	TransferServerURL string // override, otherwise resolved from TOML

	// REST API — OAuth 2.0 client_credentials (FX rates)
	ClientID     string
	ClientSecret string
	OAuthURL     string // token endpoint
	FXRateURL    string // GET /fx-rate/v1/rates

	// Entry-rate buffers applied by the FX orchestrator, as fractions
	// (0.01 = 1 %). Nil leaves the orchestrator's own defaults in place;
	// an explicit 0 quotes raw source rates with no buffer at all.
	// From MONEYGRAM_FX_ENTRY_BUFFER_PCT and
	// MONEYGRAM_FX_ENTRY_BUFFER_PCT_FALLBACK.
	FXEntryBufferPct         *float64
	FXEntryBufferPctFallback *float64

	// Custodial wallets. AuthSecret co-signs SEP-10; FundsSecret is the SEP-24
	// account and USDC send source. Both default to TREASURY_SECRET_KEY.
	AuthSecret  string
	FundsSecret string

	// Poller cadence. Zero leaves mgpoller.DefaultConfig's value in place
	// rather than config duplicating the defaults.
	PollInterval            time.Duration // MONEYGRAM_POLL_INTERVAL (seconds)
	PollMaxBatch            int           // MONEYGRAM_POLL_MAX_BATCH
	RefundSettleMaxAttempts int           // MONEYGRAM_REFUND_MAX_ATTEMPTS

	// Borrower repayment cash-in. Separate from the withdrawal cadence above
	// because the two directions wait on different things: a withdrawal is
	// ours to finish and is polled hard, a deposit is the borrower's and
	// spends most of its window idle.
	RepaymentWindow          time.Duration // REPAYMENT_WINDOW (seconds)
	RepaymentPollInterval    time.Duration // REPAYMENT_POLL_INTERVAL (seconds)
	RepaymentReminderBefore  time.Duration // REPAYMENT_REMINDER_BEFORE (seconds)
	RepaymentVaultMaxAttempt int           // REPAYMENT_VAULT_MAX_ATTEMPTS

	// Per-row poll schedule. These write repayment_next_poll_at, which is what
	// actually decides whether a row is returned — shortening
	// RepaymentPollInterval alone changes how often the runner asks, not what
	// it gets back, so a row parked 30 minutes out stays parked.
	//
	// Production wants them long: a deposit spends most of its window with the
	// borrower walking to an agent, and polling harder learns nothing. Set them
	// to a few seconds in development to watch a deposit move in real time.
	RepaymentActiveBackoff     time.Duration // REPAYMENT_ACTIVE_BACKOFF (seconds), default 2m
	RepaymentIdleBackoff       time.Duration // REPAYMENT_IDLE_BACKOFF (seconds), default 30m
	RepaymentVaultRetryBackoff time.Duration // REPAYMENT_VAULT_RETRY_BACKOFF (seconds), default 1h
}

// PaymentsConfig bundles all payment provider configurations
type PaymentsConfig struct {
	YellowCard YellowCardConfig
	Fonbnk     FonbnkConfig
	Chipper    ChipperConfig
	MoneyGram  MoneyGramConfig
	Mpesa      MpesaConfig
	Airtel     AirtelConfig

	// EntryFXBufferPct is the flat safety margin the loan adapter applies when
	// it re-quotes the entry rate from a provider's own Quoter, as a fraction
	// (0.02 = 2 %). Nil leaves the adapter's default in place; an explicit 0
	// persists the quoted rate unbuffered. From LOAN_ENTRY_FX_BUFFER_PCT.
	//
	// Distinct from the MoneyGram orchestrator's buffers, which apply on the
	// cascade path and carry their own per-leg settings.
	EntryFXBufferPct *float64

	// EnableProviderRelaySwitch turns on per-transaction routing between
	// providers on effective post-fee rate. Off routes every transaction to
	// YellowCard, the default provider. From
	// ENABLE_PAYMENT_PROVIDER_RELAY_SWITCH; unset is off.
	EnableProviderRelaySwitch bool

	// RoundAnchorAmounts gates cent-rounding of mobile-money cash-out
	// principals (YellowCard and other non-MoneyGram rails). MoneyGram cash-out
	// and cash-in always round to whole cents regardless of this flag. Off (the
	// default) carries full 7-stroop precision on the non-MoneyGram rails; on
	// rounds their cash-out principals before they are stored, borrowed, or
	// sent on-chain. From ROUND_ANCHOR_AMOUNTS; unset is off.
	RoundAnchorAmounts bool

	// MobileMoneyBorrow offers mobile money (YellowCard/Fonbnk) as a loan
	// payout rail. Off leaves cash pickup as the only rail for new loans; loans
	// already in flight are unaffected. From ENABLE_MOBILE_MONEY_BORROW; unset
	// is on.
	MobileMoneyBorrow bool

	// RepaymentRail picks who collects mobile money repayments:
	// RepaymentRailOperator (default), each network's own API, or
	// RepaymentRailChipper, which collects every network listed in
	// CHIPPER_METHOD_CODES. From REPAYMENT_RAIL.
	RepaymentRail string

	// LoanReferencePrefix is the 2-character namespace prefix on generated loan
	// references, defaulting to loanref.DefaultPrefix. From
	// LOAN_REFERENCE_PREFIX. The check character is derived over the prefix, so
	// every component that validates or generates a reference must read the
	// same configured value.
	LoanReferencePrefix string
}

// AfricasTalkingConfig holds all SMS/USSD-related configuration for Africa's Talking
type AfricasTalkingConfig struct {
	Username  string
	APIKey    string
	BaseURL   string
	SenderID  string // from AT_SENDER_ID (alphanumeric or shortcode)
	Shortcode string // from AT_SHORTCODE (numeric shortcode)

	// HTTPTimeout bounds a single SMS send attempt. From AT_HTTP_TIMEOUT
	// (seconds); zero when unset, leaving the adapter to apply its default.
	HTTPTimeout time.Duration
}

// ResolveSenderID returns the sender ID to use for SMS.
// Priority: SenderID > Shortcode > "" (AT defaults to AFRICASTKNG).
func (c *AfricasTalkingConfig) ResolveSenderID() string {
	if c.SenderID != "" {
		return c.SenderID
	}
	if c.Shortcode != "" {
		return c.Shortcode
	}
	return ""
}

// SMS providers a deployment can send through.
const (
	SMSProviderAfricasTalking = "africastalking"
	SMSProviderMobileSasa     = "mobilesasa"
)

// MobileSasaConfig holds the Mobile Sasa SMS and USSD configuration.
type MobileSasaConfig struct {
	// APIToken is the mbs_ token sends authenticate with; it needs only the
	// send-messages scope. From MOBILESASA_API_TOKEN.
	APIToken string

	// BaseURL overrides the API host. From MOBILESASA_BASE_URL; empty uses
	// the production host, as the gateway has no sandbox.
	BaseURL string

	// SenderID is the approved sender name messages go out under. From
	// MOBILESASA_SENDER_ID; case-sensitive.
	SenderID string

	// WebhookSecret is the team's webhook signing secret. From
	// MOBILESASA_WEBHOOK_SECRET; when set, delivery reports and USSD steps
	// must carry a valid signature as well as the callback token.
	WebhookSecret string

	// CallbackURL is sent with every message so its delivery reports reach
	// this deployment, token included, so it must be https. From MOBILESASA_CALLBACK_URL; empty
	// leaves reports on the account's callback URL.
	CallbackURL string

	// HTTPTimeout bounds one send. From MOBILESASA_HTTP_TIMEOUT (seconds);
	// zero leaves the adapter's default.
	HTTPTimeout time.Duration
}

// Validate checks that the chosen SMS provider has what it needs to send.
func (c *MobileConfig) Validate() error {
	switch c.SMSProvider {
	case SMSProviderAfricasTalking:
		return nil
	case SMSProviderMobileSasa:
		return c.MobileSasa.Validate()
	default:
		return fmt.Errorf("SMS_PROVIDER must be %s or %s, got %q", SMSProviderAfricasTalking, SMSProviderMobileSasa, c.SMSProvider)
	}
}

// Validate checks the Mobile Sasa settings needed to send.
func (c *MobileSasaConfig) Validate() error {
	if c.APIToken == "" {
		return errors.New("MOBILESASA_API_TOKEN must be set when SMS_PROVIDER is mobilesasa")
	}
	if c.SenderID == "" {
		return errors.New("MOBILESASA_SENDER_ID must be set when SMS_PROVIDER is mobilesasa")
	}
	if c.BaseURL != "" {
		if u, err := url.Parse(c.BaseURL); err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("MOBILESASA_BASE_URL must be an https URL, got %q", c.BaseURL)
		}
	}
	if c.CallbackURL != "" {
		u, err := url.Parse(c.CallbackURL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return errors.New("MOBILESASA_CALLBACK_URL must be an absolute https URL")
		}
		if len(c.CallbackURL) > 255 {
			return fmt.Errorf("MOBILESASA_CALLBACK_URL is %d characters; the gateway accepts at most 255", len(c.CallbackURL))
		}
	}
	return nil
}

// MobileConfig holds all mobile-related configuration
type MobileConfig struct {
	AfricasTalking AfricasTalkingConfig
	MobileSasa     MobileSasaConfig

	// SMSProvider is the gateway outbound SMS go through. From SMS_PROVIDER;
	// africastalking when unset.
	SMSProvider string
	// SessionTimeout is the Redis TTL for a USSD session, refreshed on each
	// request. From USSD_SESSION_TIMEOUT (seconds); defaults to 5 minutes.
	SessionTimeout time.Duration

	// USSDDialString is what a user dials to reach this deployment, stored
	// complete with prefix and terminator.
	USSDDialString string

	// USSDCallbackToken is the shared secret the USSD gateway sends as the
	// token query parameter. From USSD_CALLBACK_TOKEN; empty rejects all callbacks.
	USSDCallbackToken string

	// SMSCallbackToken is the shared secret the SMS gateway sends as the
	// token query parameter on delivery reports. From SMS_CALLBACK_TOKEN;
	// empty rejects all reports.
	SMSCallbackToken string

	// PilotAccessGate restricts registration and account access to active
	// pilot_users rows. From ENABLE_PILOT_ACCESS_GATE; unset is off.
	PilotAccessGate bool
}

type AuthConfig struct {
	JWTSecret           string
	JWTExpiration       time.Duration
	JWTRefreshWindow    time.Duration
	ChallengeExpiration time.Duration
	PINLockoutDuration  time.Duration // from PIN_LOCKOUT_SECONDS (default 900 = 15min)
}

// Validate requires the JWT signing secret.
func (c AuthConfig) Validate() error {
	if c.JWTSecret == "" {
		return errors.New("JWT_SECRET is required")
	}
	return nil
}

// New loads and returns a new Config struct populated from environment variables.
func New() (*Config, error) {
	return NewWith(os.Getenv)
}

// NewWith is New with application secrets read through getenv; every other
// variable still comes from the environment.
func NewWith(getenv func(string) string) (*Config, error) {
	if err := validateGeneratedSecrets(getenv); err != nil {
		return nil, err
	}
	serverEnvironment := os.Getenv("SERVER_ENVIRONMENT")
	serverHost := os.Getenv("SERVER_HOST")
	coreServerPort := os.Getenv("CORE_SERVER_PORT")
	creditServerPort := os.Getenv("CREDIT_SERVER_PORT")

	dbHost := os.Getenv("DB_HOST")
	dbUser := os.Getenv("DB_USER")
	dbPassword := getenv("DB_PASSWORD")
	dbName := os.Getenv("DB_NAME")
	dbPort := os.Getenv("DB_PORT")
	dbSSLMode := os.Getenv("DB_SSL_MODE")
	dbTimeZone := os.Getenv("DB_TIMEZONE")

	redisHost := os.Getenv("REDIS_HOST")
	redisPort := os.Getenv("REDIS_PORT")
	redisPassword := getenv("REDIS_PASSWORD")

	stellarRpcURL := os.Getenv("STELLAR_RPC_URL")

	ycPublicKey := getenv("YELLOW_CARD_PUBLIC_KEY")
	ycSecretKey := getenv("YELLOW_CARD_SECRET_KEY")
	ycBusinessID := os.Getenv("YELLOW_CARD_BUSINESS_ID")
	ycBusinessName := os.Getenv("YELLOW_CARD_BUSINESS_NAME")

	fonbnkClientID := os.Getenv("FONBNK_CLIENT_ID")
	fonbnkClientSecret := getenv("FONBNK_CLIENT_SECRET")

	// MoneyGram is the default cash-pickup anchor — always wired.
	mgHomeDomain := os.Getenv("MONEYGRAM_HOME_DOMAIN")
	mgServerSigningKey := os.Getenv("MONEYGRAM_SERVER_SIGNING_KEY")
	mgUSDCIssuer := os.Getenv("MONEYGRAM_USDC_ISSUER")
	mgTransferServerURL := os.Getenv("MONEYGRAM_TRANSFER_SERVER_URL")
	mgClientID := os.Getenv("MONEYGRAM_CLIENT_ID")
	mgClientSecret := getenv("MONEYGRAM_CLIENT_SECRET")
	mgPollInterval, err := envSeconds("MONEYGRAM_POLL_INTERVAL")
	if err != nil {
		return nil, err
	}
	mgPollMaxBatch, err := envPositiveInt("MONEYGRAM_POLL_MAX_BATCH")
	if err != nil {
		return nil, err
	}
	repaymentWindow, err := envSeconds("REPAYMENT_WINDOW")
	if err != nil {
		return nil, err
	}
	repaymentPollInterval, err := envSeconds("REPAYMENT_POLL_INTERVAL")
	if err != nil {
		return nil, err
	}
	repaymentReminderBefore, err := envSeconds("REPAYMENT_REMINDER_BEFORE")
	if err != nil {
		return nil, err
	}
	repaymentVaultMaxAttempts, err := envPositiveInt("REPAYMENT_VAULT_MAX_ATTEMPTS")
	if err != nil {
		return nil, err
	}
	repaymentActiveBackoff, err := envSeconds("REPAYMENT_ACTIVE_BACKOFF")
	if err != nil {
		return nil, err
	}
	repaymentIdleBackoff, err := envSeconds("REPAYMENT_IDLE_BACKOFF")
	if err != nil {
		return nil, err
	}
	repaymentVaultRetryBackoff, err := envSeconds("REPAYMENT_VAULT_RETRY_BACKOFF")
	if err != nil {
		return nil, err
	}

	mgRefundMaxAttempts, err := envPositiveInt("MONEYGRAM_REFUND_MAX_ATTEMPTS")
	if err != nil {
		return nil, err
	}

	mpesaConsumerKey := getenv("MPESA_CONSUMER_KEY")
	mpesaConsumerSecret := getenv("MPESA_CONSUMER_SECRET")
	mpesaCollectionShortcode, err := envPositiveInt("MPESA_COLLECTION_SHORTCODE")
	if err != nil {
		return nil, err
	}
	mpesaDisbursementShortcode, err := envPositiveInt("MPESA_DISBURSEMENT_SHORTCODE")
	if err != nil {
		return nil, err
	}
	mpesaPasskey := getenv("MPESA_PASSKEY")
	mpesaInitiatorName := os.Getenv("MPESA_INITIATOR_NAME")
	mpesaInitiatorPassword := getenv("MPESA_INITIATOR_PASSWORD")
	mpesaCallbackBaseURL := os.Getenv("MPESA_CALLBACK_BASE_URL")
	mpesaCallbackSlug := getenv("MPESA_CALLBACK_SLUG")
	mpesaAllowedCIDRs := splitEnv("MPESA_CALLBACK_ALLOWED_CIDRS", ",")
	mpesaSTKPollInterval, err := envSeconds("MPESA_STK_POLL_INTERVAL")
	if err != nil {
		return nil, err
	}
	mpesaSTKMaxAttempts, err := envPositiveInt("MPESA_STK_MAX_ATTEMPTS")
	if err != nil {
		return nil, err
	}
	mpesaPromptAmount, err := envPositiveInt("MPESA_PROMPT_AMOUNT_KES")
	if err != nil {
		return nil, err
	}
	if mpesaPromptAmount > 0 && serverEnvironment == "production" {
		return nil, fmt.Errorf("MPESA_PROMPT_AMOUNT_KES is a sandbox testing override and must never be set in production")
	}

	mpesaSettlementMode := os.Getenv("MPESA_SETTLEMENT_MODE")
	if mpesaSettlementMode == "" {
		mpesaSettlementMode = MpesaSettlementOTC
	}
	mpesaNumberValidationPolicy := mpesa.ValidationPolicy(os.Getenv("MPESA_NUMBER_VALIDATION_POLICY"))
	if mpesaNumberValidationPolicy == "" {
		mpesaNumberValidationPolicy = mpesa.ValidationDisabled
	}
	mpesaPullSweepInterval, err := envSeconds("MPESA_PULL_SWEEP_INTERVAL")
	if err != nil {
		return nil, err
	}
	mpesaBalancePollInterval, err := envSeconds("MPESA_BALANCE_POLL_INTERVAL")
	if err != nil {
		return nil, err
	}
	mpesaPaybillSweepInterval, err := envSeconds("MPESA_PAYBILL_SWEEP_INTERVAL")
	if err != nil {
		return nil, err
	}
	mpesaCollectionFloor, err := envPositiveInt("MPESA_COLLECTION_BALANCE_FLOOR_KES")
	if err != nil {
		return nil, err
	}
	mpesaDisbursementFloor, err := envPositiveInt("MPESA_DISBURSEMENT_BALANCE_FLOOR_KES")
	if err != nil {
		return nil, err
	}

	airtelEnquiryDelay, err := envSeconds("AIRTEL_ENQUIRY_DELAY")
	if err != nil {
		return nil, err
	}
	airtelPollInterval, err := envSeconds("AIRTEL_POLL_INTERVAL")
	if err != nil {
		return nil, err
	}
	airtelMaxAttempts, err := envPositiveInt("AIRTEL_MAX_ATTEMPTS")
	if err != nil {
		return nil, err
	}
	airtelSummarySweepInterval, err := envSeconds("AIRTEL_SUMMARY_SWEEP_INTERVAL")
	if err != nil {
		return nil, err
	}
	airtelPromptAmount, err := envPositiveInt("AIRTEL_PROMPT_AMOUNT_KES")
	if err != nil {
		return nil, err
	}
	if airtelPromptAmount > 0 && serverEnvironment == "production" {
		return nil, fmt.Errorf("AIRTEL_PROMPT_AMOUNT_KES is a staging testing override and must never be set in production")
	}
	airtelEnvironment := airtel.Environment(os.Getenv("AIRTEL_ENVIRONMENT"))
	if airtelEnvironment == "" {
		airtelEnvironment = airtel.EnvironmentStaging
	}
	airtelSettlementMode := os.Getenv("AIRTEL_SETTLEMENT_MODE")
	if airtelSettlementMode == "" {
		airtelSettlementMode = AirtelSettlementOTC
	}
	// Defaulted here rather than left to the client. The client applies the
	// same Kenya op-co fallback, but a config that carries "" for the country
	// it transacts in misleads anything that reads or logs it.
	airtelCountry := os.Getenv("AIRTEL_COUNTRY")
	if airtelCountry == "" {
		airtelCountry = "KE"
	}
	airtelCurrency := os.Getenv("AIRTEL_CURRENCY")
	if airtelCurrency == "" {
		airtelCurrency = "KES"
	}

	loanRefPrefix := loanref.DefaultPrefix
	if v := os.Getenv("LOAN_REFERENCE_PREFIX"); v != "" {
		loanRefPrefix = v
	}

	if os.Getenv("REPAYMENT_RAIL_MPESA") != "" {
		return nil, errors.New("REPAYMENT_RAIL_MPESA was replaced by REPAYMENT_RAIL (operator or chipper)")
	}
	repaymentRail, err := parseRepaymentRail(os.Getenv("REPAYMENT_RAIL"))
	if err != nil {
		return nil, err
	}
	enableRelaySwitch, err := envBool("ENABLE_PAYMENT_PROVIDER_RELAY_SWITCH")
	if err != nil {
		return nil, err
	}

	airtelSwitch, err := envBool("ENABLE_AIRTEL_MONEY_SWITCH")
	if err != nil {
		return nil, err
	}

	roundAnchor, err := envBool("ROUND_ANCHOR_AMOUNTS")
	if err != nil {
		return nil, err
	}

	mobileMoneyBorrow, err := envBoolDefault("ENABLE_MOBILE_MONEY_BORROW", true)
	if err != nil {
		return nil, err
	}

	pilotAccessGate, err := envBool("ENABLE_PILOT_ACCESS_GATE")
	if err != nil {
		return nil, err
	}

	entryFXBuffer, err := envFraction("LOAN_ENTRY_FX_BUFFER_PCT")
	if err != nil {
		return nil, err
	}
	mgFXBuffer, err := envFraction("MONEYGRAM_FX_ENTRY_BUFFER_PCT")
	if err != nil {
		return nil, err
	}
	mgFXBufferFallback, err := envFraction("MONEYGRAM_FX_ENTRY_BUFFER_PCT_FALLBACK")
	if err != nil {
		return nil, err
	}

	mgOAuthURL := os.Getenv("MONEYGRAM_OAUTH_URL")
	mgFXRateURL := os.Getenv("MONEYGRAM_FX_RATE_URL")
	mgAuthSecret := os.Getenv("MONEYGRAM_AUTH_SECRET")
	mgFundsSecret := os.Getenv("MONEYGRAM_FUNDS_SECRET")

	mobileUsername := os.Getenv("AT_USERNAME")
	mobileAPIKey := getenv("AT_API_KEY")
	ussdDialString := os.Getenv("USSD_DIAL_STRING")

	treasurySecretKey := os.Getenv("TREASURY_SECRET_KEY")
	adminPublicKey := strings.TrimSpace(os.Getenv("ADMIN_PUBLIC_KEY"))
	if os.Getenv("ADMIN_SECRET_KEY") != "" {
		return nil, fmt.Errorf("ADMIN_SECRET_KEY is retired: set ADMIN_PUBLIC_KEY to its address and remove the seed")
	}

	keysCfg, err := loadKeysConfig()
	if err != nil {
		return nil, err
	}
	serverSecretKey := os.Getenv("SERVER_SECRET_KEY")
	jwtSecret := getenv("JWT_SECRET")
	usdcIssuer := os.Getenv("USDC_ISSUER")
	contractID := os.Getenv("CONTRACT_ID")

	// Optional floor for account_index_seq — set on testnet after a DB rebuild
	// so derivation indices don't collide with on-chain child accounts created
	// before the reset.
	accountIndexBase, err := envNonNegativeInt64("ACCOUNT_INDEX_BASE")
	if err != nil {
		return nil, err
	}

	// How often the vault watcher walks new Soroban events looking for a
	// deposit/transfer that reached the ledger despite the on-chain allowlist —
	// a canary confirming enforcement actually works, not a real-time gate.
	vaultWatchInterval, err := envSeconds("VAULT_WATCH_INTERVAL")
	if err != nil {
		return nil, err
	}

	vaultRepayMaxAttempts, err := envPositiveInt("VAULT_REPAY_MAX_ATTEMPTS")
	if err != nil {
		return nil, err
	}
	vaultRepayWindow, err := envSeconds("VAULT_REPAY_SETTLEMENT_WINDOW")
	if err != nil {
		return nil, err
	}
	vaultRepayBackoff, err := envSeconds("VAULT_REPAY_RETRY_BACKOFF")
	if err != nil {
		return nil, err
	}
	vaultRepayInterval, err := envSeconds("VAULT_REPAY_RECONCILE_INTERVAL")
	if err != nil {
		return nil, err
	}

	accountHealMaxAttempts, err := envPositiveInt("ACCOUNT_HEAL_MAX_ATTEMPTS")
	if err != nil {
		return nil, err
	}
	accountHealRetryAfter, err := envSeconds("ACCOUNT_HEAL_RETRY_AFTER")
	if err != nil {
		return nil, err
	}
	accountHealBackoff, err := envSeconds("ACCOUNT_HEAL_RETRY_BACKOFF")
	if err != nil {
		return nil, err
	}
	accountHealPendingAfter, err := envSeconds("ACCOUNT_HEAL_PENDING_AFTER")
	if err != nil {
		return nil, err
	}
	accountHealInterval, err := envSeconds("ACCOUNT_HEAL_INTERVAL")
	if err != nil {
		return nil, err
	}

	// Create a map of required variables to check
	required := map[string]string{
		"SERVER_ENVIRONMENT":        serverEnvironment,
		"SERVER_HOST":               serverHost,
		"CORE_SERVER_PORT":          coreServerPort,
		"CREDIT_SERVER_PORT":        creditServerPort,
		"DB_HOST":                   dbHost,
		"DB_USER":                   dbUser,
		"DB_PASSWORD":               dbPassword,
		"DB_NAME":                   dbName,
		"DB_PORT":                   dbPort,
		"REDIS_HOST":                redisHost,
		"REDIS_PORT":                redisPort,
		"STELLAR_RPC_URL":           stellarRpcURL,
		"YELLOW_CARD_BUSINESS_ID":   ycBusinessID,
		"YELLOW_CARD_BUSINESS_NAME": ycBusinessName,
		"ADMIN_PUBLIC_KEY":          adminPublicKey,
		"USDC_ISSUER":               usdcIssuer,
		"CONTRACT_ID":               contractID,
		"USSD_DIAL_STRING":          ussdDialString,
	}

	if migrateUser := os.Getenv("DB_MIGRATE_USER"); migrateUser != "" {
		delete(required, "DB_PASSWORD")
		required["DB_MIGRATE_PASSWORD"] = getenv("DB_MIGRATE_PASSWORD")
	}

	if keysCfg.Source == KeySourceEnv {
		required["TREASURY_SECRET_KEY"] = treasurySecretKey
		required["SERVER_SECRET_KEY"] = serverSecretKey
	}

	// Loop and check for empty values
	for key, value := range required {
		if value == "" {
			return nil, fmt.Errorf("environment variable %s is required but not set", key)
		}
	}

	redisDBNum, err := envNonNegativeInt("REDIS_DB_NUMBER")
	if err != nil {
		return nil, err
	}
	idempotencyTTL, err := envSeconds("REDIS_IDEMPOTENCY_TTL")
	if err != nil {
		return nil, err
	}
	idempotencyTTL = firstNonZeroDuration(idempotencyTTL, 24*time.Hour)
	ussdSessionTimeout, err := envSeconds("USSD_SESSION_TIMEOUT")
	if err != nil {
		return nil, err
	}
	ussdSessionTimeout = firstNonZeroDuration(ussdSessionTimeout, 5*time.Minute)
	pinLockout, err := envSeconds("PIN_LOCKOUT_SECONDS")
	if err != nil {
		return nil, err
	}
	pinLockout = firstNonZeroDuration(pinLockout, 15*time.Minute)

	ycBaseURL := firstNonEmpty(os.Getenv("YELLOW_CARD_BASE_URL"), os.Getenv("YELLOWCARD_BASE_URL"))
	if ycBaseURL == "" {
		ycBaseURL = "https://sandbox.api.yellowcard.io/business"
	}

	chipperMethodCodes, err := parseMethodCodes(os.Getenv("CHIPPER_METHOD_CODES"))
	if err != nil {
		return nil, err
	}
	floatAlert, floatAlertSet, err := parseFloatAlert(os.Getenv("CHIPPER_FLOAT_ALERT_USDC"))
	if err != nil {
		return nil, err
	}
	var chipperFloat *decimal.Decimal
	if floatAlertSet {
		chipperFloat = &floatAlert
	}
	chipperReconcile, err := envSeconds("CHIPPER_FEE_RECONCILE_INTERVAL")
	if err != nil {
		return nil, err
	}
	chipperWatch, err := envSeconds("CHIPPER_COLLECTION_WATCH_INTERVAL")
	if err != nil {
		return nil, err
	}
	var chipperFees *chipper.FeeSchedule
	if raw := os.Getenv("CHIPPER_FEE_SCHEDULE"); raw != "" {
		if chipperFees, err = chipper.ParseFeeSchedule(raw); err != nil {
			return nil, fmt.Errorf("CHIPPER_FEE_SCHEDULE: %w", err)
		}
	}

	fonbnkBaseURL := os.Getenv("FONBNK_BASE_URL")
	if fonbnkBaseURL == "" {
		if serverEnvironment == "production" && fonbnkClientID != "" {
			return nil, fmt.Errorf("FONBNK_BASE_URL must be set in production; the default is the Fonbnk sandbox")
		}
		fonbnkBaseURL = "https://sandbox-api.fonbnk.com"
	}

	mobileSandboxMode, err := strconv.ParseBool(os.Getenv("AT_SANDBOX_MODE"))
	if err != nil {
		return nil, fmt.Errorf("error parsing Africa's Talking sandbox mode: %w", err)
	}

	mobileBaseURL := os.Getenv("AT_BASE_URL")
	if mobileBaseURL == "" && mobileSandboxMode {
		mobileBaseURL = "https://api.sandbox.africastalking.com/version1"
	} else if mobileBaseURL == "" {
		mobileBaseURL = "https://api.africastalking.com/version1"
	}

	smsProvider := strings.ToLower(strings.TrimSpace(os.Getenv("SMS_PROVIDER")))
	if smsProvider == "" {
		smsProvider = SMSProviderAfricasTalking
	}
	mobileSasaTimeout, err := envSeconds("MOBILESASA_HTTP_TIMEOUT")
	if err != nil {
		return nil, err
	}

	mobileSenderID := os.Getenv("AT_SENDER_ID")
	mobileShortcode := os.Getenv("AT_SHORTCODE")

	// Left zero when unset so the adapter applies its own default rather than
	// config duplicating the value.
	mobileHTTPTimeout, err := envSeconds("AT_HTTP_TIMEOUT")
	if err != nil {
		return nil, err
	}

	// Determine network passphrase based on environment
	networkPassphrase := network.PublicNetworkPassphrase
	if serverEnvironment == "development" {
		networkPassphrase = network.TestNetworkPassphrase
	}

	portalBaseURL := strings.TrimRight(os.Getenv("PORTAL_BASE_URL"), "/")
	if portalBaseURL == "" {
		portalBaseURL = "https://portal.shambarecords.com"
		if networkPassphrase == network.TestNetworkPassphrase {
			portalBaseURL = "https://portal-testnet.shambarecords.com"
		}
	}

	// Multi-Signature Configuration
	enableMultiSig, err := strconv.ParseBool(os.Getenv("ENABLE_MULTI_SIG"))
	if err != nil {
		return nil, fmt.Errorf("error parsing multi-sig enablement: %w", err)
	}

	multiSigLowThreshold, err := strconv.ParseUint(os.Getenv("MULTI_SIG_LOW_THRESHOLD"), 10, 8)
	if err != nil {
		return nil, fmt.Errorf("error parsing multi-sig low threshold: %w", err)
	}

	multiSigMediumThreshold, err := strconv.ParseUint(os.Getenv("MULTI_SIG_MEDIUM_THRESHOLD"), 10, 8)
	if err != nil {
		return nil, fmt.Errorf("error parsing multi-sig medium threshold: %w", err)
	}

	multiSigHighThreshold, err := strconv.ParseUint(os.Getenv("MULTI_SIG_HIGH_THRESHOLD"), 10, 8)
	if err != nil {
		return nil, fmt.Errorf("error parsing multi-sig high threshold: %w", err)
	}

	if usdcIssuer != "" {
		_, err := keypair.ParseAddress(usdcIssuer)
		if err != nil {
			return nil, fmt.Errorf("invalid USDC_ISSUER: %w", err)
		}
	}

	reserveAddress := strings.TrimSpace(os.Getenv("RESERVE_ADDRESS"))
	if reserveAddress != "" {
		if !strkey.IsValidEd25519PublicKey(reserveAddress) {
			return nil, fmt.Errorf("RESERVE_ADDRESS must be a G... account address")
		}
		if reserveAddress == addressFromSeed(treasurySecretKey) {
			return nil, fmt.Errorf("RESERVE_ADDRESS must differ from the treasury account")
		}
	}

	if err := validateUSDCIssuerAlignment(mgUSDCIssuer, usdcIssuer); err != nil {
		return nil, err
	}

	if err := loanref.ValidatePrefix(loanRefPrefix); err != nil {
		return nil, fmt.Errorf("LOAN_REFERENCE_PREFIX: %w", err)
	}

	if treasurySecretKey != "" {
		_, err := keypair.ParseFull(treasurySecretKey)
		if err != nil {
			return nil, fmt.Errorf("invalid treasury secret key: %w,", err)
		}
	}

	if !strkey.IsValidEd25519PublicKey(adminPublicKey) {
		return nil, fmt.Errorf("ADMIN_PUBLIC_KEY must be a G... account address")
	}

	if serverSecretKey != "" {
		_, err := keypair.ParseFull(serverSecretKey)
		if err != nil {
			return nil, fmt.Errorf("invalid server secret key: %w", err)
		}
	}

	if serverSecretKey != "" && addressFromSeed(serverSecretKey) == adminPublicKey {
		return nil, fmt.Errorf("SERVER_SECRET_KEY must not be the admin key")
	}

	if contractID != "" {
		isValid := strkey.IsValidContractAddress(contractID)
		if !isValid {
			return nil, fmt.Errorf("invalid contract address: %w", err)
		}
	}

	ellipticAPIKey := getenv("ELLIPTIC_API_KEY")
	ellipticAPISecret := getenv("ELLIPTIC_API_SECRET")
	ellipticBaseURL := os.Getenv("ELLIPTIC_BASE_URL")
	screeningValidity, err := envSeconds("COMPLIANCE_SCREENING_VALIDITY")
	if err != nil {
		return nil, err
	}
	complianceRoleSecretKey := os.Getenv("COMPLIANCE_ROLE_SECRET_KEY")
	if complianceRoleSecretKey != "" {
		if _, err := keypair.ParseFull(complianceRoleSecretKey); err != nil {
			return nil, fmt.Errorf("invalid compliance role secret key: %w", err)
		}
		if addressFromSeed(complianceRoleSecretKey) == adminPublicKey || complianceRoleSecretKey == treasurySecretKey {
			return nil, fmt.Errorf("COMPLIANCE_ROLE_SECRET_KEY must differ from the admin and treasury keys")
		}
	}
	onchainWriterInterval, err := envSeconds("COMPLIANCE_ONCHAIN_WRITER_INTERVAL")
	if err != nil {
		return nil, err
	}
	rescreenSweepInterval, err := envSeconds("COMPLIANCE_RESCREEN_SWEEP_INTERVAL")
	if err != nil {
		return nil, err
	}
	screening := ComplianceConfig{
		MerkleAPIKey:        getenv("MERKLE_API_KEY"),
		MerkleBaseURL:       os.Getenv("MERKLE_BASE_URL"),
		MerkleWebhookSecret: getenv("MERKLE_WEBHOOK_SECRET"),
		DiditAPIKey:         getenv("DIDIT_API_KEY"),
		DiditBaseURL:        os.Getenv("DIDIT_BASE_URL"),
		DiditKYBWorkflowID:  os.Getenv("DIDIT_KYB_WORKFLOW_ID"),
		DiditWebhookSecret:  getenv("DIDIT_WEBHOOK_SECRET"),
	}
	for _, f := range []struct {
		key    string
		dst    *int
		lo, hi int
	}{
		{"MERKLE_REVIEW_LEVEL", &screening.MerkleReviewLevel, 1, 5},
		{"MERKLE_REJECT_LEVEL", &screening.MerkleRejectLevel, 1, 5},
		{"DIDIT_REVIEW_SCORE", &screening.DiditReviewScore, 1, 100},
		{"DIDIT_REJECT_SCORE", &screening.DiditRejectScore, 1, 100},
	} {
		v, err := envPositiveInt(f.key)
		if err != nil {
			return nil, err
		}
		if err := levelInRange(f.key, v, f.lo, f.hi); err != nil {
			return nil, err
		}
		*f.dst = v
	}
	if screening.ScreeningProviders, err = screeningProviders(); err != nil {
		return nil, err
	}

	attestationAllowMainnet, err := envBool("ATTESTATION_ALLOW_MAINNET")
	if err != nil {
		return nil, err
	}

	// Return the populated config struct
	return &Config{
		Postgres: PostgresConfig{
			Host:            dbHost,
			User:            dbUser,
			Password:        dbPassword,
			DBName:          dbName,
			Port:            dbPort,
			SSLMode:         dbSSLMode,
			TimeZone:        dbTimeZone,
			MigrateUser:     os.Getenv("DB_MIGRATE_USER"),
			MigratePassword: getenv("DB_MIGRATE_PASSWORD"),
		},
		Redis: RedisConfig{
			Host:           redisHost,
			Port:           redisPort,
			Password:       redisPassword,
			DBNumber:       redisDBNum,
			IdempotencyTTL: idempotencyTTL,
		},
		Server: ServerConfig{
			ServerEnvironment: serverEnvironment,
			ServerHost:        serverHost,
			CoreServerPort:    coreServerPort,
			CreditServerPort:  creditServerPort,
			PublicBaseURL:     strings.TrimRight(os.Getenv("PUBLIC_BASE_URL"), "/"),
			PortalBaseURL:     portalBaseURL,
			TrustedProxyCIDRs: splitEnv("TRUSTED_PROXY_CIDRS", ","),
		},
		Shortener: ShortenerConfig{
			APIKey:             getenv("DUB_API_KEY"),
			BaseURL:            strings.TrimRight(os.Getenv("DUB_API_URL"), "/"),
			Domain:             os.Getenv("DUB_DOMAIN"),
			PreviewTitle:       os.Getenv("DUB_PREVIEW_TITLE"),
			PreviewDescription: os.Getenv("DUB_PREVIEW_DESCRIPTION"),
			ImagePreviewURL:    os.Getenv("DUB_IMAGE_PREVIEW_URL"),
		},
		Stellar: StellarConfig{
			RpcURL:                  stellarRpcURL,
			TreasurySecretKey:       treasurySecretKey,
			AdminPublicKey:          adminPublicKey,
			ServerSecretKey:         serverSecretKey,
			NetworkPassphrase:       networkPassphrase,
			EnableMultiSig:          enableMultiSig,
			MultiSigLowThreshold:    uint32(multiSigLowThreshold),
			MultiSigMediumThreshold: uint32(multiSigMediumThreshold),
			MultiSigHighThreshold:   uint32(multiSigHighThreshold),
			USDCIssuer:              usdcIssuer,
			ContractID:              contractID,
			AccountIndexBase:        accountIndexBase,
			VaultWatchInterval:      firstNonZeroDuration(vaultWatchInterval, 5*time.Minute),

			ReserveAddress:              reserveAddress,
			VaultRepayMaxAttempts:       firstNonZeroInt(vaultRepayMaxAttempts, 5),
			VaultRepaySettlementWindow:  firstNonZeroDuration(vaultRepayWindow, time.Hour),
			VaultRepayRetryBackoff:      firstNonZeroDuration(vaultRepayBackoff, time.Hour),
			VaultRepayReconcileInterval: firstNonZeroDuration(vaultRepayInterval, 10*time.Minute),

			AccountHealMaxAttempts:  firstNonZeroInt(accountHealMaxAttempts, 5),
			AccountHealRetryAfter:   firstNonZeroDuration(accountHealRetryAfter, 15*time.Minute),
			AccountHealRetryBackoff: firstNonZeroDuration(accountHealBackoff, time.Hour),
			AccountHealPendingAfter: firstNonZeroDuration(accountHealPendingAfter, 15*time.Minute),
			AccountHealInterval:     firstNonZeroDuration(accountHealInterval, 10*time.Minute),
		},
		Payments: PaymentsConfig{
			EntryFXBufferPct:          entryFXBuffer,
			EnableProviderRelaySwitch: enableRelaySwitch,
			RepaymentRail:             repaymentRail,
			RoundAnchorAmounts:        roundAnchor,
			MobileMoneyBorrow:         mobileMoneyBorrow,
			LoanReferencePrefix:       loanRefPrefix,
			Mpesa: MpesaConfig{
				ConsumerKey:           mpesaConsumerKey,
				ConsumerSecret:        mpesaConsumerSecret,
				CollectionShortcode:   uint(mpesaCollectionShortcode),
				DisbursementShortcode: uint(mpesaDisbursementShortcode),
				Passkey:               mpesaPasskey,
				InitiatorName:         mpesaInitiatorName,
				InitiatorPassword:     mpesaInitiatorPassword,
				CallbackBaseURL:       mpesaCallbackBaseURL,
				CallbackSlug:          mpesaCallbackSlug,
				CallbackAllowedCIDRs:  mpesaAllowedCIDRs,
				STKPollInterval:       firstNonZeroDuration(mpesaSTKPollInterval, 5*time.Second),
				STKMaxAttempts:        firstNonZeroInt(mpesaSTKMaxAttempts, 3),
				ReferencePrefix:       loanRefPrefix,
				PromptAmountKES:       mpesaPromptAmount,

				SettlementMode:         mpesaSettlementMode,
				NumberValidationPolicy: mpesaNumberValidationPolicy,

				PullSweepInterval:    firstNonZeroDuration(mpesaPullSweepInterval, 10*time.Minute),
				BalancePollInterval:  firstNonZeroDuration(mpesaBalancePollInterval, time.Hour),
				PaybillSweepInterval: firstNonZeroDuration(mpesaPaybillSweepInterval, time.Minute),

				CollectionBalanceFloorKES:   mpesaCollectionFloor,
				DisbursementBalanceFloorKES: mpesaDisbursementFloor,

				HakikishaUsername:   os.Getenv("MPESA_HAKIKISHA_USERNAME"),
				HakikishaPassword:   getenv("MPESA_HAKIKISHA_PASSWORD"),
				HakikishaSigningKey: getenv("MPESA_HAKIKISHA_SIGNING_KEY"),
			},
			Airtel: AirtelConfig{
				ClientID:             os.Getenv("AIRTEL_CLIENT_ID"),
				ClientSecret:         getenv("AIRTEL_CLIENT_SECRET"),
				EnableSwitch:         airtelSwitch,
				Environment:          airtelEnvironment,
				Country:              airtelCountry,
				Currency:             airtelCurrency,
				SigningEnabled:       os.Getenv("AIRTEL_SIGNING_ENABLED") == "true",
				CallbackHMACKey:      getenv("AIRTEL_CALLBACK_HMAC_KEY"),
				CallbackBaseURL:      os.Getenv("AIRTEL_CALLBACK_BASE_URL"),
				CallbackSlug:         getenv("AIRTEL_CALLBACK_SLUG"),
				CallbackAllowedCIDRs: splitEnv("AIRTEL_CALLBACK_ALLOWED_CIDRS", ","),
				EnquiryDelay:         firstNonZeroDuration(airtelEnquiryDelay, EnquiryDelayFloor),
				PollInterval:         firstNonZeroDuration(airtelPollInterval, time.Minute),
				MaxAttempts:          firstNonZeroInt(airtelMaxAttempts, 5),
				SummarySweepInterval: firstNonZeroDuration(airtelSummarySweepInterval, 10*time.Minute),
				ReferencePrefix:      loanRefPrefix,
				PromptAmountKES:      airtelPromptAmount,
				SettlementMode:       airtelSettlementMode,
			},
			YellowCard: YellowCardConfig{
				PublicKey:    ycPublicKey,
				SecretKey:    ycSecretKey,
				BaseURL:      ycBaseURL,
				BusinessID:   ycBusinessID,
				BusinessName: ycBusinessName,
			},
			Fonbnk: FonbnkConfig{
				ClientID:      fonbnkClientID,
				ClientSecret:  fonbnkClientSecret,
				BaseURL:       fonbnkBaseURL,
				WebhookSecret: getenv("FONBNK_WEBHOOK_SECRET"),
			},
			Chipper: ChipperConfig{
				APIKey:               getenv("CHIPPER_API_KEY"),
				BaseURL:              firstNonEmpty(os.Getenv("CHIPPER_BASE_URL"), chipper.SandboxBaseURL),
				WebhookSecret:        getenv("CHIPPER_WEBHOOK_SECRET"),
				DepositAddress:       os.Getenv("CHIPPER_DEPOSIT_ADDRESS"),
				DepositMemo:          os.Getenv("CHIPPER_DEPOSIT_MEMO"),
				MethodCodes:          chipperMethodCodes,
				FeeSchedule:          chipperFees,
				FloatAlertUSDC:       chipperFloat,
				FeeReconcileInterval: firstNonZeroDuration(chipperReconcile, 24*time.Hour),

				CollectionWatchInterval: firstNonZeroDuration(chipperWatch, 6*time.Hour),
			},
			MoneyGram: MoneyGramConfig{
				HomeDomain:        mgHomeDomain,
				ServerSigningKey:  mgServerSigningKey,
				NetworkPassphrase: networkPassphrase, // share with StellarConfig — must match anchor's TOML
				USDCIssuer:        firstNonEmpty(mgUSDCIssuer, usdcIssuer),
				TransferServerURL: mgTransferServerURL,
				ClientID:          mgClientID,
				ClientSecret:      mgClientSecret,
				OAuthURL:          mgOAuthURL,
				FXRateURL:         mgFXRateURL,
				AuthSecret:        firstNonEmpty(mgAuthSecret, treasurySecretKey),
				FundsSecret:       firstNonEmpty(mgFundsSecret, treasurySecretKey),

				FXEntryBufferPct:         mgFXBuffer,
				FXEntryBufferPctFallback: mgFXBufferFallback,

				RepaymentWindow:          repaymentWindow,
				RepaymentPollInterval:    repaymentPollInterval,
				RepaymentReminderBefore:  repaymentReminderBefore,
				RepaymentVaultMaxAttempt: repaymentVaultMaxAttempts,

				RepaymentActiveBackoff:     repaymentActiveBackoff,
				RepaymentIdleBackoff:       repaymentIdleBackoff,
				RepaymentVaultRetryBackoff: repaymentVaultRetryBackoff,

				PollInterval:            mgPollInterval,
				PollMaxBatch:            mgPollMaxBatch,
				RefundSettleMaxAttempts: mgRefundMaxAttempts,
			},
		},
		Mobile: MobileConfig{
			AfricasTalking: AfricasTalkingConfig{
				Username:    mobileUsername,
				APIKey:      mobileAPIKey,
				BaseURL:     mobileBaseURL,
				SenderID:    mobileSenderID,
				Shortcode:   mobileShortcode,
				HTTPTimeout: mobileHTTPTimeout,
			},
			MobileSasa: MobileSasaConfig{
				APIToken:      getenv("MOBILESASA_API_TOKEN"),
				BaseURL:       os.Getenv("MOBILESASA_BASE_URL"),
				SenderID:      os.Getenv("MOBILESASA_SENDER_ID"),
				WebhookSecret: getenv("MOBILESASA_WEBHOOK_SECRET"),
				CallbackURL:   os.Getenv("MOBILESASA_CALLBACK_URL"),
				HTTPTimeout:   mobileSasaTimeout,
			},
			SMSProvider:       smsProvider,
			SessionTimeout:    ussdSessionTimeout,
			USSDDialString:    ussdDialString,
			USSDCallbackToken: getenv("USSD_CALLBACK_TOKEN"),
			SMSCallbackToken:  getenv("SMS_CALLBACK_TOKEN"),
			PilotAccessGate:   pilotAccessGate,
		},
		Auth: AuthConfig{
			JWTSecret:           jwtSecret,
			JWTExpiration:       time.Hour * 24,
			JWTRefreshWindow:    time.Hour * 1,
			ChallengeExpiration: time.Hour * 5,
			PINLockoutDuration:  pinLockout,
		},
		Compliance: ComplianceConfig{
			EllipticAPIKey:          ellipticAPIKey,
			EllipticAPISecret:       ellipticAPISecret,
			EllipticBaseURL:         ellipticBaseURL,
			ScreeningValidity:       screeningValidity,
			ComplianceRoleSecretKey: complianceRoleSecretKey,
			OnchainWriterInterval:   firstNonZeroDuration(onchainWriterInterval, time.Minute),
			RescreenSweepInterval:   firstNonZeroDuration(rescreenSweepInterval, time.Hour),
			ScreeningProviders:      screening.ScreeningProviders,
			MerkleAPIKey:            screening.MerkleAPIKey,
			MerkleBaseURL:           screening.MerkleBaseURL,
			MerkleReviewLevel:       screening.MerkleReviewLevel,
			MerkleRejectLevel:       screening.MerkleRejectLevel,
			MerkleWebhookSecret:     screening.MerkleWebhookSecret,
			DiditAPIKey:             screening.DiditAPIKey,
			DiditBaseURL:            screening.DiditBaseURL,
			DiditKYBWorkflowID:      screening.DiditKYBWorkflowID,
			DiditWebhookSecret:      screening.DiditWebhookSecret,
			DiditReviewScore:        screening.DiditReviewScore,
			DiditRejectScore:        screening.DiditRejectScore,
		},
		Attestation: AttestationConfig{
			Provider:              strings.ToLower(strings.TrimSpace(os.Getenv("ATTESTATION_PROVIDER"))),
			AllowMainnet:          attestationAllowMainnet,
			RefKey:                getenv("ATTESTATION_REF_KEY"),
			NiriumAuditURL:        os.Getenv("NIRIUM_AUDIT_URL"),
			NiriumRecordSecretKey: os.Getenv("NIRIUM_RECORD_SECRET_KEY"),
		},
		Keys: keysCfg,
	}, nil
}

// envBool reads a boolean, false when unset. Unlike the multi-sig flags this
// does not fail on an empty value, so adding it breaks no existing deployment.
func envBool(key string) (bool, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return false, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("error parsing %s: expected a boolean, got %q", key, raw)
	}
	return v, nil
}

// envBoolDefault reads a boolean, def when unset.
func envBoolDefault(key string, def bool) (bool, error) {
	if os.Getenv(key) == "" {
		return def, nil
	}
	return envBool(key)
}

func envSeconds(key string) (time.Duration, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return 0, nil
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs <= 0 {
		return 0, fmt.Errorf("error parsing %s: expected a positive number of seconds, got %q", key, raw)
	}
	return time.Duration(secs) * time.Second, nil
}

// envPositiveInt reads a bare positive integer, zero when unset.
func envPositiveInt(key string) (int, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("error parsing %s: expected a positive integer, got %q", key, raw)
	}
	return n, nil
}

// splitEnv splits a comma-separated list, trimming blanks.
func splitEnv(key, sep string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, sep)
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// envNonNegativeInt reads a bare non-negative integer, zero when unset.
func envNonNegativeInt(key string) (int, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("error parsing %s: expected a non-negative integer, got %q", key, raw)
	}
	return n, nil
}

// envNonNegativeInt64 reads a bare non-negative integer, zero when unset.
func envNonNegativeInt64(key string) (int64, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("error parsing %s: expected a non-negative integer, got %q", key, raw)
	}
	return n, nil
}

// envFraction reads a fraction in [0,1] — 0.01 being 1 % — and returns nil
// when unset. A pointer rather than a bare float because zero is a meaningful
// value here (no buffer) and must stay distinguishable from "not configured".
func envFraction(key string) (*float64, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil, nil
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || f < 0 || f > 1 {
		return nil, fmt.Errorf("error parsing %s: expected a fraction between 0 and 1, got %q", key, raw)
	}
	return &f, nil
}

// firstNonEmpty returns the first non-empty argument, or "" if all are empty.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// Validate checks that all fields required to construct a working MoneyGram
// client are set.
//
// Validate intentionally does not require REST API credentials (ClientID /
// ClientSecret / OAuthURL / FXRateURL): the SEP-1/10/24 anchor flow can run
// without them, and those credentials are gated on Open Q #6 confirming MG
// issues REST API access to Ramps partners.
func (c *MoneyGramConfig) Validate() error {
	missing := []string{}
	if c.HomeDomain == "" {
		missing = append(missing, "MONEYGRAM_HOME_DOMAIN")
	}
	if c.ServerSigningKey == "" {
		missing = append(missing, "MONEYGRAM_SERVER_SIGNING_KEY")
	}
	if c.NetworkPassphrase == "" {
		missing = append(missing, "STELLAR network passphrase (set on StellarConfig)")
	}
	if c.USDCIssuer == "" {
		missing = append(missing, "MONEYGRAM_USDC_ISSUER or USDC_ISSUER")
	}
	if len(missing) > 0 {
		return fmt.Errorf("moneygram config missing required values: %s", strings.Join(missing, ", "))
	}
	return nil
}

// HasRESTCredentials reports whether the REST API credentials are populated.
// Callers should fall back to YC for FX rates when this returns false.
func (c *MoneyGramConfig) HasRESTCredentials() bool {
	return c.ClientID != "" && c.ClientSecret != "" && c.OAuthURL != "" && c.FXRateURL != ""
}

// validateUSDCIssuerAlignment rejects a MoneyGram issuer override that names a
// different asset from the vault's.
func validateUSDCIssuerAlignment(moneygramIssuer, stellarIssuer string) error {
	if moneygramIssuer == "" || stellarIssuer == "" {
		return nil
	}
	if moneygramIssuer != stellarIssuer {
		return fmt.Errorf(
			"MONEYGRAM_USDC_ISSUER (%s) must equal USDC_ISSUER (%s): the vault only accepts the latter",
			moneygramIssuer, stellarIssuer)
	}
	return nil
}

// MpesaConfig holds the Safaricom Daraja integration settings. Builder-injected:
// the platform ships no production shortcode, and the callback path must not be
// guessable.
type MpesaConfig struct {
	// ConsumerKey and ConsumerSecret sign the access-token mint.
	ConsumerKey    string
	ConsumerSecret string

	// CollectionShortcode receives C2B and M-Pesa Express payments.
	CollectionShortcode uint

	// DisbursementShortcode funds payouts and is the PartyA of balance and
	// reversal queries against the payout side.
	DisbursementShortcode uint

	// Passkey signs the M-Pesa Express password.
	Passkey string

	// InitiatorName and InitiatorPassword are the M-PESA API operator.
	InitiatorName     string
	InitiatorPassword string

	// CallbackBaseURL is the public base the result and validation URLs are
	// built from — the bare host, with no path prefix; the /api/v1 segment is
	// added where the URL is built. Through the OutRay tunnel on testnet; an
	// owned domain later.
	CallbackBaseURL string

	// CallbackSlug is the unguessable path segment the callback URLs hang off.
	// Daraja signs nothing, so an attacker who learns the path can post forged
	// confirmations; the slug is the only thing making that path non-obvious.
	CallbackSlug string

	// CallbackAllowedCIDRs is the Safaricom egress range, enforced on the
	// callback group in production. Log-only when empty.
	CallbackAllowedCIDRs []string

	// STKPollInterval bounds how often the poller asks Daraja about a pending
	// prompt.
	STKPollInterval time.Duration

	// STKMaxAttempts is how many poll rounds a pending prompt gets before a
	// human is told, not how long the borrower has.
	STKMaxAttempts int

	// ReferencePrefix is the loan-reference namespace the C2B validator checks
	// against. It must equal PaymentsConfig.LoanReferencePrefix, and it is
	// loaded from the same LOAN_REFERENCE_PREFIX variable.
	ReferencePrefix string

	// PromptAmountKES overrides the STK prompt amount with a fixed whole-KES
	// figure instead of the quoted payoff. Daraja's sandbox has no simulator,
	// so on a sandbox deployment a real handset must be charged a real
	// (tiny) amount to exercise the rail. From MPESA_PROMPT_AMOUNT_KES;
	// zero means use the quoted payoff. Setting it in production is a boot
	// error.
	PromptAmountKES int

	// SettlementMode decides how KES collected on the paybill becomes USDC.
	//
	// "otc" is the deployed model: the float is converted at a desk and
	// deposited to treasury by hand, and cmd/mpesa-settle writes the vault leg
	// once it lands. "provider_sweep" — B2B-sweeping the float to an on-ramp's
	// own paybill — is named here because the choice is real, but it is not
	// built, so it is rejected at boot rather than silently behaving as "otc".
	SettlementMode string

	// NumberValidationPolicy decides whether an STK payer's MSISDN is checked
	// against their national ID. Advisory records the verdict and blocks
	// nobody; enforcing is accepted here but not yet acted on.
	NumberValidationPolicy mpesa.ValidationPolicy

	// PullSweepInterval is how often the Pull reconciler walks the settled
	// window. Daraja keeps 48 hours, so anything well inside that is safe.
	PullSweepInterval time.Duration

	// BalancePollInterval is how often the shortcode balances are asked for.
	// An ops signal, not a latency-sensitive one.
	BalancePollInterval time.Duration

	// PaybillSweepInterval is how often the paybill repayment sweep converts
	// newly-confirmed mpesa_transactions rows into repayment progress. Short
	// by default — a borrower who just paid should not wait long to see it
	// reflected, matching the on-chain writer's own "fast path" reasoning.
	PaybillSweepInterval time.Duration

	// CollectionBalanceFloorKES and DisbursementBalanceFloorKES are the
	// whole-KES levels below which a parsed balance is alerted on. Optional;
	// zero disables the alert for that shortcode.
	CollectionBalanceFloorKES   int
	DisbursementBalanceFloorKES int

	// HakikishaUsername and HakikishaPassword are the client-credentials pair
	// Safaricom authenticates with to ask us to name an account. Plaintext
	// from the environment, as InitiatorPassword and ConsumerSecret already
	// are.
	HakikishaUsername string
	HakikishaPassword string

	// HakikishaSigningKey signs the short-lived token that endpoint issues. It
	// is deliberately not the admin JWT key: the two token families share no
	// claim shape and must not be interchangeable.
	HakikishaSigningKey string
}

// DarajaCallbackURL builds one callback URL under this config's registered
// slug — the same shape DarajaCallbackController.Register mounts routes at
// (pkg/controllers/daraja_callback_controller.go) and cmd/mpesa-register
// used privately before this was exported. suffix is the route's own path,
// e.g. "balance/result" or "reversal/timeout" — no leading slash.
func (c MpesaConfig) DarajaCallbackURL(suffix string) string {
	return strings.TrimRight(c.CallbackBaseURL, "/") + "/api/v1/callbacks/daraja/" + c.CallbackSlug + "/" + suffix
}

// The settlement modes MPESA_SETTLEMENT_MODE accepts.
const (
	// MpesaSettlementOTC converts the KES float at a desk and deposits the
	// USDC to treasury by hand. cmd/mpesa-settle writes the vault leg.
	MpesaSettlementOTC = "otc"

	// MpesaSettlementProviderSweep would B2B the float to an on-ramp's own
	// paybill. Not implemented; naming it is not the same as offering it.
	MpesaSettlementProviderSweep = "provider_sweep"
)

// Validate checks the M-Pesa settings, requiring in production what may be
// absent in development.
//
// The split is deliberate and mirrors the callback controller's own allowlist
// rule: a sandbox deployment runs with half of this unset and should boot, but
// a production one missing a callback slug or an egress allowlist is a
// misconfiguration that would silently accept forged callbacks.
func (c *MpesaConfig) Validate(serverEnv string) error {
	// Empty means "unset", which New() resolves to the documented default.
	// Validate agrees with it rather than rejecting a config that New() would
	// happily have produced.
	if c.SettlementMode != "" && c.SettlementMode != MpesaSettlementOTC && c.SettlementMode != MpesaSettlementProviderSweep {
		return fmt.Errorf("MPESA_SETTLEMENT_MODE must be %q or %q, got %q",
			MpesaSettlementOTC, MpesaSettlementProviderSweep, c.SettlementMode)
	}
	// Not a production-only check. Selecting an unbuilt settlement mode is
	// wrong everywhere, and failing only in production would let it pass
	// review on a sandbox deploy.
	if c.SettlementMode == MpesaSettlementProviderSweep {
		return fmt.Errorf("MPESA_SETTLEMENT_MODE %q is not implemented; the KES float is settled by the OTC desk via cmd/mpesa-settle",
			MpesaSettlementProviderSweep)
	}

	switch c.NumberValidationPolicy {
	case "", mpesa.ValidationDisabled, mpesa.ValidationAdvisory, mpesa.ValidationEnforcing:
	default:
		return fmt.Errorf("MPESA_NUMBER_VALIDATION_POLICY must be one of %q, %q or %q, got %q",
			mpesa.ValidationDisabled, mpesa.ValidationAdvisory, mpesa.ValidationEnforcing, c.NumberValidationPolicy)
	}

	// The callback base is checked whenever it is set, in every environment:
	// a URL Daraja will reject is worth catching at boot rather than at the
	// first registration call.
	if c.CallbackBaseURL != "" {
		if err := mpesa.AssertCallbackURL(c.CallbackBaseURL); err != nil {
			return fmt.Errorf("MPESA_CALLBACK_BASE_URL is not usable as a Daraja callback: %w", err)
		}
		// AssertCallbackURL allows http:// because Daraja's blocklist does not
		// forbid it. Safaricom posts real payment notifications here, so we do.
		if !strings.HasPrefix(c.CallbackBaseURL, "https://") {
			return fmt.Errorf("MPESA_CALLBACK_BASE_URL must be https")
		}
	}

	if serverEnv != "production" {
		return nil
	}

	missing := []string{}
	if c.Passkey == "" {
		missing = append(missing, "MPESA_PASSKEY")
	}
	if c.InitiatorName == "" {
		missing = append(missing, "MPESA_INITIATOR_NAME")
	}
	if c.InitiatorPassword == "" {
		missing = append(missing, "MPESA_INITIATOR_PASSWORD")
	}
	if c.CallbackSlug == "" {
		missing = append(missing, "MPESA_CALLBACK_SLUG")
	}
	if len(c.CallbackAllowedCIDRs) == 0 {
		missing = append(missing, "MPESA_CALLBACK_ALLOWED_CIDRS")
	}
	if len(missing) > 0 {
		return fmt.Errorf("mpesa config missing required values: %s", strings.Join(missing, ", "))
	}

	// Shortcodes are five to seven digits. A zero here means the environment
	// variable was absent or unparseable, which ParseUint swallowed.
	if c.CollectionShortcode < 10000 || c.CollectionShortcode > 9999999 {
		return fmt.Errorf("MPESA_COLLECTION_SHORTCODE must be a 5-7 digit shortcode, got %d", c.CollectionShortcode)
	}
	return nil
}

// AirtelConfig carries the Airtel Money (Kenya) cash-in settings.
//
// It is a sibling of MpesaConfig rather than a generalisation of it. The two
// rails disagree about token lifetime, MSISDN format, callback authenticity
// and what a receipt is, and a shared struct would have to carry the union of
// both vocabularies with half of it inapplicable at any moment.
type AirtelConfig struct {
	// ClientID and ClientSecret are the consumer key and secret from the
	// application's Keys section, issued per environment. A non-empty
	// ClientID is the gate every Airtel code path is wired behind.
	ClientID     string
	ClientSecret string

	// EnableSwitch offers the rail to borrowers for new repayments. Off hides it
	// from the repay menu while the pollers and callback keep settling any
	// repayment already in flight. From ENABLE_AIRTEL_MONEY_SWITCH; unset is
	// off.
	EnableSwitch bool

	// Environment selects the Airtel deployment: staging or production.
	Environment airtel.Environment

	// Country and Currency populate the X-Country and X-Currency headers.
	Country  string
	Currency string

	// SigningEnabled turns on Collection v2 message signing. It must match
	// the per-application toggle under Airtel's Settings, Security: signing
	// a payload the gateway does not expect fails exactly as loudly as not
	// signing one it does.
	SigningEnabled bool

	// CallbackHMACKey is the private key from Application Settings, used to
	// recompute a callback's hash. Empty disables verification, which is
	// only correct when callback authentication is off at Airtel's end.
	CallbackHMACKey string

	// CallbackBaseURL is the public base the callback URL is built from —
	// the bare host, with no path prefix.
	CallbackBaseURL string

	// CallbackSlug is the unguessable path segment the callback URL hangs
	// off. Unlike Daraja, Airtel can sign its callbacks, but the signature is
	// optional and configured at their end, so the slug remains a control
	// rather than a nicety.
	CallbackSlug string

	// CallbackAllowedCIDRs is Airtel's egress range, enforced on the callback
	// group in production. Log-only when empty.
	//
	// Airtel does not publish this list. Until their support supplies it,
	// production is blocked on it in the same way Daraja's is.
	CallbackAllowedCIDRs []string

	// EnquiryDelay is the wait after a payment before the first enquiry.
	// Airtel documents three minutes; see EnquiryDelayFloor.
	EnquiryDelay time.Duration

	// PollInterval is how often an unresolved observation is re-enquired
	// after the first attempt.
	PollInterval time.Duration

	// MaxAttempts is how many enquiry rounds an unresolved observation gets
	// before a human is told, not how long the payer has.
	MaxAttempts int

	// SummarySweepInterval is how often the Transactions Summary reconciler
	// walks the settled window.
	SummarySweepInterval time.Duration

	// ReferencePrefix is the loan-reference namespace, loaded from the same
	// LOAN_REFERENCE_PREFIX variable as the M-Pesa rail.
	ReferencePrefix string

	// PromptAmountKES overrides the USSD push amount with a fixed whole-KES
	// figure instead of the quoted payoff, for exercising the rail against a
	// real handset on staging. Zero means use the quoted payoff. Setting it
	// in production is a boot error.
	PromptAmountKES int

	// SettlementMode decides how KES collected in the Airtel merchant wallet
	// becomes USDC. Only "otc" is built, matching the M-Pesa rail.
	SettlementMode string
}

// EnquiryDelayFloor is the wait Airtel documents between a Collection payment
// and the first enquiry about it.
const EnquiryDelayFloor = 3 * time.Minute

// The settlement modes AIRTEL_SETTLEMENT_MODE accepts.
const (
	// AirtelSettlementOTC converts the KES float at a desk and deposits the
	// USDC to treasury by hand, as the M-Pesa rail does.
	AirtelSettlementOTC = "otc"

	// AirtelSettlementDisbursement would sweep the float with Airtel's own
	// Disbursement product. Not implemented; naming it is not offering it.
	AirtelSettlementDisbursement = "disbursement"
)

// AirtelCallbackURL builds the callback URL under this config's slug — the
// same shape AirtelCallbackController.Register mounts its route at.
func (c AirtelConfig) AirtelCallbackURL() string {
	return strings.TrimRight(c.CallbackBaseURL, "/") + "/api/v1/callbacks/airtel/" + c.CallbackSlug + "/collection"
}

// Enabled reports whether the Airtel rail is configured at all. Every Airtel
// code path is wired behind it.
func (c AirtelConfig) Enabled() bool { return c.ClientID != "" && c.ClientSecret != "" }

// Enabled reports whether M-Pesa credentials are set.
func (c MpesaConfig) Enabled() bool { return c.ConsumerKey != "" && c.ConsumerSecret != "" }

// ValidateIfEnabled validates the config when Daraja is configured. Half a
// credential pair is an error rather than a quietly disabled rail.
func (c *MpesaConfig) ValidateIfEnabled(serverEnv string) error {
	if (c.ConsumerKey == "") != (c.ConsumerSecret == "") {
		return fmt.Errorf("MPESA_CONSUMER_KEY and MPESA_CONSUMER_SECRET must be set together")
	}
	if !c.Enabled() {
		return nil
	}
	return c.Validate(serverEnv)
}

// Enabled reports whether a MoneyGram anchor is configured.
func (c MoneyGramConfig) Enabled() bool { return c.HomeDomain != "" }

// Payment provider identifiers, matching the off-ramp and cash-in registries.
const (
	ProviderYellowCard = "yellowcard"
	ProviderFonbnk     = "fonbnk"
	ProviderChipper    = "chipper"
	ProviderMoneyGram  = "moneygram"
	ProviderMpesa      = "mpesa"
	ProviderAirtel     = "airtel"
)

// PaymentProviders lists every payment provider, in the order
// EnabledProviders reports them.
func PaymentProviders() []string {
	return []string{ProviderMoneyGram, ProviderYellowCard, ProviderFonbnk, ProviderChipper, ProviderMpesa, ProviderAirtel}
}

// EnabledProviders lists the configured payment providers. Anything absent
// is neither wired by the credit service nor shown in the admin portal.
func (c PaymentsConfig) EnabledProviders() []string {
	enabled := []string{}
	for _, p := range []struct {
		id string
		on bool
	}{
		{ProviderMoneyGram, c.MoneyGram.Enabled()},
		{ProviderYellowCard, c.YellowCard.Enabled()},
		{ProviderFonbnk, c.Fonbnk.Enabled()},
		{ProviderChipper, c.Chipper.Enabled()},
		{ProviderMpesa, c.Mpesa.Enabled()},
		{ProviderAirtel, c.Airtel.Enabled()},
	} {
		if p.on {
			enabled = append(enabled, p.id)
		}
	}
	return enabled
}

// ProviderEnabled reports whether one provider is configured.
func (c PaymentsConfig) ProviderEnabled(id string) bool {
	return slices.Contains(c.EnabledProviders(), id)
}

// Offered reports whether new repayments may use the rail: configured and
// switched on.
func (c AirtelConfig) Offered() bool { return c.Enabled() && c.EnableSwitch }

// Validate checks the Airtel settings, requiring in production what may be
// absent in development.
func (c *AirtelConfig) Validate(serverEnv string) error {
	if c.Environment != "" && !c.Environment.Valid() {
		return fmt.Errorf("AIRTEL_ENVIRONMENT must be %q or %q, got %q",
			airtel.EnvironmentStaging, airtel.EnvironmentProduction, c.Environment)
	}

	if c.SettlementMode != "" && c.SettlementMode != AirtelSettlementOTC && c.SettlementMode != AirtelSettlementDisbursement {
		return fmt.Errorf("AIRTEL_SETTLEMENT_MODE must be %q or %q, got %q",
			AirtelSettlementOTC, AirtelSettlementDisbursement, c.SettlementMode)
	}
	// Not a production-only check. Selecting an unbuilt settlement mode is
	// wrong everywhere, and failing only in production would let it pass
	// review on a staging deploy.
	if c.SettlementMode == AirtelSettlementDisbursement {
		return fmt.Errorf("AIRTEL_SETTLEMENT_MODE %q is not implemented; the KES float is settled by the OTC desk",
			AirtelSettlementDisbursement)
	}

	if c.CallbackBaseURL != "" && !strings.HasPrefix(c.CallbackBaseURL, "https://") {
		return fmt.Errorf("AIRTEL_CALLBACK_BASE_URL must be https")
	}

	// Enquiring sooner than Airtel's documented floor is allowed outside
	// production, where a three-minute wait makes the rail untestable by
	// hand. In production it is a misconfiguration: the early answer is
	// uninformative and every round costs a call.
	if c.EnquiryDelay > 0 && c.EnquiryDelay < EnquiryDelayFloor && serverEnv == "production" {
		return fmt.Errorf("AIRTEL_ENQUIRY_DELAY must be at least %s in production; Airtel documents that floor", EnquiryDelayFloor)
	}

	if serverEnv != "production" {
		return nil
	}

	// Everything below is production-only and applies only once the rail is
	// configured at all. An unconfigured rail is not a misconfigured one.
	if !c.Enabled() {
		return nil
	}

	missing := []string{}
	if c.CallbackSlug == "" {
		missing = append(missing, "AIRTEL_CALLBACK_SLUG")
	}
	if c.CallbackBaseURL == "" {
		missing = append(missing, "AIRTEL_CALLBACK_BASE_URL")
	}
	if len(c.CallbackAllowedCIDRs) == 0 {
		missing = append(missing, "AIRTEL_CALLBACK_ALLOWED_CIDRS")
	}
	if len(missing) > 0 {
		return fmt.Errorf("airtel config missing required values: %s", strings.Join(missing, ", "))
	}

	if c.Environment != airtel.EnvironmentProduction {
		return fmt.Errorf("AIRTEL_ENVIRONMENT must be %q on a production deployment", airtel.EnvironmentProduction)
	}
	return nil
}

func firstNonZeroDuration(v, fallback time.Duration) time.Duration {
	if v == 0 {
		return fallback
	}
	return v
}

func firstNonZeroInt(v, fallback int) int {
	if v == 0 {
		return fallback
	}
	return v
}

// addressFromSeed returns the account address of a secret seed, or
// "" if it does not parse.
func addressFromSeed(secret string) string {
	kp, err := keypair.ParseFull(secret)
	if err != nil {
		return ""
	}
	return kp.Address()
}

// Repayment rails.
const (
	RepaymentRailOperator = "operator"
	RepaymentRailChipper  = "chipper"
)

// RepaymentNetworks are the mobile money networks a borrower can repay from,
// as CHIPPER_METHOD_CODES names them.
var RepaymentNetworks = []string{"MPESA", "AIRTEL"}

func parseRepaymentRail(raw string) (string, error) {
	switch rail := strings.ToLower(strings.TrimSpace(raw)); rail {
	case "":
		return RepaymentRailOperator, nil
	case RepaymentRailOperator, RepaymentRailChipper:
		return rail, nil
	default:
		return "", fmt.Errorf("REPAYMENT_RAIL must be %q or %q, got %q", RepaymentRailOperator, RepaymentRailChipper, raw)
	}
}

func (p PaymentsConfig) hasCollectionFee(code string) bool {
	if p.Chipper.FeeSchedule == nil {
		return false
	}
	_, ok := p.Chipper.FeeSchedule.CollectionRule(code)
	return ok
}

// ChipperCollects reports whether Chipper collects repayments from momo,
// a network such as "MPESA".
func (p PaymentsConfig) ChipperCollects(momo string) bool {
	return p.RepaymentRail == RepaymentRailChipper && p.Chipper.MethodCodes[strings.ToUpper(momo)] != ""
}

// ValidateRepaymentRails refuses a rail whose provider is not configured.
func (p PaymentsConfig) ValidateRepaymentRails() error {
	if p.RepaymentRail != RepaymentRailChipper {
		return nil
	}
	if !p.Chipper.Enabled() {
		return errors.New("REPAYMENT_RAIL=chipper needs CHIPPER_API_KEY")
	}
	if !slices.ContainsFunc(RepaymentNetworks, p.ChipperCollects) {
		return fmt.Errorf("REPAYMENT_RAIL=chipper needs CHIPPER_METHOD_CODES to list one of %s", strings.Join(RepaymentNetworks, ", "))
	}
	for _, momo := range RepaymentNetworks {
		if !p.ChipperCollects(momo) {
			continue
		}
		if !p.hasCollectionFee(p.Chipper.MethodCodes[momo]) {
			return fmt.Errorf("REPAYMENT_RAIL=chipper needs a collections fee for %s in CHIPPER_FEE_SCHEDULE", p.Chipper.MethodCodes[momo])
		}
	}
	return nil
}
