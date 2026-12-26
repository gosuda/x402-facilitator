package facilitator

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/ethereum/go-ethereum/common"
	ethTypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/gosuda/x402-facilitator/resource/http"
	"github.com/gosuda/x402-facilitator/scheme"
	"github.com/gosuda/x402-facilitator/scheme/evm"
	"github.com/gosuda/x402-facilitator/types"
	"github.com/stretchr/testify/require"
)

// pins interface conformance; kept in a test file so module-mode builds
// resolve against published root v0.0.5, which lacks the scheme package.
var _ scheme.Facilitator = (*EVMFacilitator)(nil)

const (
	Network = "eip155:84532"
	Token   = "USDC"
	Amount  = "10000"
	PayTo   = "0x1234567890123456789012345678901234567890"
)

// integrationPrivateKey returns the hex private key for the on-chain
// integration tests below: they dial live Base Sepolia endpoints and settle
// broadcasts a real transaction, so they are skipped unless a key is provided.
func integrationPrivateKey(t *testing.T) string {
	t.Helper()
	key := os.Getenv("X402_EVM_TEST_PRIVATE_KEY")
	if key == "" {
		t.Skip("X402_EVM_TEST_PRIVATE_KEY not set: skipping on-chain EVM integration test")
	}
	return key
}

func TestEVMVerify(t *testing.T) {
	key := integrationPrivateKey(t)
	facilitator, err := NewEVMFacilitator(Network, "", key)
	require.NoError(t, err)

	privKey, err := hex.DecodeString(key)
	require.NoError(t, err)
	evmPayload, err := evm.NewEVMPayload(Network, Token,
		"", "", Amount, evm.NewRawPrivateSigner(privKey))
	require.NoError(t, err)

	evmPayloadJson, err := json.Marshal(evmPayload)
	require.NoError(t, err)
	var payloadMap map[string]interface{}
	require.NoError(t, json.Unmarshal(evmPayloadJson, &payloadMap))

	req := &types.PaymentRequirements{
		Scheme:  string(types.Exact),
		Network: Network,
		Asset:   Token,
		Amount:  Amount,
	}
	payload := &types.PaymentPayload{
		X402Version: int(types.X402VersionV2),
		Payload:     payloadMap,
		Accepted:    *req,
	}

	res, err := facilitator.Verify(t.Context(), payload, req)
	require.NoError(t, err)
	jsonRes, err := json.MarshalIndent(res, "", "\t")
	require.NoError(t, err)
	fmt.Println(string(jsonRes))
}

func TestEVMSettle(t *testing.T) {
	key := integrationPrivateKey(t)
	facilitator, err := NewEVMFacilitator(Network, "", key)
	require.NoError(t, err)

	privKey, err := hex.DecodeString(key)
	require.NoError(t, err)
	evmPayload, err := evm.NewEVMPayload(Network, Token,
		"", "", Amount, evm.NewRawPrivateSigner(privKey))
	require.NoError(t, err)
	evmPayloadJson, err := json.Marshal(evmPayload)
	require.NoError(t, err)
	var payloadMap map[string]interface{}
	require.NoError(t, json.Unmarshal(evmPayloadJson, &payloadMap))

	req := &types.PaymentRequirements{
		Scheme:  string(types.Exact),
		Network: Network,
		Asset:   Token,
		Amount:  Amount,
	}
	payload := &types.PaymentPayload{
		X402Version: int(types.X402VersionV2),
		Payload:     payloadMap,
		Accepted:    *req,
	}

	res, err := facilitator.Settle(t.Context(), payload, req)
	require.NoError(t, err)

	jsonRes, err := json.MarshalIndent(res, "", "\t")
	require.NoError(t, err)
	fmt.Println(string(jsonRes))
}

