package main

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWrapKWP_RFC5649Vectors(t *testing.T) {
	kek, _ := hex.DecodeString("5840df6e29b02af1ab493b705bf16ea1ae8338f4dcc176a8")
	tests := []struct{ key, want string }{
		{"c37b7e6492584340bed12207808941155068f738", "138bdeaa9b8fa7fc61f97742e72248ee5ae6ae5360d1ae6a5f54f373fa543b6a"},
		{"466f7250617369", "afbeb0f07dfbf5419200f2ccb50bb24f"},
	}
	for _, tt := range tests {
		key, _ := hex.DecodeString(tt.key)
		got, err := wrapKWP(kek, key)
		require.NoError(t, err)
		assert.Equal(t, tt.want, hex.EncodeToString(got))
	}
}

func TestWrapKWP_RejectsEmpty(t *testing.T) {
	_, err := wrapKWP(make([]byte, 32), nil)
	require.Error(t, err)
}
