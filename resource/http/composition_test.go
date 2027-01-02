package x402http_test

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gosuda/x402-facilitator/api/client"
	"github.com/gosuda/x402-facilitator/resource/http"
	"github.com/gosuda/x402-facilitator/scheme/sui"
	suifacilitator "github.com/gosuda/x402-facilitator/scheme/sui/facilitator"
	suihttp "github.com/gosuda/x402-facilitator/scheme/sui/http"
	"github.com/gosuda/x402-facilitator/types"
)

var (
	_ x402http.Facilitator = (*client.Client)(nil)
	_ x402http.Facilitator = (*suifacilitator.SuiFacilitator)(nil)
)

var compRequirements = types.PaymentRequirements{
	Scheme:            string(types.Exact),
	Network:           "sui:testnet",
	Asset:             sui.TestnetUSDCType,
	Amount:            "10000",
	PayTo:             "0xabcd",
	MaxTimeoutSeconds: 60,
}

var compResource = &types.ResourceInfo{
	URL:         "https://resource.example/paid",
	Description: "paid resource",
	MimeType:    "application/json",
}

func compGateRequirements() types.PaymentRequirements {
	req := compRequirements
	req.Extra = map[string]any{"paymentFlow": x402http.PaymentFlowUpfront}
	return req
}

func compPayload() types.PaymentPayload {
	accepted := compGateRequirements()
	accepted.Extra["clientExtensions"] = "preserved-by-client"
	return types.PaymentPayload{
		X402Version: int(types.X402VersionV2),
		Payload:     map[string]any{"transaction": "c2lnbmVkLXBheW1lbnQ"},
		Accepted:    accepted,
	}
}

func compPaidRequest(t *testing.T, method, target string, body io.Reader) *http.Request {
	t.Helper()
	raw, err := json.Marshal(compPayload())
	require.NoError(t, err)
	req := httptest.NewRequest(method, target, body)
	req.Header.Set(x402http.HeaderPaymentSignature, string(raw))
	return req
}

func compDecodeReceipt(t *testing.T, encoded string) types.PaymentSettleResponse {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	var resp types.PaymentSettleResponse
	require.NoError(t, json.Unmarshal(raw, &resp))
	return resp
}

type compSettleRecorder struct {
	mu       sync.Mutex
	response *types.PaymentSettleResponse
	calls    int
	path     string
	request  types.PaymentSettleRequest
}

func (r *compSettleRecorder) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var settleReq types.PaymentSettleRequest
		if err := json.NewDecoder(req.Body).Decode(&settleReq); err != nil {
			http.Error(w, "invalid settle request", http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		r.calls++
		r.path = req.URL.Path
		r.request = settleReq
		resp := r.response
		r.mu.Unlock()
		data, err := json.Marshal(resp)
		if err != nil {
			http.Error(w, "failed to encode settle response", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}
}

func (r *compSettleRecorder) snapshot() (int, string, types.PaymentSettleRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls, r.path, r.request
}

func newCompFacilitatorServer(t *testing.T, response *types.PaymentSettleResponse) (*httptest.Server, *compSettleRecorder) {
	t.Helper()
	recorder := &compSettleRecorder{response: response}
	server := httptest.NewServer(recorder.handler())
	t.Cleanup(server.Close)
	return server, recorder
}

func newCompRemoteGate(t *testing.T, baseURL string) *x402http.Gate {
	t.Helper()
	remote, err := client.NewClient(baseURL)
	require.NoError(t, err)
	gate, err := x402http.New(x402http.Config{
		Requirements: compRequirements,
		Facilitator:  remote,
		Resource:     compResource,
	})
	require.NoError(t, err)
	return gate
}

func TestCompositionRemoteRefusalPreventsProtectedHandler(t *testing.T) {
	refusal := &types.PaymentSettleResponse{
		Success:      false,
		ErrorReason:  "insufficient_balance",
		ErrorMessage: "payer balance too low",
		Transaction:  "0xrefuseddigest",
		Payer:        "0xsender",
		Network:      types.Network("sui:testnet"),
	}
	facilitatorServer, recorded := newCompFacilitatorServer(t, refusal)
	gate := newCompRemoteGate(t, facilitatorServer.URL)

	downstream := false
	mux := http.NewServeMux()
	mux.Handle("/paid", gate.Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		downstream = true
	})))

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, compPaidRequest(t, http.MethodPost, "/paid", strings.NewReader(`{"name":"ada"}`)))

	require.Equal(t, http.StatusPaymentRequired, rec.Code)
	require.False(t, downstream, "remote refusal must prevent the protected handler")
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	receiptHeader := rec.Header().Get(x402http.HeaderPaymentResponse)
	require.NotEmpty(t, receiptHeader, "structured refusal keeps its receipt")
	require.Equal(t, receiptHeader, rec.Header().Get(x402http.HeaderXPaymentResponse))
	require.Equal(t, *refusal, compDecodeReceipt(t, receiptHeader))

	calls, path, settleReq := recorded.snapshot()
	require.Equal(t, 1, calls)
	require.Equal(t, "/settle", path)
	require.Equal(t, int(types.X402VersionV2), settleReq.PaymentPayload.X402Version)
	require.Equal(t, compPayload().Payload, settleReq.PaymentPayload.Payload)
	require.Equal(t, compPayload().Accepted, settleReq.PaymentPayload.Accepted)
	require.Equal(t, compGateRequirements(), settleReq.PaymentRequirements,
		"remote settle receives the gate contract, not client-added accepted fields")
}

