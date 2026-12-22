package yellowcard

import "encoding/json"

// Channel represents a YellowCard payment channel such as bank transfer or mobile money.
type Channel struct {
	ID                      string                 `json:"id"`
	VendorID                string                 `json:"vendorId"`
	Country                 string                 `json:"country"`
	Currency                string                 `json:"currency"`
	CountryCurrency         string                 `json:"countryCurrency"`
	ChannelType             string                 `json:"channelType"`
	RampType                string                 `json:"rampType"`
	Status                  string                 `json:"status"`
	APIStatus               string                 `json:"apiStatus"`
	WidgetStatus            string                 `json:"widgetStatus"`
	SettlementType          string                 `json:"settlementType"`
	EstimatedSettlementTime int                    `json:"estimatedSettlementTime"`
	Min                     float64                `json:"min"`
	Max                     float64                `json:"max"`
	WidgetMin               float64                `json:"widgetMin,omitempty"`
	WidgetMax               float64                `json:"widgetMax,omitempty"`
	FeeLocal                float64                `json:"feeLocal"`
	FeeUSD                  float64                `json:"feeUSD"`
	Balancer                map[string]interface{} `json:"balancer,omitempty"`
	CreatedAt               string                 `json:"createdAt"`
	UpdatedAt               string                 `json:"updatedAt"`
}

// Network represents a bank or mobile money operator in the YellowCard system.
// The Code field is polymorphic: a plain string for MoMo networks (e.g. "M PESA")
// or a JSON object (branch-code map) for bank networks. Use CodeString() to safely
// extract the string form.
type Network struct {
	ID                       string          `json:"id"`
	Name                     string          `json:"name"`
	Code                     json.RawMessage `json:"code"`
	Country                  string          `json:"country"`
	Status                   string          `json:"status"`
	AccountNumberType        string          `json:"accountNumberType"`
	CountryAccountNumberType string          `json:"countryAccountNumberType"`
	ChannelIDs               []string        `json:"channelIds"`
	CreatedAt                string          `json:"createdAt"`
	UpdatedAt                string          `json:"updatedAt"`
}

// CodeString returns the network code as a string.
// For MoMo networks, this is the plain code (e.g. "M PESA").
// For bank networks where code is an object, it returns an empty string.
func (n *Network) CodeString() string {
	if len(n.Code) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(n.Code, &s) == nil {
		return s
	}
	return ""
}

// Rate represents exchange rate information between USD and a local currency.
type Rate struct {
	Buy       float64 `json:"buy"`
	Sell      float64 `json:"sell"`
	Locale    string  `json:"locale"`
	RateID    string  `json:"rateId"`
	Code      string  `json:"code"`
	UpdatedAt string  `json:"updatedAt"`
}

// RatesResponse wraps the rates array returned from the YellowCard rates endpoint.
type RatesResponse struct {
	Rates []Rate `json:"rates"`
}

// ChannelsResponse wraps the channels array returned from the YellowCard channels endpoint.
type ChannelsResponse struct {
	Channels []Channel `json:"channels"`
}

// NetworksResponse wraps the networks array returned from the YellowCard networks endpoint.
type NetworksResponse struct {
	Networks []Network `json:"networks"`
}

// Sender contains KYC details for the payment sender.
// Required fields depend on CustomerType: "retail" requires personal info,
// "institution" requires BusinessID and BusinessName.
type Sender struct {
	Name               string `json:"name,omitempty"`
	Country            string `json:"country,omitempty"`
	Phone              string `json:"phone,omitempty"`
	Address            string `json:"address,omitempty"`
	DOB                string `json:"dob,omitempty"`
	Email              string `json:"email,omitempty"`
	IDNumber           string `json:"idNumber,omitempty"`
	IDType             string `json:"idType,omitempty"`
	AdditionalIDType   string `json:"additionalIdType,omitempty"`
	AdditionalIDNumber string `json:"additionalIdNumber,omitempty"`
	BusinessID         string `json:"businessId,omitempty"`
	BusinessName       string `json:"businessName,omitempty"`
}