func TestPayloadDetection(t *testing.T) {
	t.Run("detects EIP3009 payload", func(t *testing.T) {
		eip3009Json := []byte(`{"signature":"0xabc","authorization":{"from":"0x1234"}}`)
		require.False(t, evm.IsPermit2PayloadJSON(eip3009Json))
	})

	t.Run("detects Permit2 payload", func(t *testing.T) {
		permit2Json := []byte(`{"signature":"0xabc","permit2Authorization":{"from":"0x1234"}}`)
		require.True(t, evm.IsPermit2PayloadJSON(permit2Json))
	})

	t.Run("returns false for invalid JSON", func(t *testing.T) {
		require.False(t, evm.IsPermit2PayloadJSON([]byte(`{invalid`)))
	})

	t.Run("returns false for empty payload", func(t *testing.T) {
		require.False(t, evm.IsPermit2PayloadJSON([]byte(`{}`)))
	})
}

func TestEIP3009VerifyRejectsAuthorizationBindingMismatch(t *testing.T) {
	facilitator := testEVMFacilitator()
	req := testEIP3009Requirement()

	t.Run("recipient mismatch", func(t *testing.T) {
		payload, raw := testEIP3009Payload(t, "0x2345678901234567890123456789012345678901", Amount)

		res, err := facilitator.verifyEIP3009(t.Context(), payload, req, raw, nil)
		require.NoError(t, err)
		require.False(t, res.IsValid)
		require.Equal(t, types.ErrRecipientMismatch.Error(), res.InvalidReason)
	})

	t.Run("amount mismatch", func(t *testing.T) {
		payload, raw := testEIP3009Payload(t, PayTo, "1")

		res, err := facilitator.verifyEIP3009(t.Context(), payload, req, raw, nil)
		require.NoError(t, err)
		require.False(t, res.IsValid)
		require.Equal(t, types.ErrAmountMismatch.Error(), res.InvalidReason)
	})
}

func TestEIP3009VerifyRejectsAcceptedRequirementDrift(t *testing.T) {
	facilitator := testEVMFacilitator()
	req := testEIP3009Requirement()

	t.Run("accepted amount drift", func(t *testing.T) {
		payload, raw := testEIP3009Payload(t, PayTo, Amount)
		payload.Accepted.Amount = "1"

		res, err := facilitator.verifyEIP3009(t.Context(), payload, req, raw, nil)
		require.NoError(t, err)
		require.False(t, res.IsValid)
		require.Equal(t, types.ErrAmountMismatch.Error(), res.InvalidReason)
	})

	t.Run("accepted recipient drift", func(t *testing.T) {
		payload, raw := testEIP3009Payload(t, PayTo, Amount)
		payload.Accepted.PayTo = "0x2345678901234567890123456789012345678901"

		res, err := facilitator.verifyEIP3009(t.Context(), payload, req, raw, nil)
		require.NoError(t, err)
		require.False(t, res.IsValid)
		require.Equal(t, types.ErrRecipientMismatch.Error(), res.InvalidReason)
	})
}

func TestEIP3009VerifyRejectsAuthorizationTimeBounds(t *testing.T) {
	facilitator := testEVMFacilitator()
	req := testEIP3009Requirement()

	t.Run("expired", func(t *testing.T) {
		payload, raw := testEIP3009PayloadWithMutation(t, PayTo, Amount, func(auth *evm.Authorization) {
			auth.ValidBefore = big.NewInt(time.Now().Unix() - 1)
		})

		res, err := facilitator.verifyEIP3009(t.Context(), payload, req, raw, nil)
		require.NoError(t, err)
		require.False(t, res.IsValid)
		require.Equal(t, types.ErrAuthorizationExpired.Error(), res.InvalidReason)
	})

	t.Run("not yet valid", func(t *testing.T) {
		payload, raw := testEIP3009PayloadWithMutation(t, PayTo, Amount, func(auth *evm.Authorization) {
			auth.ValidAfter = big.NewInt(time.Now().Unix() + 60)
		})

		res, err := facilitator.verifyEIP3009(t.Context(), payload, req, raw, nil)
		require.NoError(t, err)
		require.False(t, res.IsValid)
		require.Equal(t, types.ErrAuthorizationNotYetValid.Error(), res.InvalidReason)
	})
}

func TestEIP3009SettleRejectsAuthorizationBindingMismatchBeforeDial(t *testing.T) {
	facilitator := testEVMFacilitator()
	req := testEIP3009Requirement()
	payload, _ := testEIP3009Payload(t, "0x2345678901234567890123456789012345678901", Amount)

	res, err := facilitator.Settle(t.Context(), payload, req)
	require.NoError(t, err)
	require.False(t, res.Success)
	require.Equal(t, types.ErrRecipientMismatch.Error(), res.ErrorReason)
}

