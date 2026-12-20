package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func clearKeyEnv(t *testing.T) {
	t.Helper()
	for _, k := range append([]string{"KEY_SOURCE", "OPENBAO_ADDR", "OPENBAO_ROLE_ID", "OPENBAO_SECRET_ID", "OPENBAO_CA_CERT", "OPENBAO_TRANSIT_MOUNT"}, seedVariables...) {
		t.Setenv(k, "")
	}
}

func TestLoadKeysConfig_DefaultsToEnv(t *testing.T) {
	clearKeyEnv(t)
	cfg, err := loadKeysConfig()
	require.NoError(t, err)
	assert.Equal(t, KeySourceEnv, cfg.Source)
}

func TestLoadKeysConfig_OpenBao(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv("KEY_SOURCE", "openbao")
	t.Setenv("OPENBAO_ADDR", "https://openbao:8200")
	t.Setenv("OPENBAO_ROLE_ID", "microvault")
	t.Setenv("OPENBAO_SECRET_ID", "s")

	cfg, err := loadKeysConfig()
	require.NoError(t, err)
	assert.Equal(t, KeySourceOpenBao, cfg.Source)
	assert.Equal(t, "https://openbao:8200", cfg.OpenBao.Address)
}

func TestLoadKeysConfig_OpenBaoConnectionIsCheckedByWhoeverConnects(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv("KEY_SOURCE", "openbao")

	cfg, err := loadKeysConfig()
	require.NoError(t, err)
	assert.Equal(t, KeySourceOpenBao, cfg.Source)
}

func TestLoadKeysConfig_OpenBaoRefusesSeedsInEnvironment(t *testing.T) {
	for _, seedVar := range seedVariables {
		t.Run(seedVar, func(t *testing.T) {
			clearKeyEnv(t)
			t.Setenv("KEY_SOURCE", "openbao")
			t.Setenv("OPENBAO_ADDR", "https://openbao:8200")
			t.Setenv("OPENBAO_ROLE_ID", "microvault")
			t.Setenv("OPENBAO_SECRET_ID", "s")
			t.Setenv(seedVar, "S...")

			_, err := loadKeysConfig()
			require.ErrorContains(t, err, seedVar)
		})
	}
}

func TestLoadKeysConfig_UnknownSource(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv("KEY_SOURCE", "vault")
	_, err := loadKeysConfig()
	require.Error(t, err)
}

func TestNew_RefusesRetiredAdminSeed(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("ADMIN_SECRET_KEY", "SDAWGPZAXFD3ZZGIED2LMZISDFRV2ENNZOA57PV6BAMSTGN4OOA6T2XL")

	_, err := New()
	require.ErrorContains(t, err, "ADMIN_PUBLIC_KEY")
}

func TestNew_OpenBaoNeedsNoSeeds(t *testing.T) {
	setRequiredEnv(t)
	for _, k := range seedVariables {
		t.Setenv(k, "")
	}
	t.Setenv("KEY_SOURCE", "openbao")
	t.Setenv("OPENBAO_ADDR", "https://openbao:8200")
	t.Setenv("OPENBAO_ROLE_ID", "microvault")
	t.Setenv("OPENBAO_SECRET_ID", "s")

	cfg, err := New()
	require.NoError(t, err)
	assert.Equal(t, KeySourceOpenBao, cfg.Keys.Source)
}