// Party is the KYC block YellowCard attaches to a transaction. The shape is
// the same in both directions; YellowCard names it "sender" on a send and
// "recipient" on a receive.
type Party = Sender

// CollectionSource is the account a collection draws funds from. AccountNumber
// and NetworkID are not required for bank receives in production.
type CollectionSource struct {
	AccountType   string `json:"accountType"`
	AccountNumber string `json:"accountNumber,omitempty"`
	NetworkID     string `json:"networkId,omitempty"`
	AccountName   string `json:"accountName,omitempty"`
	AccountBank   string `json:"accountBank,omitempty"`
}

// BankInfo is where the payer must send the funds. YellowCard populates it on
// the collection once the request is accepted; it is absent beforehand.
type BankInfo struct {
	Name          string `json:"name"`
	AccountNumber string `json:"accountNumber"`
	AccountName   string `json:"accountName"`
}

// CollectionRequest submits a pay-in to YellowCard. Either Amount (USD) or
// LocalAmount must be specified, not both. ForceAccept is always set to true
// by SubmitCollection to skip the approval window.
type CollectionRequest struct {
	ChannelID    string           `json:"channelId"`
	SequenceID   string           `json:"sequenceId"`
	CustomerUID  string           `json:"customerUID"`
	CustomerType string           `json:"customerType"`
	ForceAccept  bool             `json:"forceAccept"`
	Source       CollectionSource `json:"source"`
	Recipient    Party            `json:"recipient,omitzero"`
	Amount       float64          `json:"amount,omitempty"`
	LocalAmount  float64          `json:"localAmount,omitempty"`
	Currency     string           `json:"currency,omitempty"`
	Country      string           `json:"country,omitempty"`
	ChannelType  string           `json:"channelType,omitempty"`
	Reason       string           `json:"reason,omitempty"`
	// RedirectURL is required when the selected channel needs a redirect and
	// ForceAccept is true. The South African collection channel is one.
	RedirectURL string `json:"redirectUrl,omitempty"`
	// DirectSettlement pays the collected funds out as crypto per
	// SettlementInfo instead of crediting the partner balance.
	DirectSettlement bool            `json:"directSettlement,omitempty"`
	SettlementInfo   *SettlementInfo `json:"settlementInfo,omitempty"`
}

// Collection is a collection request as YellowCard reports it. Submit, accept,
// deny, lookup, cancel and refund all answer with this same shape.
type Collection struct {
	ID         string `json:"id"`
	ChannelID  string `json:"channelId"`
	SequenceID string `json:"sequenceId"`
	PartnerID  string `json:"partnerId"`
	// DepositID identifies the underlying deposit YellowCard books against the
	// collection. Absent until the request is accepted.
	DepositID       string  `json:"depositId,omitempty"`
	Currency        string  `json:"currency"`
	Country         string  `json:"country"`
	Amount          float64 `json:"amount"`
	ConvertedAmount float64 `json:"convertedAmount"`
	Rate            float64 `json:"rate"`
	Status          string  `json:"status"`
	// Reference is what the payer quotes when sending the funds.
	Reference     string `json:"reference,omitempty"`
	Reason        string `json:"reason,omitempty"`
	ForceAccept   bool   `json:"forceAccept,omitempty"`
	RequestSource string `json:"requestSource,omitempty"`
	FiatWallet    string `json:"fiatWallet,omitempty"`
	// RefundRetry counts YellowCard's refund attempts. Only set once a refund
	// has been requested.
	RefundRetry int `json:"refundRetry,omitempty"`

	Recipient Party            `json:"recipient"`
	Source    CollectionSource `json:"source"`
	BankInfo  *BankInfo        `json:"bankInfo,omitempty"`

	DirectSettlement      bool            `json:"directSettlement,omitempty"`
	SettlementInfo        *SettlementInfo `json:"settlementInfo,omitempty"`
	NetworkFeeAmountUSD   float64         `json:"networkFeeAmountUSD,omitempty"`
	NetworkFeeAmountLocal float64         `json:"networkFeeAmountLocal,omitempty"`

	ServiceFeeAmountUSD   float64 `json:"serviceFeeAmountUSD,omitempty"`
	ServiceFeeAmountLocal float64 `json:"serviceFeeAmountLocal,omitempty"`
	PartnerFeeAmountUSD   float64 `json:"partnerFeeAmountUSD,omitempty"`
	PartnerFeeAmountLocal float64 `json:"partnerFeeAmountLocal,omitempty"`

	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
	ExpiresAt string `json:"expiresAt"`
}