func testEVMFacilitator() *EVMFacilitator {
	return &EVMFacilitator{
		scheme:    types.Exact,
		network:   Network,
		networkID: evm.GetChainID(Network),
	}
}

func testEIP3009Requirement() *types.PaymentRequirements {
	return &types.PaymentRequirements{
		Scheme:  string(types.Exact),
		Network: Network,
		Asset:   Token,
		Amount:  Amount,
		PayTo:   PayTo,
	}
}

func testEIP3009Payload(t *testing.T, to string, amount string) (*types.PaymentPayload, []byte) {
	t.Helper()
	return testEIP3009PayloadWithMutation(t, to, amount, nil)
}

func testEIP3009PayloadWithMutation(t *testing.T, to string, amount string, mutate func(*evm.Authorization)) (*types.PaymentPayload, []byte) {
	t.Helper()

	privKey, err := secp256k1.GeneratePrivateKey()
	require.NoError(t, err)
	from, err := evm.GetAddrssFromPrivateKey(privKey.Serialize())
	require.NoError(t, err)
	evmPayload, err := evm.NewEVMPayload(Network, Token, from.Hex(), to, amount, evm.NewRawPrivateSigner(privKey.Serialize()))
	require.NoError(t, err)
	if mutate != nil {
		mutate(evmPayload.Authorization)
		evmPayload.Signature, err = evm.SignEip3009(
			evmPayload.Authorization,
			evm.GetDomainConfig(Network, Token),
			evm.NewRawPrivateSigner(privKey.Serialize()),
		)
		require.NoError(t, err)
	}

	evmPayloadJSON, err := json.Marshal(evmPayload)
	require.NoError(t, err)
	var payloadMap map[string]interface{}
	require.NoError(t, json.Unmarshal(evmPayloadJSON, &payloadMap))

	req := testEIP3009Requirement()
	payload := &types.PaymentPayload{
		X402Version: int(types.X402VersionV2),
		Payload:     payloadMap,
		Accepted:    *req,
	}
	raw, err := json.Marshal(payload.Payload)
	require.NoError(t, err)
	return payload, raw
}

type evmRPCFixture struct {
	sent                   atomic.Int32
	receipts               atomic.Int32
	calls                  atomic.Int32
	broadcast              atomic.Pointer[ethTypes.Transaction]
	queriedTxHash          atomic.Value
	pendingReceipts        int32
	rpcErrorReceipts       int32
	receiptStatus          uint64
	receiptTxHashOverride  *common.Hash
	onReceipt              func()
	entered                chan struct{}
	release                chan struct{}
	releaseOnce            sync.Once
	enteredSignalled       atomic.Bool
	omitReceiptBlockNumber bool
}

