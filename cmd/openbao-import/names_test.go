package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/Shamba-Records-Limited/microvault/pkg/keys/keyring"
)

func TestNamesMatchKeyring(t *testing.T) {
	want := []string{}
	for _, n := range []keyring.Name{
		keyring.Treasury, keyring.Server, keyring.Compliance,
		keyring.Nirium, keyring.MoneyGramAuth, keyring.MoneyGramFunds,
	} {
		want = append(want, string(n))
	}
	assert.ElementsMatch(t, want, names)
}