// CollectionsResponse wraps the collections array returned from the YellowCard
// list-collections endpoint.
type CollectionsResponse struct {
	Collections []Collection `json:"collections"`
}

// Destination represents where funds should be sent.
type Destination struct {
	AccountNumber string `json:"accountNumber"`
	AccountName   string `json:"accountName"`
	AccountType   string `json:"accountType"`
	NetworkID     string `json:"networkId"`
	NetworkName   string `json:"networkName,omitempty"`
	AccountBank   string `json:"accountBank,omitempty"`
	Country       string `json:"country,omitempty"`
	PhoneNumber   string `json:"phoneNumber,omitempty"`
}

// SettlementInfo contains crypto settlement details for direct settlement mode.
//
// In the request, specify CryptoCurrency, CryptoNetwork, and CryptoAmount.
// In the response, YellowCard populates these plus WalletAddress, CryptoUSDRate,
// CryptoLocalRate, and ExpiresAt.
//
// For Stellar/USDC, YellowCard returns the address and memo as a combined string:
//
//	"walletAddress": "GDTY5CDJ...NL5O_4084650351"
//
// Format: {stellar_address}_{memo} — use ParseStellarWalletAddress() to split.
type SettlementInfo struct {
	// WalletAddress is the crypto address funds were sent to or received from.
	WalletAddress string `json:"walletAddress,omitempty"`
	// CryptoCurrency is the settlement asset, e.g. "USDC".
	CryptoCurrency string `json:"cryptoCurrency" example:"USDC"`
	// CryptoNetwork is the chain the settlement moved on, e.g. "STELLAR".
	CryptoNetwork string `json:"cryptoNetwork" example:"STELLAR"`
	// CryptoAmount is the settled amount in CryptoCurrency units.
	CryptoAmount float64 `json:"cryptoAmount,omitempty" example:"50.00"`
	// CryptoUSDRate is the crypto-to-USD exchange rate applied.
	CryptoUSDRate float64 `json:"cryptoUSDRate,omitempty"`
	// CryptoLocalRate is the crypto-to-local-currency exchange rate applied.
	CryptoLocalRate float64 `json:"cryptoLocalRate,omitempty"`
	// WalletTag is an optional memo/tag for chains that require one.
	WalletTag string `json:"walletTag,omitempty"`
	// RefundAddress is where YellowCard returns the crypto of a failed direct
	// settlement. Without it YellowCard refunds nothing automatically.
	RefundAddress string `json:"refundAddress,omitempty"`
	// LnInvoice is the Lightning invoice, present only for Lightning settlements.
	LnInvoice string `json:"lnInvoice,omitempty"`
	// ExpiresAt is when this settlement quote/address expires, if applicable.
	ExpiresAt string `json:"expiresAt,omitempty"`
}