type compCapturedRequest struct {
	method           string
	path             string
	query            string
	body             string
	traceID          string
	contentType      string
	paymentSignature string
	xPayment         string
	settlement       x402http.Settlement
	settlementOK     bool
}

func TestCompositionRemoteSuccessReceiptsAndPreservesRequest(t *testing.T) {
	settled := &types.PaymentSettleResponse{
		Success:     true,
		Transaction: "0xsettleddigest",
		Payer:       "0xsender",
		Network:     types.Network("sui:testnet"),
	}
	facilitatorServer, recorded := newCompFacilitatorServer(t, settled)
	gate := newCompRemoteGate(t, facilitatorServer.URL)

	capturedCh := make(chan compCapturedRequest, 1)
	mux := http.NewServeMux()
	mux.Handle("/paid", gate.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		settlement, settlementOK := x402http.SettlementFrom(r.Context())
		capturedCh <- compCapturedRequest{
			method:           r.Method,
			path:             r.URL.Path,
			query:            r.URL.RawQuery,
			body:             string(body),
			traceID:          r.Header.Get("X-Trace-Id"),
			contentType:      r.Header.Get("Content-Type"),
			paymentSignature: r.Header.Get(x402http.HeaderPaymentSignature),
			xPayment:         r.Header.Get(x402http.HeaderXPayment),
			settlement:       settlement,
			settlementOK:     settlementOK,
		}
		w.Header().Set("X-Resource", "paid")
		_, _ = w.Write([]byte("paid resource"))
	})))

	resourceServer := httptest.NewServer(mux)
	t.Cleanup(resourceServer.Close)

	rawPayload, err := json.Marshal(compPayload())
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, resourceServer.URL+"/paid?download=1", strings.NewReader(`{"name":"ada"}`))
	require.NoError(t, err)
	req.Header.Set(x402http.HeaderPaymentSignature, string(rawPayload))
	req.Header.Set("X-Trace-Id", "trace-1")
	req.Header.Set("Content-Type", "application/json")

	resp, err := resourceServer.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "paid resource", string(respBody))
	require.Equal(t, "paid", resp.Header.Get("X-Resource"))

	receiptHeader := resp.Header.Get(x402http.HeaderPaymentResponse)
	require.NotEmpty(t, receiptHeader)
	require.Equal(t, receiptHeader, resp.Header.Get(x402http.HeaderXPaymentResponse))
	require.Equal(t, *settled, compDecodeReceipt(t, receiptHeader))
	require.Equal(t, "private", resp.Header.Get("Cache-Control"))

	captured := <-capturedCh
	require.Equal(t, http.MethodPost, captured.method)
	require.Equal(t, "/paid", captured.path)
	require.Equal(t, "download=1", captured.query)
	require.Equal(t, `{"name":"ada"}`, captured.body)
	require.Equal(t, "trace-1", captured.traceID)
	require.Equal(t, "application/json", captured.contentType)
	require.Empty(t, captured.paymentSignature, "payment headers are stripped before forwarding")
	require.Empty(t, captured.xPayment)
	require.True(t, captured.settlementOK)
	require.Equal(t, settled.Transaction, captured.settlement.Transaction)
	require.Equal(t, settled.Network, captured.settlement.Network)
	require.Equal(t, settled.Payer, captured.settlement.Payer)

	calls, path, settleReq := recorded.snapshot()
	require.Equal(t, 1, calls)
	require.Equal(t, "/settle", path)
	require.Equal(t, compPayload().Payload, settleReq.PaymentPayload.Payload)
	require.Equal(t, compPayload().Accepted, settleReq.PaymentPayload.Accepted)
	require.Equal(t, compGateRequirements(), settleReq.PaymentRequirements)
}

func TestCompositionLocalSuiAndOptionalHelpersMountOnOrdinaryMux(t *testing.T) {
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Sui RPC on an unpaid or method-rejected request: %s", r.Method)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer rpc.Close()
	facilitator, err := suifacilitator.NewSuiFacilitator("sui:testnet", rpc.URL, "")
	require.NoError(t, err)
	defer func() { require.NoError(t, facilitator.Close()) }()

	gate, err := x402http.New(x402http.Config{
		Requirements: compRequirements,
		Facilitator:  facilitator,
		Resource:     compResource,
	})
	require.NoError(t, err)

	prepare, err := suihttp.NewPrepareHandler(suihttp.Config{
		Requirements:        compRequirements,
		ResourcePath:        "/paid",
		ResourceDescription: "paid resource",
		ResourceMimeType:    "application/json",
		Endpoints:           []string{rpc.URL},
	})
	require.NoError(t, err)

	downstream := false
	mux := http.NewServeMux()
	mux.Handle("/paid", gate.Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		downstream = true
	})))
	mux.Handle("/x402/prepare", prepare)
	mux.Handle("/x402/client.js", x402http.ClientHandler())

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/paid", nil))
	require.Equal(t, http.StatusPaymentRequired, rec.Code)
	require.False(t, downstream, "unpaid request must not reach the protected handler")

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x402/client.js", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/javascript; charset=utf-8", rec.Header().Get("Content-Type"))
	require.Contains(t, rec.Body.String(), "prepareX402Payment")
	require.Contains(t, rec.Body.String(), "/x402/prepare")

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x402/prepare", nil))
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	require.Equal(t, http.MethodPost, rec.Header().Get("Allow"))
}
