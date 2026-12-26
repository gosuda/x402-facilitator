package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const baseConfig = `
port = 9090
scheme = "exact"
network = "eip155:84532"
url = "https://sepolia.base.org"
privateKey = ""
`

func writeConfigFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func TestLoadConfigOperationalLimitsDefaultWhenAbsent(t *testing.T) {
	config, err := LoadConfig(writeConfigFile(t, baseConfig))
	require.NoError(t, err)
	require.Nil(t, config.MaxRequestBodyBytes)
	require.Nil(t, config.MaxConcurrentRequests)
	require.Nil(t, config.RequestTimeoutSeconds)
}

func TestLoadConfigAcceptsValidExplicitOperationalLimits(t *testing.T) {
	config, err := LoadConfig(writeConfigFile(t, baseConfig+`
maxRequestBodyBytes = 2048
maxConcurrentRequests = 3
requestTimeoutSeconds = 7
`))
	require.NoError(t, err)
	require.NotNil(t, config.MaxRequestBodyBytes)
	require.Equal(t, int64(2048), *config.MaxRequestBodyBytes)
	require.NotNil(t, config.MaxConcurrentRequests)
	require.Equal(t, 3, *config.MaxConcurrentRequests)
	require.NotNil(t, config.RequestTimeoutSeconds)
	require.Equal(t, int64(7), *config.RequestTimeoutSeconds)
}

func TestLoadConfigRejectsOutOfRangeOperationalLimits(t *testing.T) {
	for _, tc := range []struct {
		key   string
		value string
	}{
		{"maxRequestBodyBytes", "0"},
		{"maxRequestBodyBytes", "-1"},
		{"maxConcurrentRequests", "0"},
		{"maxConcurrentRequests", "-1"},
		{"requestTimeoutSeconds", "0"},
		{"requestTimeoutSeconds", "-1"},
		{"requestTimeoutSeconds", "9223372037"},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			_, err := LoadConfig(writeConfigFile(t, baseConfig+tc.key+" = "+tc.value+"\n"))
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.key)
		})
	}
}