// PaymentRequest represents a disbursement request to the YellowCard API.
// Either Amount (USD) or LocalAmount must be specified, not both.
// ForceAccept is always set to true to skip the approval window.
type PaymentRequest struct {
	ChannelID string `json:"channelId,omitempty"`
	// ChannelType is the payout rail, momo or bank. Required by YellowCard.
	ChannelType      string          `json:"channelType"`
	SequenceID       string          `json:"sequenceId"`
	Reason           string          `json:"reason"`
	Sender           Sender          `json:"sender"`
	Destination      Destination     `json:"destination"`
	CustomerUID      string          `json:"customerUID"`
	CustomerType     string          `json:"customerType"`
	ForceAccept      bool            `json:"forceAccept"`
	Amount           float64         `json:"amount,omitempty"`
	LocalAmount      float64         `json:"localAmount,omitempty"`
	Currency         string          `json:"currency,omitempty"`
	Country          string          `json:"country,omitempty"`
	DirectSettlement bool            `json:"directSettlement,omitempty"`
	SettlementInfo   *SettlementInfo `json:"settlementInfo,omitempty"`
}

// PaymentResponse is returned when a payment is successfully submitted.
type PaymentResponse struct {
	ID                    string          `json:"id"`
	ChannelID             string          `json:"channelId"`
	SequenceID            string          `json:"sequenceId"`
	Currency              string          `json:"currency"`
	Country               string          `json:"country"`
	Amount                float64         `json:"amount"`
	ConvertedAmount       float64         `json:"convertedAmount"`
	Rate                  float64         `json:"rate"`
	Reason                string          `json:"reason"`
	Status                string          `json:"status"`
	ForceAccept           bool            `json:"forceAccept"`
	DirectSettlement      bool            `json:"directSettlement"`
	PartnerID             string          `json:"partnerId"`
	RequestSource         string          `json:"requestSource"`
	Attempt               int             `json:"attempt"`
	FiatWallet            string          `json:"fiatWallet"`
	Sender                Sender          `json:"sender"`
	Destination           Destination     `json:"destination"`
	SettlementInfo        *SettlementInfo `json:"settlementInfo,omitempty"`
	Reference             string          `json:"reference,omitempty"`
	ServiceFeeAmountUSD   float64         `json:"serviceFeeAmountUSD,omitempty"`
	ServiceFeeAmountLocal float64         `json:"serviceFeeAmountLocal,omitempty"`
	PartnerFeeAmountUSD   float64         `json:"partnerFeeAmountUSD,omitempty"`
	PartnerFeeAmountLocal float64         `json:"partnerFeeAmountLocal,omitempty"`
	// TotalCryptoReceived tracks how much crypto YellowCard has received against
	// a direct-settlement request. It starts at 0 and increments toward
	// SettlementInfo.CryptoAmount as the treasury's USDC deposit is detected.
	TotalCryptoReceived float64 `json:"totalCryptoReceived,omitempty"`
	FiatSettlement      bool    `json:"fiatSettlement,omitempty"`
	CreatedAt           string  `json:"createdAt"`
	UpdatedAt           string  `json:"updatedAt"`
	ExpiresAt           string  `json:"expiresAt"`
}

// PaymentDetails contains full details of a payment retrieved by ID.
type PaymentDetails struct {
	ID               string  `json:"id"`
	ChannelID        string  `json:"channelId"`
	SequenceID       string  `json:"sequenceId"`
	PartnerID        string  `json:"partnerId"`
	SessionID        string  `json:"sessionId,omitempty"`
	Currency         string  `json:"currency"`
	Country          string  `json:"country"`
	Amount           float64 `json:"amount"`
	ConvertedAmount  float64 `json:"convertedAmount"`
	Rate             float64 `json:"rate"`
	Reason           string  `json:"reason"`
	Status           string  `json:"status"`
	DirectSettlement bool    `json:"directSettlement"`

	ServiceFeeAmountUSD   float64 `json:"serviceFeeAmountUSD,omitempty"`
	ServiceFeeAmountLocal float64 `json:"serviceFeeAmountLocal,omitempty"`
	ServiceFeeID          string  `json:"serviceFeeId,omitempty"`
	PartnerFeeAmountUSD   float64 `json:"partnerFeeAmountUSD,omitempty"`
	PartnerFeeAmountLocal float64 `json:"partnerFeeAmountLocal,omitempty"`
	PartnerFeeID          string  `json:"partnerFeeId,omitempty"`

	Sender         Sender          `json:"sender"`
	Destination    Destination     `json:"destination"`
	SettlementInfo *SettlementInfo `json:"settlementInfo,omitempty"`
	CreatedAt      string          `json:"createdAt"`
	UpdatedAt      string          `json:"updatedAt"`
	ExpiresAt      string          `json:"expiresAt"`
}

