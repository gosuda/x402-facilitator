// Package all selects among all built-in paywall backends at runtime.
package all

import (
	"fmt"
	"strings"

	"github.com/gosuda/x402-facilitator/resource/paywall"
	"github.com/gosuda/x402-facilitator/resource/paywall/casper"
	"github.com/gosuda/x402-facilitator/resource/paywall/nano"
	"github.com/gosuda/x402-facilitator/resource/paywall/sui"
)

// Open selects a backend by the normalized CAIP-2 namespace supplied by paywall.New.
func Open(cfg paywall.Config) (paywall.Network, error) {
	namespace, _, _ := strings.Cut(cfg.Network, ":")
	switch namespace {
	case "sui":
		return sui.Open(cfg)
	case "casper":
		return casper.Open(cfg)
	case "nano":
		return nano.Open(cfg)
	default:
		return nil, fmt.Errorf("unsupported x402 network %q", cfg.Network)
	}
}
