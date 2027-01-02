package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/gosuda/x402-facilitator/scheme"
	"github.com/gosuda/x402-facilitator/types"
)

// stubFacilitator records calls so tests can assert the version gate runs
// before any facilitator logic.
type stubFacilitator struct {
	verifyCalls int
	settleCalls int
}

func (f *stubFacilitator) Verify(_ context.Context, _ *types.PaymentPayload, _ *types.PaymentRequirements) (*types.PaymentVerifyResponse, error) {
	f.verifyCalls++
	return &types.PaymentVerifyResponse{IsValid: true, Payer: "0xpayer"}, nil
}

func (f *stubFacilitator) Settle(_ context.Context, _ *types.PaymentPayload, _ *types.PaymentRequirements) (*types.PaymentSettleResponse, error) {
	f.settleCalls++
	return &types.PaymentSettleResponse{Success: true, Transaction: "0xtx", Network: "eip155:84532"}, nil
}

func (f *stubFacilitator) Supported() *types.SupportedResponse {
	return &types.SupportedResponse{Kinds: []types.SupportedKind{{
		X402Version: int(types.X402VersionV2),
		Scheme:      string(types.Exact),
		Network:     "eip155:84532",
	}}, Extensions: []string{}, Signers: map[string][]string{}}
}

var _ scheme.Facilitator = (*stubFacilitator)(nil)

type bodyLimitCountingReader struct {
	inner   io.Reader
	counted int64
}

func (r *bodyLimitCountingReader) Read(p []byte) (int, error) {
	n, err := r.inner.Read(p)
	r.counted += int64(n)
	return n, err
}

func servePost(t *testing.T, h http.Handler, path string, body io.Reader, contentLength int64) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, body)
	req.ContentLength = contentLength
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func backendCalls(f *stubFacilitator) int {
	return f.verifyCalls + f.settleCalls
}

