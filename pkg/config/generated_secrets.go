package config

import (
	"errors"
	"fmt"
)

// MinGeneratedSecretLen is the shortest value accepted for a secret the
// operator generates, as opposed to one a provider issues. `openssl rand
// -hex 32` prints exactly this many characters.
const MinGeneratedSecretLen = 64

var generatedSecrets = []string{
	"JWT_SECRET",
	"USSD_CALLBACK_TOKEN",
	"SMS_CALLBACK_TOKEN",
	"MPESA_CALLBACK_SLUG",
	"MPESA_HAKIKISHA_PASSWORD",
	"MPESA_HAKIKISHA_SIGNING_KEY",
	"AIRTEL_CALLBACK_SLUG",
}

// validateGeneratedSecrets rejects short values. An unset secret is left to
// the check that requires it.
func validateGeneratedSecrets(getenv func(string) string) error {
	var errs []error
	for _, name := range generatedSecrets {
		if n := len(getenv(name)); n > 0 && n < MinGeneratedSecretLen {
			errs = append(errs, fmt.Errorf("%s must be at least %d characters, got %d; generate one with: openssl rand -hex 32",
				name, MinGeneratedSecretLen, n))
		}
	}
	return errors.Join(errs...)
}