// WebhookEvent represents an incoming webhook payload from YellowCard.
type WebhookEvent struct {
	// PaymentID is YellowCard's own identifier for the payment.
	PaymentID string `json:"id" example:"a1b2c3d4-e5f6-7890-abcd-ef1234567890"`
	// SequenceID is the idempotency key we supplied when creating the payment; used to look up the local loan/transaction.
	SequenceID string `json:"sequenceId" example:"01a08b63-9e3f-746d-a5d9-34263f9990b9"`
	// Status is YellowCard's payment status at the time of this event (e.g. created, pending_settlement, processing, complete, failed).
	Status string `json:"status" example:"complete"`
	// APIKey is the YellowCard API key the payment was created under.
	APIKey string `json:"apiKey"`
	// Event names the webhook event type, e.g. PAYMENT.CREATED, PAYMENT.COMPLETE.
	Event string `json:"event" example:"PAYMENT.COMPLETE"`
	// SettlementInfo carries on-chain settlement details once available; never nil after unmarshalling, check its fields for presence.
	SettlementInfo *SettlementInfo `json:"settlementInfo,omitempty"`
	// ErrorCode is set when Status indicates a failure.
	ErrorCode string `json:"errorCode,omitempty"`
	// SessionID is YellowCard's session identifier for this payment attempt.
	SessionID string `json:"sessionId,omitempty"`
	// ExecutedAt is when the event occurred. YellowCard documents an ISO 8601
	// string; Unix seconds are accepted too.
	ExecutedAt EventTime `json:"executedAt" swaggertype:"string" example:"2026-02-20T14:25:30.459Z"`
}

// UnmarshalJSON ensures SettlementInfo is always a non-nil pointer after
// decoding, even when the JSON omits settlementInfo entirely or contains
// an empty object. Callers can safely check fields like CryptoCurrency or
// WalletAddress to determine whether real settlement data was provided.
func (e *WebhookEvent) UnmarshalJSON(data []byte) error {
	type Alias WebhookEvent
	aux := &struct {
		*Alias
	}{
		Alias: (*Alias)(e),
	}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	if e.SettlementInfo == nil {
		e.SettlementInfo = &SettlementInfo{}
	}
	return nil
}

// Account represents a YellowCard business account balance.
type Account struct {
	Available    float64 `json:"available"`
	Currency     string  `json:"currency"`
	CurrencyType string  `json:"currencyType"`
}

// AccountsResponse wraps the accounts array returned from the account endpoint.
type AccountsResponse struct {
	Accounts []Account `json:"accounts"`
}

// APIError represents an error response from the YellowCard API.
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// YellowCard payment event statuses (full lifecycle).
// See: https://docs.yellowcard.engineering/docs/events-api
const (
	StatusCreated             = "created"
	StatusPendingApproval     = "pending_approval"
	StatusPendingSettlement   = "pending_settlement"   // Direct settlement only: awaiting crypto payment
	StatusPendingConfirmation = "pending_confirmation" // Direct settlement only: crypto detected, amount being validated
	StatusProcess             = "process"
	StatusProcessing          = "processing"
	StatusPendingLiquidity    = "pending_liquidity" // Fiat mode: low YC balance, auto-retries 2hrs
	StatusPending             = "pending"
	StatusComplete            = "complete"
	StatusFailed              = "failed"
	StatusExpired             = "expired"
	StatusCancelled           = "cancelled"
	StatusPendingRefund       = "pending_refund"
	StatusRefundProcessing    = "refund_processing"
	StatusRefunded            = "refunded"
	StatusRefundFailed        = "refund_failed"
)