func (f *evmRPCFixture) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		f.calls.Add(1)
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Errorf("decode RPC request: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if call.Method == "eth_getTransactionReceipt" {
			var queriedTxHash common.Hash
			if len(call.Params) > 0 {
				var queried string
				if err := json.Unmarshal(call.Params[0], &queried); err != nil {
					t.Errorf("decode receipt transaction hash: %v", err)
				} else {
					queriedTxHash = common.HexToHash(queried)
				}
			}
			f.queriedTxHash.Store(queriedTxHash.Hex())
			if submitted := f.broadcast.Load(); submitted == nil || queriedTxHash != submitted.Hash() {
				t.Error("queried a different transaction than was submitted")
			}
			n := f.receipts.Add(1)
			if f.entered != nil && f.enteredSignalled.CompareAndSwap(false, true) {
				close(f.entered)
			}
			if f.release != nil {
				select {
				case <-f.release:
				case <-r.Context().Done():
					return
				}
			}
			if f.onReceipt != nil {
				f.onReceipt()
			}
			if n <= f.rpcErrorReceipts {
				json.NewEncoder(w).Encode(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      call.ID,
					"error":   map[string]interface{}{"code": -32000, "message": "receipt unavailable"},
				})
				return
			}
			if n <= f.rpcErrorReceipts+f.pendingReceipts {
				json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": call.ID, "result": nil})
				return
			}
			receiptTxHash := queriedTxHash
			if f.receiptTxHashOverride != nil {
				receiptTxHash = *f.receiptTxHashOverride
			}
			blockNumber := big.NewInt(1)
			if f.omitReceiptBlockNumber {
				blockNumber = nil
			}
			receipt := &ethTypes.Receipt{
				Status:            f.receiptStatus,
				CumulativeGasUsed: 100000,
				GasUsed:           100000,
				BlockHash:         common.HexToHash("0x" + strings.Repeat("b", 64)),
				BlockNumber:       blockNumber,
				TxHash:            receiptTxHash,
				TransactionIndex:  0,
				Logs:              []*ethTypes.Log{},
			}
			json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": call.ID, "result": receipt})
			return
		}
		var result interface{}
		switch call.Method {
		case "net_version":
			result = "84532"
		case "eth_chainId":
			result = "0x14a34"
		case "eth_getBlockByNumber":
			result = &ethTypes.Header{Difficulty: big.NewInt(0), Number: big.NewInt(1), GasLimit: 30000000, Extra: []byte{}, UncleHash: ethTypes.EmptyUncleHash, TxHash: ethTypes.EmptyTxsHash, ReceiptHash: ethTypes.EmptyReceiptsHash}
		case "eth_gasPrice":
			result = "0x1"
		case "eth_maxPriorityFeePerGas":
			result = "0x1"
		case "eth_estimateGas":
			result = "0x186a0"
		case "eth_getTransactionCount":
			result = "0x0"
		case "eth_getCode":
			result = "0x01"
		case "eth_call":
			result = "0x" + strings.Repeat("0", 64)
		case "eth_sendRawTransaction":
			var encoded string
			if len(call.Params) != 1 || json.Unmarshal(call.Params[0], &encoded) != nil {
				t.Error("expected one serialized transaction")
				return
			}
			data, err := hex.DecodeString(strings.TrimPrefix(encoded, "0x"))
			var tx ethTypes.Transaction
			if err != nil || tx.UnmarshalBinary(data) != nil {
				t.Error("invalid serialized transaction")
				return
			}
			result = tx.Hash().Hex()
			f.broadcast.Store(&tx)
			f.sent.Add(1)
		default:
			t.Errorf("unexpected RPC method: %s", call.Method)
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": call.ID, "result": result})
	}
}

func (f *evmRPCFixture) queriedTransactionHash() string {
	if hash, ok := f.queriedTxHash.Load().(string); ok {
		return hash
	}
	return ""
}

func (f *evmRPCFixture) releaseReceipts() {
	if f.release != nil {
		f.releaseOnce.Do(func() { close(f.release) })
	}
}

func runEVMFixtureSettle(t *testing.T, fixture *evmRPCFixture, ctx context.Context) *types.PaymentSettleResponse {
	t.Helper()
	srv := httptest.NewServer(fixture.handler(t))
	defer srv.Close()
	facilitator, err := NewEVMFacilitator(Network, srv.URL, strings.Repeat("01", 32))
	require.NoError(t, err)
	payload, _ := testEIP3009Payload(t, PayTo, Amount)
	res, err := facilitator.Settle(ctx, payload, testEIP3009Requirement())
	require.NoError(t, err)
	require.NotNil(t, res)
	return res
}

func TestEIP3009SettleSucceedsOnlyAfterMinedReceipt(t *testing.T) {
	fixture := &evmRPCFixture{receiptStatus: 1}

	res := runEVMFixtureSettle(t, fixture, t.Context())

	require.True(t, res.Success)
	require.NotEmpty(t, res.Transaction)
	require.Equal(t, fixture.queriedTransactionHash(), res.Transaction)
	require.NotEmpty(t, res.Payer)
	require.Equal(t, types.Network(Network), res.Network)
	require.Equal(t, int32(1), fixture.sent.Load())
	require.GreaterOrEqual(t, fixture.receipts.Load(), int32(1))
}

