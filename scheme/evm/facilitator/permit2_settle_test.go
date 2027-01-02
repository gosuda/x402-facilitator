package facilitator

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/ethereum/go-ethereum/common"
	ethTypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/gosuda/x402-facilitator/scheme/evm"
	"github.com/gosuda/x402-facilitator/scheme/evm/permit2"
	"github.com/gosuda/x402-facilitator/types"
	"github.com/stretchr/testify/require"
)

func permit2Fixture(t *testing.T, receipt uint64) (*EVMFacilitator, *evmRPCFixture) {
	t.Helper()
	fixture := &evmRPCFixture{receiptStatus: receipt}
	srv := httptest.NewServer(fixture.handler(t))
	t.Cleanup(srv.Close)
	fac, err := NewEVMFacilitator(Network, srv.URL, strings.Repeat("01", 32))
	require.NoError(t, err)
	fixture.calls.Store(0)
	return fac, fixture
}

func signedPermit2Payload(t *testing.T, terms types.PaymentRequirements) (*types.PaymentPayload, *evm.Permit2Payload) {
	t.Helper()
	key, err := secp256k1.GeneratePrivateKey()
	require.NoError(t, err)
	from, err := evm.GetAddrssFromPrivateKey(key.Serialize())
	require.NoError(t, err)
	signed, err := evm.NewPermit2Payload(terms.Network, terms.Asset, from.Hex(), terms.PayTo, terms.Amount, evm.NewRawPrivateSigner(key.Serialize()))
	require.NoError(t, err)
	raw, err := json.Marshal(signed)
	require.NoError(t, err)
	payload := &types.PaymentPayload{X402Version: int(types.X402VersionV2), Accepted: *testEIP3009Requirement()}
	payload.Accepted.Network = terms.Network
	require.NoError(t, json.Unmarshal(raw, &payload.Payload))
	return payload, signed
}

func TestPermit2SettleRejectsSignedTermsMismatchBeforeAnyRPC(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*types.PaymentRequirements)
		reason error
	}{
		{"amount", func(r *types.PaymentRequirements) { r.Amount = "1" }, types.ErrPermit2AmountMismatch},
		{"recipient", func(r *types.PaymentRequirements) { r.PayTo = "0x2345678901234567890123456789012345678901" }, types.ErrPermit2RecipientMismatch},
		{"token", func(r *types.PaymentRequirements) { r.Asset = "0x3456789012345678901234567890123456789012" }, types.ErrPermit2TokenMismatch},
		{"network", func(r *types.PaymentRequirements) { r.Network = "eip155:8453" }, types.ErrNetworkMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fac, fixture := permit2Fixture(t, 1)
			terms := testEIP3009Requirement()
			tc.change(terms)
			payload, _ := signedPermit2Payload(t, *terms)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			result, err := fac.Settle(ctx, payload, testEIP3009Requirement())
			require.NoError(t, err)
			require.Zero(t, fixture.calls.Load(), "invalid terms must be rejected locally")
			require.False(t, result.Success)
			require.Equal(t, tc.reason.Error(), result.ErrorReason)
			require.Empty(t, result.Transaction)
		})
	}
}

func TestPermit2SettleBindsWitnessAndWaitsForMinedOutcome(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  uint64
		success bool
	}{{"confirmed", ethTypes.ReceiptStatusSuccessful, true}, {"reverted", ethTypes.ReceiptStatusFailed, false}} {
		t.Run(tc.name, func(t *testing.T) {
			fac, fixture := permit2Fixture(t, tc.status)
			req := testEIP3009Requirement()
			payload, signed := signedPermit2Payload(t, *req)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			result, err := fac.Settle(ctx, payload, req)
			require.NoError(t, err)
			require.Equal(t, int32(1), fixture.sent.Load(), "expected one broadcast: %s", result.ErrorReason)
			require.Equal(t, int32(1), fixture.receipts.Load())
			tx := fixture.broadcast.Load()
			require.NotNil(t, tx)
			require.Equal(t, tx.Hash().Hex(), result.Transaction)
			require.Equal(t, signed.Permit2Authorization.From.Hex(), result.Payer)
			require.Equal(t, tc.success, result.Success)
			if !tc.success {
				require.Equal(t, types.ErrTransactionFailed.Error(), result.ErrorReason)
			}
			requirePermit2SettleInput(t, signed, tx)
		})
	}
}

func requirePermit2SettleInput(t *testing.T, signed *evm.Permit2Payload, tx *ethTypes.Transaction) {
	t.Helper()
	require.NotNil(t, tx.To())
	require.Equal(t, evm.X402ExactPermit2ProxyAddress, *tx.To())
	contract, err := permit2.Permit2MetaData.GetAbi()
	require.NoError(t, err)
	auth := signed.Permit2Authorization
	signature, err := evm.ParseSignature(signed.Signature)
	require.NoError(t, err)
	type tokenPermissions struct {
		Token  common.Address
		Amount *big.Int
	}
	permit := struct {
		Permitted       tokenPermissions
		Nonce, Deadline *big.Int
	}{tokenPermissions{auth.Permitted.Token, auth.Permitted.Amount}, auth.Nonce, auth.Deadline}
	witness := struct {
		To         common.Address
		ValidAfter *big.Int
	}{auth.Witness.To, auth.Witness.ValidAfter}
	want, err := contract.Pack("settle", permit, auth.From, witness, signature)
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, tx.Data()), "submitted arguments differ from the signed permit and witness")
}
