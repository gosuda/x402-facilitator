package facilitator

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewSuiFacilitatorWithEndpointsPrefersConfiguredEndpoints(t *testing.T) {
	facilitator, err := NewSuiFacilitatorWithEndpoints("sui:testnet", []string{
		"https://rpc-one.example.com:443",
		"https://rpc-two.example.com:443",
	}, "", SuiFacilitatorOptions{})
	require.NoError(t, err)
	defer func() { require.NoError(t, facilitator.Close()) }()

	require.Equal(t, "https://rpc-one.example.com:443", facilitator.client.ActiveEndpoint())
}

func TestNewSuiFacilitatorWithOptionsKeepsSingleEndpointFirst(t *testing.T) {
	facilitator, err := NewSuiFacilitatorWithOptions("sui:testnet", "https://rpc-one.example.com:443", "", SuiFacilitatorOptions{})
	require.NoError(t, err)
	defer func() { require.NoError(t, facilitator.Close()) }()

	require.Equal(t, "https://rpc-one.example.com:443", facilitator.client.ActiveEndpoint())
}