func TestEIP3009SettleRevertedReceipt(t *testing.T) {
	fixture := &evmRPCFixture{receiptStatus: 0}

	res := runEVMFixtureSettle(t, fixture, t.Context())

	require.False(t, res.Success)
	require.Equal(t, types.ErrTransactionFailed.Error(), res.ErrorReason)
	require.Contains(t, res.ErrorMessage, "reverted")
	require.NotEmpty(t, res.Transaction)
	require.Equal(t, fixture.queriedTransactionHash(), res.Transaction)
	require.Equal(t, int32(1), fixture.sent.Load())
	require.Equal(t, int32(1), fixture.receipts.Load())
}

func TestEIP3009SettlePendingThenSuccess(t *testing.T) {
	fixture := &evmRPCFixture{pendingReceipts: 2, receiptStatus: 1}

	res := runEVMFixtureSettle(t, fixture, t.Context())

	require.True(t, res.Success)
	require.NotEmpty(t, res.Transaction)
	require.Equal(t, fixture.queriedTransactionHash(), res.Transaction)
	require.Equal(t, int32(1), fixture.sent.Load())
	require.Equal(t, int32(3), fixture.receipts.Load())
}

func TestEIP3009SettleRecoversFromReceiptRPCError(t *testing.T) {
	fixture := &evmRPCFixture{rpcErrorReceipts: 2, receiptStatus: 1}

	res := runEVMFixtureSettle(t, fixture, t.Context())

	require.True(t, res.Success)
	require.NotEmpty(t, res.Transaction)
	require.Equal(t, fixture.queriedTransactionHash(), res.Transaction)
	require.Equal(t, int32(1), fixture.sent.Load())
	require.Equal(t, int32(3), fixture.receipts.Load())
}

func TestEIP3009SettlePendingTimesOutRetainingTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	fixture := &evmRPCFixture{pendingReceipts: 1000000, receiptStatus: 1}

	res := runEVMFixtureSettle(t, fixture, ctx)

	require.False(t, res.Success)
	require.Equal(t, "transaction_pending", res.ErrorReason)
	require.Contains(t, res.ErrorMessage, "not mined within")
	require.NotEmpty(t, res.Transaction)
	require.Equal(t, fixture.queriedTransactionHash(), res.Transaction)
	require.Equal(t, int32(1), fixture.sent.Load())
	require.GreaterOrEqual(t, fixture.receipts.Load(), int32(1))
}

func TestEIP3009SettleReceiptRPCErrorIsBounded(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	fixture := &evmRPCFixture{rpcErrorReceipts: 1000000, receiptStatus: 1}

	res := runEVMFixtureSettle(t, fixture, ctx)

	require.False(t, res.Success)
	require.Equal(t, "transaction_pending", res.ErrorReason)
	require.Contains(t, res.ErrorMessage, "failed to fetch transaction receipt")
	require.NotEmpty(t, res.Transaction)
	require.Equal(t, fixture.queriedTransactionHash(), res.Transaction)
	require.Equal(t, int32(1), fixture.sent.Load())
	require.GreaterOrEqual(t, fixture.receipts.Load(), int32(1))
}

func TestEIP3009SettleCancelledWhilePendingRetainsTransaction(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	fixture := &evmRPCFixture{pendingReceipts: 1000000, receiptStatus: 1, onReceipt: cancel}

	res := runEVMFixtureSettle(t, fixture, ctx)

	require.False(t, res.Success)
	require.Equal(t, "transaction_pending", res.ErrorReason)
	require.Contains(t, res.ErrorMessage, "cancelled")
	require.NotEmpty(t, res.Transaction)
	require.Equal(t, fixture.queriedTransactionHash(), res.Transaction)
	require.Equal(t, int32(1), fixture.sent.Load())
	require.GreaterOrEqual(t, fixture.receipts.Load(), int32(1))
}

