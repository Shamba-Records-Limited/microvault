package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeneratedSecretsMustBeLongEnough(t *testing.T) {
	setRequiredEnv(t)
	for _, name := range generatedSecrets {
		t.Run(name, func(t *testing.T) {
			short := strings.Repeat("a", MinGeneratedSecretLen-1)
			t.Setenv(name, short)
			_, err := New()
			require.ErrorContains(t, err, name)
			assert.NotContains(t, err.Error(), short, "the error must not print the secret")

			t.Setenv(name, short+"a")
			_, err = New()
			assert.NoError(t, err)

			t.Setenv(name, "")
			_, err = New()
			assert.NoError(t, err, "unset is left to the check that requires it")
		})
	}
}
