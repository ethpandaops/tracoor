package services

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClientFromStringRecognisesEthlambda(t *testing.T) {
	version := "ethlambda/v2.0.1-stable-2762796/x86_64-unknown-linux-gnu/rustc-v1.97.1"

	require.Equal(t, ClientEthlambda, ClientFromString(version))
	require.Contains(t, AllClients, ClientEthlambda)
}
