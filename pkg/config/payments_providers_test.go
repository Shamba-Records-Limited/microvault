package config

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Shamba-Records-Limited/microvault/pkg/payment/chipper"
)

func TestParseMethodCodes(t *testing.T) {
	codes, err := parseMethodCodes(" mpesa = KE_MPESA , AIRTEL=ke_airtel,")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"MPESA": "ke_mpesa", "AIRTEL": "ke_airtel"}, codes)

	empty, err := parseMethodCodes("")
	require.NoError(t, err)
	assert.Empty(t, empty)

	for _, bad := range []string{"MPESA", "=ke_mpesa", "MPESA="} {
		_, err := parseMethodCodes(bad)
		assert.Error(t, err, bad)
	}
}

func TestChipperConfigValidate(t *testing.T) {
	fees, err := chipper.ParseFeeSchedule(`{"deposit":{"pct":"1.5"},"payouts":{"ke_mpesa":{"pct":"1.5"}}}`)
	require.NoError(t, err)
	full := ChipperConfig{
		APIKey: "sk_test_x", WebhookSecret: "whsec_x", DepositAddress: "G...", DepositMemo: "1",
		MethodCodes: map[string]string{"MPESA": "ke_mpesa"}, FeeSchedule: fees,
	}

	assert.NoError(t, (&ChipperConfig{}).Validate("production"), "an unconfigured provider is valid")
	assert.NoError(t, full.Validate("development"))

	half := full
	half.DepositMemo, half.FeeSchedule = "", nil
	err = half.Validate("development")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CHIPPER_DEPOSIT_MEMO")
	assert.Contains(t, err.Error(), "CHIPPER_FEE_SCHEDULE")

	t.Setenv("CHIPPER_BASE_URL", "")
	err = full.Validate("production")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CHIPPER_BASE_URL")
}

func TestEnabledProviders(t *testing.T) {
	p := PaymentsConfig{
		YellowCard: YellowCardConfig{PublicKey: "pk", SecretKey: "sk"},
		Fonbnk:     FonbnkConfig{ClientID: "id"},
		Chipper:    ChipperConfig{APIKey: "sk_test_x"},
		MoneyGram:  MoneyGramConfig{HomeDomain: "extmgxanchor.moneygram.com"},
	}
	assert.Equal(t, []string{ProviderMoneyGram, ProviderYellowCard, ProviderChipper}, p.EnabledProviders())
	assert.True(t, p.ProviderEnabled(ProviderChipper))
	assert.False(t, p.ProviderEnabled(ProviderFonbnk), "fonbnk needs both credentials")
}

func TestParseFloatAlert(t *testing.T) {
	_, set, err := parseFloatAlert(" ")
	require.NoError(t, err)
	assert.False(t, set)

	got, set, err := parseFloatAlert("150.5")
	require.NoError(t, err)
	assert.True(t, set)
	assert.Equal(t, "150.5", got.String())

	for _, bad := range []string{"-5", "lots"} {
		_, _, err := parseFloatAlert(bad)
		assert.Error(t, err, bad)
	}
}

func TestParseRepaymentRail(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"", RepaymentRailOperator},
		{"operator", RepaymentRailOperator},
		{"  Chipper\t", RepaymentRailChipper},
	}
	for _, tc := range cases {
		got, err := parseRepaymentRail(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("parseRepaymentRail(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
	if _, err := parseRepaymentRail("daraja"); err == nil {
		t.Error("the old per-network value must be refused")
	}
	if _, err := parseRepaymentRail("fonbnk"); err == nil {
		t.Error("an unknown rail must be refused")
	}
}

func TestValidateRepaymentRails(t *testing.T) {
	mpesa := map[string]string{"MPESA": "ke_mpesa"}
	if err := (PaymentsConfig{RepaymentRail: RepaymentRailChipper, Chipper: ChipperConfig{MethodCodes: mpesa}}).ValidateRepaymentRails(); err == nil {
		t.Error("chipper rail without a chipper key must be refused")
	}
	noNetwork := PaymentsConfig{RepaymentRail: RepaymentRailChipper, Chipper: ChipperConfig{APIKey: "sk_test_x", MethodCodes: map[string]string{"MTN_GH": "gh_mtn"}}}
	if err := noNetwork.ValidateRepaymentRails(); err == nil {
		t.Error("chipper rail listing no repayment network must be refused")
	}
	noFee := PaymentsConfig{RepaymentRail: RepaymentRailChipper, Chipper: ChipperConfig{APIKey: "sk_test_x", MethodCodes: mpesa}}
	if err := noFee.ValidateRepaymentRails(); err == nil {
		t.Error("chipper rail without a collections fee must be refused, or the fee goes undisclosed")
	}
	fees, err := chipper.ParseFeeSchedule(`{"payouts":{"ke_mpesa":{"pct":"1.5"}},"collections":{"ke_mpesa":{"pct":"1.5"}}}`)
	if err != nil {
		t.Fatal(err)
	}
	ok := PaymentsConfig{RepaymentRail: RepaymentRailChipper, Chipper: ChipperConfig{APIKey: "sk_test_x", MethodCodes: mpesa, FeeSchedule: fees}}
	if err := ok.ValidateRepaymentRails(); err != nil {
		t.Errorf("configured chipper rail refused: %v", err)
	}
	if err := (PaymentsConfig{RepaymentRail: RepaymentRailOperator}).ValidateRepaymentRails(); err != nil {
		t.Errorf("operator rail refused: %v", err)
	}
}

func TestChipperCollects(t *testing.T) {
	p := PaymentsConfig{RepaymentRail: RepaymentRailChipper, Chipper: ChipperConfig{MethodCodes: map[string]string{"MPESA": "ke_mpesa"}}}
	if !p.ChipperCollects("mpesa") || p.ChipperCollects("AIRTEL") {
		t.Error("chipper collects exactly the listed networks")
	}
	p.RepaymentRail = RepaymentRailOperator
	if p.ChipperCollects("MPESA") {
		t.Error("the operator rail leaves every network to its operator")
	}
}

func TestPaymentProvidersCoversEnabledProviders(t *testing.T) {
	all := PaymentsConfig{
		MoneyGram:  MoneyGramConfig{HomeDomain: "mg.example"},
		YellowCard: YellowCardConfig{PublicKey: "p", SecretKey: "s"},
		Fonbnk:     FonbnkConfig{ClientID: "i", ClientSecret: "s"},
		Chipper:    ChipperConfig{APIKey: "k"},
		Mpesa:      MpesaConfig{ConsumerKey: "k", ConsumerSecret: "s"},
		Airtel:     AirtelConfig{ClientID: "i", ClientSecret: "s"},
	}
	if got, want := all.EnabledProviders(), PaymentProviders(); !slices.Equal(got, want) {
		t.Errorf("EnabledProviders() = %v, PaymentProviders() = %v", got, want)
	}
}
