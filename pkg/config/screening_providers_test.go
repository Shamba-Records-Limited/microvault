package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScreeningProviders(t *testing.T) {
	t.Setenv("COMPLIANCE_SCREENING_PROVIDERS", "")
	got, err := screeningProviders()
	require.NoError(t, err)
	assert.Equal(t, []string{ScreeningElliptic}, got)

	t.Setenv("COMPLIANCE_SCREENING_PROVIDERS", " Elliptic , merkle,merkle ")
	got, err = screeningProviders()
	require.NoError(t, err)
	assert.Equal(t, []string{"elliptic", "merkle"}, got)

	t.Setenv("COMPLIANCE_SCREENING_PROVIDERS", "merkle,didit")
	got, err = screeningProviders()
	require.NoError(t, err, "credentials are checked at use, not while loading")
	assert.Equal(t, []string{"merkle", "didit"}, got)

	t.Setenv("COMPLIANCE_SCREENING_PROVIDERS", "chainalysis")
	_, err = screeningProviders()
	assert.ErrorContains(t, err, "unknown provider")
}

func TestComplianceConfig_ValidateScreening(t *testing.T) {
	tests := []struct {
		name    string
		cfg     ComplianceConfig
		wantErr string
	}{
		{name: "elliptic needs nothing here", cfg: ComplianceConfig{ScreeningProviders: []string{ScreeningElliptic}}},
		{name: "merkle with key", cfg: ComplianceConfig{ScreeningProviders: []string{ScreeningMerkle}, MerkleAPIKey: "k"}},
		{name: "merkle without key", cfg: ComplianceConfig{ScreeningProviders: []string{ScreeningMerkle}}, wantErr: "MERKLE_API_KEY"},
		{name: "didit without key", cfg: ComplianceConfig{ScreeningProviders: []string{ScreeningElliptic, ScreeningDidit}}, wantErr: "DIDIT_API_KEY"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.ValidateScreening()
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestLevelInRange(t *testing.T) {
	assert.NoError(t, levelInRange("MERKLE_REVIEW_LEVEL", 0, 1, 5))
	assert.NoError(t, levelInRange("MERKLE_REVIEW_LEVEL", 3, 1, 5))
	assert.Error(t, levelInRange("MERKLE_REVIEW_LEVEL", 6, 1, 5))
}