// Internal disbursement tracking statuses (our system, not YellowCard).
const (
	DisbursementPending         = "pending"
	DisbursementDirectSubmitted = "direct_submitted"
	DisbursementCryptoSent      = "crypto_sent"
	DisbursementFiatSubmitted   = "fiat_submitted"
	DisbursementProcessing      = "processing"
	DisbursementComplete        = "complete"
	DisbursementRefundPending   = "refund_pending"
	DisbursementRefundReceived  = "refund_received"
	DisbursementFailed          = "failed"
)

// Settlement method constants.
const (
	SettlementMethodDirect = "direct"
	SettlementMethodFiat   = "fiat"
)

// Channel type constants.
const (
	ChannelTypeMomo = "momo"
	ChannelTypeBank = "bank"
)

// Ramp type constants. A channel serves one direction: withdraw channels are
// disbursements out, deposit channels are collections in.
const (
	RampTypeWithdraw = "withdraw"
	RampTypeDeposit  = "deposit"
)

// Customer type constants.
const (
	CustomerTypeRetail      = "retail"
	CustomerTypeInstitution = "institution"
)

// Webhook event constants, v1. Deprecated by YellowCard; kept while
// dashboards may still send them.
const (
	EventDisbursementComplete     = "DISBURSEMENT.COMPLETE"
	EventDisbursementFailed       = "DISBURSEMENT.FAILED"
	EventPaymentPendingSettlement = "PAYMENT.PENDING_SETTLEMENT"
	EventPaymentComplete          = "PAYMENT.COMPLETE"
	EventPaymentFailed            = "PAYMENT.FAILED"
	EventCollectionComplete       = "COLLECTION.COMPLETE"
	EventCryptoDeposit            = "CRYPTO.DEPOSIT"
)

// Webhook event constants, v2.
const (
	EventSendPendingSettlement = "SEND.PENDING_SETTLEMENT"
	EventSendComplete          = "SEND.COMPLETE"
	EventSendFailed            = "SEND.FAILED"

	EventReceiveComplete             = "RECEIVE.COMPLETE"
	EventReceiveFailed               = "RECEIVE.FAILED"
	EventReceiveSettlementPending    = "RECEIVE.SETTLEMENT_PENDING"
	EventReceiveSettlementProcessing = "RECEIVE.SETTLEMENT_PROCESSING"
	EventReceiveSettlementComplete   = "RECEIVE.SETTLEMENT_COMPLETE"
)

// v2 settlement event prefixes. Each is followed by a status, e.g.
// CONVERT.COMPLETE.
const (
	EventPrefixCryptoSend    = "CRYPTO_SEND."
	EventPrefixCryptoReceive = "CRYPTO_RECEIVE."
	EventPrefixConvert       = "CONVERT."
)

// Receive settlement statuses, set on a direct-settlement receive.
const (
	StatusSettlementPending    = "settlement_pending"
	StatusSettlementProcessing = "settlement_processing"
	StatusSettlementComplete   = "settlement_complete"
)

// Country code constants (ISO 3166-2).
const (
	CountryKenya   = "KE"
	CountryNigeria = "NG"
	CountryGhana   = "GH"
	CountryUganda  = "UG"
)

// Currency code constants (ISO 4217).
const (
	CurrencyKES = "KES"
	CurrencyNGN = "NGN"
	CurrencyGHS = "GHS"
	CurrencyUGX = "UGX"
	CurrencyUSD = "USD"
)

// Cryptocurrency constants for SettlementInfo.
const (
	CryptoCurrencyUSDC     = "USDC"
	CryptoCurrencyUSDT     = "USDT"
	CryptoNetworkXLM       = "XLM"
	CryptoNetworkTRC20     = "TRC20"
	CryptoNetworkERC20     = "ERC20"
	CryptoNetworkLightning = "LIGHTNING"
)

// FiatRetrySuffix is appended to a direct payout's sequence id to name the
// fiat payout that replaces it.
const FiatRetrySuffix = "_fiat"
