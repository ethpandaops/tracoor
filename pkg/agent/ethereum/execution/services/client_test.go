package services

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClientFromStringEthrex(t *testing.T) {
	version := "ethrex/v33.0.0-main-0972f6abe56973b7289955389346fa4cb6d45eec/x86_64-unknown-linux-gnu/rustc-v1.97.1"

	require.Equal(t, ClientEthrex, ClientFromString(version))
	require.Contains(t, AllClients, ClientEthrex)
}