func TestEIP3009SettleRejectsReceiptForDifferentTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	otherTxHash := common.HexToHash("0x" + strings.Repeat("c", 64))
	fixture := &evmRPCFixture{receiptStatus: 1, receiptTxHashOverride: &otherTxHash}

	res := runEVMFixtureSettle(t, fixture, ctx)

	require.False(t, res.Success)
	require.Equal(t, "transaction_pending", res.ErrorReason)
	require.Contains(t, res.ErrorMessage, "does not match")
	require.NotEmpty(t, fixture.queriedTransactionHash())
	require.Equal(t, fixture.queriedTransactionHash(), res.Transaction)
	require.NotEqual(t, otherTxHash.Hex(), res.Transaction)
	require.Equal(t, int32(1), fixture.sent.Load())
	require.GreaterOrEqual(t, fixture.receipts.Load(), int32(1))
}

func waitClosed(t *testing.T, ch chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

func decodePaymentResponseHeader(t *testing.T, rec *httptest.ResponseRecorder) *types.PaymentSettleResponse {
	t.Helper()
	raw := rec.Header().Get(x402http.HeaderPaymentResponse)
	require.NotEmpty(t, raw)
	decoded, err := base64.StdEncoding.DecodeString(raw)
	require.NoError(t, err)
	var res types.PaymentSettleResponse
	require.NoError(t, json.Unmarshal(decoded, &res))
	return &res
}

func requireUpfrontChallenge(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	require.Equal(t, http.StatusPaymentRequired, rec.Code)
	var body struct {
		Accepts []types.PaymentRequirements `json:"accepts"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Accepts, 1)
	require.Equal(t, x402http.PaymentFlowUpfront, body.Accepts[0].Extra["paymentFlow"])
}

func startEVMGateRequest(t *testing.T, fixture *evmRPCFixture, requestTimeout time.Duration, reqCtx context.Context) (*httptest.ResponseRecorder, *atomic.Int32, chan struct{}) {
	t.Helper()
	srv := httptest.NewServer(fixture.handler(t))
	t.Cleanup(srv.Close)
	facilitator, err := NewEVMFacilitator(Network, srv.URL, strings.Repeat("01", 32))
	require.NoError(t, err)
	payload, _ := testEIP3009Payload(t, PayTo, Amount)
	payload.Accepted.MaxTimeoutSeconds = 60
	payload.Accepted.Extra = map[string]interface{}{"paymentFlow": x402http.PaymentFlowUpfront}
	gate, err := x402http.New(x402http.Config{
		Requirements: types.PaymentRequirements{
			Scheme:            string(types.Exact),
			Network:           Network,
			Asset:             Token,
			Amount:            Amount,
			PayTo:             PayTo,
			MaxTimeoutSeconds: 60,
		},
		Facilitator:    facilitator,
		Resource:       &types.ResourceInfo{URL: "https://resource.example/paid"},
		RequestTimeout: requestTimeout,
	})
	require.NoError(t, err)
	var handlerRuns atomic.Int32
	handler := gate.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlerRuns.Add(1)
		settlement, ok := x402http.SettlementFrom(r.Context())
		if !ok {
			http.Error(w, "missing settlement", http.StatusInternalServerError)
			return
		}
		w.Write([]byte("paid: " + settlement.Transaction))
	}))
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/paid", nil)
	if reqCtx != nil {
		req = req.WithContext(reqCtx)
	}
	req.Header.Set(x402http.HeaderPaymentSignature, base64.StdEncoding.EncodeToString(raw))
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(rec, req)
	}()
	return rec, &handlerRuns, done
}

func TestEIP3009SettleReceiptWithoutMinedBlockMetadataIsPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	fixture := &evmRPCFixture{receiptStatus: 1, omitReceiptBlockNumber: true}

	res := runEVMFixtureSettle(t, fixture, ctx)

	require.False(t, res.Success)
	require.Equal(t, "transaction_pending", res.ErrorReason)
	require.Contains(t, res.ErrorMessage, "no mined block metadata")
	require.NotEmpty(t, res.Transaction)
	require.Equal(t, fixture.queriedTransactionHash(), res.Transaction)
	require.Equal(t, int32(1), fixture.sent.Load())
}

func TestEIP3009SettleCancelledRaceWithMinedReceiptIsPending(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fixture := &evmRPCFixture{receiptStatus: 1, onReceipt: cancel}

	res := runEVMFixtureSettle(t, fixture, ctx)

	require.False(t, res.Success)
	require.Equal(t, "transaction_pending", res.ErrorReason)
	require.Contains(t, res.ErrorMessage, "cancelled")
	require.NotEmpty(t, res.Transaction)
	require.Equal(t, fixture.queriedTransactionHash(), res.Transaction)
	require.Equal(t, int32(1), fixture.sent.Load())
}

func TestUpfrontGateRunsHandlerOnlyAfterConfirmedEVMReceipt(t *testing.T) {

	t.Run("handler runs only after confirmed receipt", func(t *testing.T) {
		fixture := &evmRPCFixture{receiptStatus: 1, entered: make(chan struct{}), release: make(chan struct{})}
		defer fixture.releaseReceipts()
		rec, runs, done := startEVMGateRequest(t, fixture, 5*time.Second, nil)

		waitClosed(t, fixture.entered, "receipt query")
		require.Zero(t, runs.Load(), "handler must not run before the mined receipt is confirmed")
		fixture.releaseReceipts()
		waitClosed(t, done, "gate request")

		require.Equal(t, int32(1), runs.Load())
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "paid: "+fixture.queriedTransactionHash(), rec.Body.String())
		settled := decodePaymentResponseHeader(t, rec)
		require.True(t, settled.Success)
		require.NotEmpty(t, settled.Transaction)
		require.Equal(t, fixture.queriedTransactionHash(), settled.Transaction)
		require.Equal(t, int32(1), fixture.sent.Load())
	})

	t.Run("reverted receipt does not run handler", func(t *testing.T) {
		fixture := &evmRPCFixture{receiptStatus: 0}
		rec, runs, done := startEVMGateRequest(t, fixture, 5*time.Second, nil)

		waitClosed(t, done, "gate request")

		require.Zero(t, runs.Load())
		requireUpfrontChallenge(t, rec)
		settled := decodePaymentResponseHeader(t, rec)
		require.False(t, settled.Success)
		require.Equal(t, types.ErrTransactionFailed.Error(), settled.ErrorReason)
		require.NotEmpty(t, settled.Transaction)
		require.Equal(t, fixture.queriedTransactionHash(), settled.Transaction)
		require.Equal(t, int32(1), fixture.sent.Load())
		require.Equal(t, int32(1), fixture.receipts.Load())
	})

	t.Run("unmined pending or dropped receipt does not run handler", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fixture := &evmRPCFixture{pendingReceipts: 1000000, receiptStatus: 1, onReceipt: cancel}
		rec, runs, done := startEVMGateRequest(t, fixture, 30*time.Second, ctx)

		waitClosed(t, done, "gate request")

		require.Zero(t, runs.Load())
		requireUpfrontChallenge(t, rec)
		settled := decodePaymentResponseHeader(t, rec)
		require.False(t, settled.Success)
		require.Equal(t, "transaction_pending", settled.ErrorReason)
		require.NotEmpty(t, settled.Transaction)
		require.Equal(t, fixture.queriedTransactionHash(), settled.Transaction)
		require.Equal(t, int32(1), fixture.sent.Load(), "facilitator must not resubmit an unconfirmed transaction")
	})

	t.Run("deadline race with mined receipt does not run handler", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fixture := &evmRPCFixture{receiptStatus: 1, entered: make(chan struct{}), release: make(chan struct{})}
		defer fixture.releaseReceipts()
		rec, runs, done := startEVMGateRequest(t, fixture, 30*time.Second, ctx)

		waitClosed(t, fixture.entered, "receipt query")
		require.Zero(t, runs.Load())
		cancel()
		fixture.releaseReceipts()
		waitClosed(t, done, "gate request")

		require.Zero(t, runs.Load(), "a receipt arriving after the deadline must not serve the resource")
		requireUpfrontChallenge(t, rec)
		settled := decodePaymentResponseHeader(t, rec)
		require.False(t, settled.Success)
		require.Equal(t, "transaction_pending", settled.ErrorReason)
		require.NotEmpty(t, settled.Transaction)
		require.Equal(t, fixture.queriedTransactionHash(), settled.Transaction)
		require.Equal(t, int32(1), fixture.sent.Load())
	})
}