func postJSON(t *testing.T, h http.Handler, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestVerifyRejectsUnsupportedX402Version(t *testing.T) {
	stub := &stubFacilitator{}
	srv := NewServer(stub)

	for _, version := range []int{0, 1} {
		rec := postJSON(t, srv, "/verify", types.PaymentVerifyRequest{
			PaymentPayload: types.PaymentPayload{X402Version: version},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, "x402Version %d must be rejected", version)
		require.Contains(t, rec.Body.String(), "unsupported x402Version")
	}
	require.Zero(t, stub.verifyCalls, "facilitator must not be invoked for rejected versions")

	rec := postJSON(t, srv, "/verify", types.PaymentVerifyRequest{
		PaymentPayload: types.PaymentPayload{X402Version: int(types.X402VersionV2)},
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 1, stub.verifyCalls)
}

func TestSettleRejectsUnsupportedX402Version(t *testing.T) {
	stub := &stubFacilitator{}
	srv := NewServer(stub)

	for _, version := range []int{0, 1} {
		rec := postJSON(t, srv, "/settle", types.PaymentSettleRequest{
			PaymentPayload: types.PaymentPayload{X402Version: version},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, "x402Version %d must be rejected", version)
		require.Contains(t, rec.Body.String(), "unsupported x402Version")
	}
	require.Zero(t, stub.settleCalls, "facilitator must not be invoked for rejected versions")

	rec := postJSON(t, srv, "/settle", types.PaymentSettleRequest{
		PaymentPayload: types.PaymentPayload{X402Version: int(types.X402VersionV2)},
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 1, stub.settleCalls)
}

func TestBodyLimitRejectsOversizedBeforeBackend(t *testing.T) {
	limit := int(DefaultMaxRequestBodyBytes)

	for _, endpoint := range []string{"/verify", "/settle"} {
		var validJSON []byte
		var err error
		if endpoint == "/verify" {
			validJSON, err = json.Marshal(types.PaymentVerifyRequest{
				PaymentPayload: types.PaymentPayload{X402Version: int(types.X402VersionV2)},
			})
		} else {
			validJSON, err = json.Marshal(types.PaymentSettleRequest{
				PaymentPayload: types.PaymentPayload{X402Version: int(types.X402VersionV2)},
			})
		}
		require.NoError(t, err)

		t.Run(endpoint+"/oversized_known_content_length", func(t *testing.T) {
			stub := &stubFacilitator{}
			srv := NewServer(stub)

			body := string(validJSON) + strings.Repeat(" ", limit+1-len(validJSON))
			require.Len(t, body, limit+1)
			rec := servePost(t, srv, endpoint, strings.NewReader(body), int64(limit+1))
			require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
			require.Zero(t, backendCalls(stub))
		})

		t.Run(endpoint+"/exactly_at_limit_streamed", func(t *testing.T) {
			stub := &stubFacilitator{}
			srv := NewServer(stub)

			body := string(validJSON) + strings.Repeat(" ", limit-len(validJSON))
			require.Len(t, body, limit)
			counter := &bodyLimitCountingReader{inner: strings.NewReader(body)}
			rec := servePost(t, srv, endpoint, counter, -1)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, 1, backendCalls(stub))
		})

		t.Run(endpoint+"/oversized_streamed_padding", func(t *testing.T) {
			stub := &stubFacilitator{}
			srv := NewServer(stub)

			body := string(bytes.TrimSuffix(validJSON, []byte("}"))) + `,"padding":"` + strings.Repeat("x", 8<<20) + `"}`
			counter := &bodyLimitCountingReader{inner: strings.NewReader(body)}
			rec := servePost(t, srv, endpoint, counter, -1)
			require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
			require.Zero(t, backendCalls(stub))
			require.LessOrEqual(t, counter.counted, int64(limit)+1)
		})

		t.Run(endpoint+"/oversized_streamed_trailing_bytes", func(t *testing.T) {
			stub := &stubFacilitator{}
			srv := NewServer(stub)

			counter := &bodyLimitCountingReader{inner: strings.NewReader(string(validJSON) + strings.Repeat("x", 2<<20))}
			rec := servePost(t, srv, endpoint, counter, -1)
			require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
			require.Zero(t, backendCalls(stub))
		})

		t.Run(endpoint+"/malformed_small_bodies", func(t *testing.T) {
			stub := &stubFacilitator{}
			srv := NewServer(stub)

			for _, body := range []string{"{", string(validJSON) + "{}"} {
				rec := servePost(t, srv, endpoint, strings.NewReader(body), int64(len(body)))
				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.Zero(t, backendCalls(stub))
			}
		})
	}
}

type blockingFacilitator struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
	fail    atomic.Bool
}

func (f *blockingFacilitator) wait(ctx context.Context) error {
	f.calls.Add(1)
	select {
	case f.entered <- struct{}{}:
	default:
	}
	select {
	case <-f.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	if f.fail.Load() {
		return errors.New("backend failed")
	}
	return nil
}

func (f *blockingFacilitator) Verify(ctx context.Context, _ *types.PaymentPayload, _ *types.PaymentRequirements) (*types.PaymentVerifyResponse, error) {
	if err := f.wait(ctx); err != nil {
		return nil, err
	}
	return &types.PaymentVerifyResponse{IsValid: true, Payer: "0xpayer"}, nil
}

func (f *blockingFacilitator) Settle(ctx context.Context, _ *types.PaymentPayload, _ *types.PaymentRequirements) (*types.PaymentSettleResponse, error) {
	if err := f.wait(ctx); err != nil {
		return nil, err
	}
	return &types.PaymentSettleResponse{Success: true, Transaction: "0xtx", Network: "eip155:84532"}, nil
}

func (f *blockingFacilitator) Supported() *types.SupportedResponse {
	return &types.SupportedResponse{Kinds: []types.SupportedKind{{
		X402Version: int(types.X402VersionV2),
		Scheme:      string(types.Exact),
		Network:     "eip155:84532",
	}}, Extensions: []string{}, Signers: map[string][]string{}}
}

var _ scheme.Facilitator = (*blockingFacilitator)(nil)

func TestConfiguredBodyLimitBoundsStreamedVerifyAndSettle(t *testing.T) {
	for _, endpoint := range []string{"/verify", "/settle"} {
		var validJSON []byte
		var err error
		if endpoint == "/verify" {
			validJSON, err = json.Marshal(types.PaymentVerifyRequest{
				PaymentPayload: types.PaymentPayload{X402Version: int(types.X402VersionV2)},
			})
		} else {
			validJSON, err = json.Marshal(types.PaymentSettleRequest{
				PaymentPayload: types.PaymentPayload{X402Version: int(types.X402VersionV2)},
			})
		}
		require.NoError(t, err)
		limit := len(validJSON) + 16

		t.Run(endpoint+"/at_limit_streamed", func(t *testing.T) {
			stub := &stubFacilitator{}
			srv := NewServer(stub, WithMaxRequestBodyBytes(int64(limit)))

			body := string(validJSON) + strings.Repeat(" ", limit-len(validJSON))
			require.Len(t, body, limit)
			counter := &bodyLimitCountingReader{inner: strings.NewReader(body)}
			rec := servePost(t, srv, endpoint, counter, -1)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, 1, backendCalls(stub))
		})

		t.Run(endpoint+"/over_limit_streamed", func(t *testing.T) {
			stub := &stubFacilitator{}
			srv := NewServer(stub, WithMaxRequestBodyBytes(int64(limit)))

			body := string(validJSON) + strings.Repeat(" ", limit+1-len(validJSON))
			require.Len(t, body, limit+1)
			counter := &bodyLimitCountingReader{inner: strings.NewReader(body)}
			rec := servePost(t, srv, endpoint, counter, -1)
			require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
			require.Zero(t, backendCalls(stub))
			require.LessOrEqual(t, counter.counted, int64(limit)+1)
		})
	}
}

func TestConcurrentAdmissionRejectsSecondAndRecovers(t *testing.T) {
	stub := &blockingFacilitator{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	srv := NewServer(stub, WithMaxConcurrentRequests(1))

	verifyReq := types.PaymentVerifyRequest{
		PaymentPayload: types.PaymentPayload{X402Version: int(types.X402VersionV2)},
	}
	raw, err := json.Marshal(verifyReq)
	require.NoError(t, err)

	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/verify", bytes.NewReader(raw))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		result <- rec
	}()

	select {
	case <-stub.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not enter backend")
	}

	rec := postJSON(t, srv, "/settle", types.PaymentSettleRequest{
		PaymentPayload: types.PaymentPayload{X402Version: int(types.X402VersionV2)},
	})
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, "1", rec.Header().Get("Retry-After"))
	require.Equal(t, int32(1), stub.calls.Load())

	close(stub.release)

	select {
	case rec := <-result:
		require.Equal(t, http.StatusOK, rec.Code)
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not complete after release")
	}

	rec = postJSON(t, srv, "/verify", verifyReq)
	require.Equal(t, http.StatusOK, rec.Code)

	stub.fail.Store(true)
	rec = postJSON(t, srv, "/verify", verifyReq)
	require.Equal(t, http.StatusInternalServerError, rec.Code)

	stub.fail.Store(false)
	rec = postJSON(t, srv, "/verify", verifyReq)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestRequestTimeoutBoundsBackendWork(t *testing.T) {
	stub := &blockingFacilitator{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	srv := NewServer(stub, WithRequestTimeout(50*time.Millisecond), WithMaxConcurrentRequests(1))

	for i := 0; i < 2; i++ {
		start := time.Now()
		rec := postJSON(t, srv, "/verify", types.PaymentVerifyRequest{
			PaymentPayload: types.PaymentPayload{X402Version: int(types.X402VersionV2)},
		})
		elapsed := time.Since(start)
		require.Equal(t, http.StatusGatewayTimeout, rec.Code)
		require.True(t, elapsed < 5*time.Second, "request %d took %v, want under 5s", i, elapsed)
	}
	require.Equal(t, int32(2), stub.calls.Load())
}
