// Package casper provides the Casper paywall backend.
package casper

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"

	facilitatorclient "github.com/gosuda/x402-facilitator/api/client"
	"github.com/gosuda/x402-facilitator/resource/paywall"
	casperscheme "github.com/gosuda/x402-facilitator/scheme/casper"
)

// casperNetwork pays in wCSPR through a hosted Casper facilitator.
type casperNetwork struct {
	network     string
	asset       string
	payTo       string
	facilitator *facilitatorclient.Client
}

// Open validates the network and opens its shared payment runtime.
func Open(cfg paywall.Config) (paywall.Network, error) {
	name := cfg.Network
	if casperscheme.GetNetworkInfo(name) == nil {
		return nil, fmt.Errorf("unsupported Casper network %q", name)
	}
	if err := cfg.CheckOptions(); err != nil {
		return nil, err
	}
	asset := strings.ToLower(strings.TrimSpace(cfg.Asset))
	if asset == "" {
		return nil, errors.New("x402 wCSPR payment requires the wCSPR CEP-18 contract hash")
	}
	payTo := casperscheme.NormalizeAddress(cfg.PayTo)
	if payTo == "" {
		return nil, errors.New("x402 wCSPR payment requires a Casper pay-to address")
	}
	facilitator, err := newCasperFacilitatorClient(cfg)
	if err != nil {
		return nil, err
	}
	return &casperNetwork{network: name, asset: asset, payTo: payTo, facilitator: facilitator}, nil
}

func newCasperFacilitatorClient(cfg paywall.Config) (*facilitatorclient.Client, error) {
	endpoint := casperscheme.DefaultFacilitatorURL
	if endpoints := cfg.Endpoints; len(endpoints) > 0 {
		endpoint = endpoints[0]
	}
	token := strings.TrimSpace(cfg.FacilitatorToken)
	if token == "" && strings.EqualFold(strings.TrimRight(endpoint, "/"), casperscheme.DefaultFacilitatorURL) {
		return nil, errors.New("CSPR.cloud x402 facilitator requires an authorization token")
	}
	if token != "" {
		u, err := url.Parse(endpoint)
		if err != nil {
			return nil, fmt.Errorf("parse x402 facilitator endpoint %q: %w", endpoint, err)
		}
		if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
			return nil, fmt.Errorf("x402 facilitator endpoint %q sends the authorization token over plaintext http; use https or a loopback endpoint", endpoint)
		}
	}
	client, err := facilitatorclient.NewClient(endpoint)
	if err != nil {
		return nil, fmt.Errorf("create casper x402 facilitator: %w", err)
	}
	if token != "" {
		client.CreateAuthHeader = func() (map[string]map[string]string, error) {
			return map[string]map[string]string{
				"verify": {"Authorization": token},
				"settle": {"Authorization": token},
			}, nil
		}
	}
	return client, nil
}

func isLoopbackHost(hostname string) bool {
	if hostname == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(strings.Trim(hostname, "[]"))
	return err == nil && net.IP(addr.AsSlice()).IsLoopback()
}

func (n *casperNetwork) Policy(prefix, amount string) (*paywall.Policy, error) {
	motes, err := casperscheme.CSPRToMotes(amount)
	if err != nil {
		return nil, err
	}
	req := paywall.Requirements(n.network, n.asset, motes.String(), n.payTo, map[string]any{
		"asset":               casperscheme.WCSPRSymbol,
		"assetTransferMethod": "casper-cep18-transfer",
		"decimals":            casperscheme.MoteDecimals,
	})
	return paywall.NewPolicy(prefix, req, n.facilitator)
}

func (n *casperNetwork) Close() error { return nil }
