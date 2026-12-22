package keyring

import (
	"context"
	"testing"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Shamba-Records-Limited/microvault/pkg/config"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys"
)

func envConfig() (*config.Config, map[Name]*keypair.Full) {
	kps := map[Name]*keypair.Full{
		Treasury:       keypair.MustRandom(),
		Server:         keypair.MustRandom(),
		Compliance:     keypair.MustRandom(),
		MoneyGramAuth:  keypair.MustRandom(),
		MoneyGramFunds: keypair.MustRandom(),
	}
	cfg := &config.Config{Keys: config.KeysConfig{Source: config.KeySourceEnv}}
	cfg.Stellar.NetworkPassphrase = network.TestNetworkPassphrase
	cfg.Stellar.AdminPublicKey = keypair.MustRandom().Address()
	cfg.Stellar.TreasurySecretKey = kps[Treasury].Seed()
	cfg.Stellar.ServerSecretKey = kps[Server].Seed()
	cfg.Compliance.ComplianceRoleSecretKey = kps[Compliance].Seed()
	cfg.Payments.MoneyGram.AuthSecret = kps[MoneyGramAuth].Seed()
	cfg.Payments.MoneyGram.FundsSecret = kps[MoneyGramFunds].Seed()
	return cfg, kps
}

func TestLoadEnv_LoadsOnlyWhatIsRequested(t *testing.T) {
	cfg, kps := envConfig()

	kr, err := Load(context.Background(), cfg, Request{Treasury: Sign, Server: Sign})
	require.NoError(t, err)

	assert.Equal(t, kps[Treasury].Address(), kr.Address(Treasury))
	assert.Equal(t, kps[Server].Address(), kr.Address(Server))
	assert.False(t, kr.Has(Compliance), "not requested")
	assert.IsType(t, &keys.LocalSigner{}, kr.Get(Treasury))
}

func TestLoadEnv_ReadGivesAddressOnly(t *testing.T) {
	cfg, kps := envConfig()

	kr, err := Load(context.Background(), cfg, Request{Treasury: Read})
	require.NoError(t, err)

	assert.Equal(t, keys.AddressOnly(kps[Treasury].Address()), kr.Get(Treasury))
	_, err = kr.Get(Treasury).Sign(context.Background(), []byte("x"))
	require.Error(t, err)
}

func TestLoadEnv_MissingKey(t *testing.T) {
	cfg, _ := envConfig()
	cfg.Attestation.NiriumRecordSecretKey = ""

	_, err := Load(context.Background(), cfg, Request{Nirium: Sign})
	require.Error(t, err)

	kr, err := Load(context.Background(), cfg, Request{Nirium: SignIfPresent})
	require.NoError(t, err)
	assert.False(t, kr.Has(Nirium))
	assert.Nil(t, kr.Get(Nirium))
}

func TestLoadEnv_RefusesPublicNetwork(t *testing.T) {
	cfg, _ := envConfig()
	cfg.Stellar.NetworkPassphrase = network.PublicNetworkPassphrase

	_, err := Load(context.Background(), cfg, Request{Treasury: Sign})
	require.Error(t, err)
}

func TestLoad_KeysThatMustDiffer(t *testing.T) {
	tests := map[string]func(*config.Config){
		"server is the admin key": func(c *config.Config) {
			c.Stellar.AdminPublicKey = keypair.MustParseFull(c.Stellar.ServerSecretKey).Address()
		},
		"server is the treasury key": func(c *config.Config) {
			c.Stellar.ServerSecretKey = c.Stellar.TreasurySecretKey
		},
		"compliance is the treasury key": func(c *config.Config) {
			c.Compliance.ComplianceRoleSecretKey = c.Stellar.TreasurySecretKey
		},
		"reserve is the treasury": func(c *config.Config) {
			c.Stellar.ReserveAddress = keypair.MustParseFull(c.Stellar.TreasurySecretKey).Address()
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			cfg, _ := envConfig()
			mutate(cfg)
			_, err := Load(context.Background(), cfg, Request{Treasury: Sign, Server: Sign, Compliance: Sign})
			require.Error(t, err)
		})
	}
}

func TestLoadOpenBao_NeedsConnectionSettings(t *testing.T) {
	cfg, _ := envConfig()
	cfg.Keys = config.KeysConfig{Source: config.KeySourceOpenBao, OpenBao: config.OpenBaoConfig{Address: "https://openbao:8200", RoleID: "microvault"}}

	_, err := Load(context.Background(), cfg, Request{Treasury: Sign})
	require.Error(t, err)
}

func TestLoad_UnknownSource(t *testing.T) {
	cfg, _ := envConfig()
	cfg.Keys.Source = "file"
	_, err := Load(context.Background(), cfg, Request{Treasury: Sign})
	require.Error(t, err)
}

func TestNilKeyringIsEmpty(t *testing.T) {
	var kr *Keyring
	assert.Nil(t, kr.Get(Treasury))
	assert.Empty(t, kr.Address(Treasury))
}
