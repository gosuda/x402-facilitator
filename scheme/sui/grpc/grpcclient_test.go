package suigrpc

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	rpcv2 "github.com/gosuda/x402-facilitator/scheme/sui/grpc/wire"
)

func testServer(t *testing.T, tls bool, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewUnstartedServer(handler)
	if tls {
		s.EnableHTTP2 = true
		s.StartTLS()
	} else {
		s.Config.Protocols = new(http.Protocols)
		s.Config.Protocols.SetUnencryptedHTTP2(true)
		s.Start()
	}
	t.Cleanup(s.Close)
	return s
}

const emptyFrame = "\x00\x00\x00\x00\x00"

func TestUnaryHTTP2(t *testing.T) {
	for _, tls := range []bool{false, true} {
		peers := make(chan string, 3)
		s := testServer(t, tls, func(w http.ResponseWriter, r *http.Request) {
			peers <- r.RemoteAddr
			if r.ProtoMajor != 2 || (r.TLS != nil) != tls || r.Method != "POST" || r.URL.Path != rpcv2.GetServiceInfoPath {
				t.Errorf("unexpected request: %s %s %s TLS=%t", r.Method, r.URL, r.Proto, r.TLS != nil)
			}
			if r.Header.Get("Content-Type") != "application/grpc" || r.Header.Get("Te") != "trailers" || r.Header.Get("Accept-Encoding") != "" || !regexp.MustCompile(`^[1-9][0-9]{0,7}[numSMH]$`).MatchString(r.Header.Get("Grpc-Timeout")) {
				t.Errorf("unexpected headers: %v", r.Header)
			}
			if body, err := io.ReadAll(r.Body); err != nil || string(body) != emptyFrame {
				t.Errorf("request frame %x: %v", body, err)
			}
			w.Header().Set("Content-Type", "application/grpc+proto")
			w.Header().Set("Trailer", "Grpc-Status")
			io.WriteString(w, emptyFrame)
			w.Header().Set("Grpc-Status", "0")
		})
		c := NewGRPCClient()
		defer c.Close()
		alias := "dns:///" + s.Listener.Addr().String()
		if tls {
			untrusted := NewGRPCClient()
			defer untrusted.Close()
			if _, err := untrusted.GetServiceInfo(t.Context(), s.URL); err == nil {
				t.Fatal("accepted untrusted server certificate")
			}
			c.transport.TLSClientConfig = s.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			alias = "grpcs://" + s.Listener.Addr().String()
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		call := func(endpoint string) string {
			t.Helper()
			if _, err := c.GetServiceInfo(ctx, endpoint); err != nil {
				t.Fatal(err)
			}
			return <-peers
		}
		first := call(s.URL)
		if call(alias) != first {
			t.Error("connection not reused")
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		if call(s.URL) == first {
			t.Error("idle connection survived Close")
		}
	}
}

func TestUnaryRejectsInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		name, frame, status, want string
	}{
		{"trailers only", "", "7", "7: denied +reason"},
		{"status after message", emptyFrame, "13", "13: denied +reason"},
		{"no status", emptyFrame, "", "grpc-status"},
		{"invalid success", emptyFrame, "00", "grpc-status"},
		{"header success", emptyFrame, "0", "trailing status"},
		{"missing message", "", "0", "missing unary"},
		{"truncated header", "\x00", "0", "header"},
		{"truncated payload", "\x00\x00\x00\x00\x01", "0", "message"},
		{"compressed", "\x01\x00\x00\x00\x00", "0", "compression"},
		{"oversized", "\x00\x00\x40\x00\x01", "0", "too large"},
		{"duplicate message", emptyFrame + emptyFrame, "0", "extra data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t, false, func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/grpc")
				if tc.name == "trailers only" || tc.name == "header success" {
					w.Header().Set("Grpc-Status", tc.status)
					w.Header().Set("Grpc-Message", "denied%20+reason")
					io.WriteString(w, tc.frame)
					return
				}
				w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
				w.WriteHeader(200)
				io.WriteString(w, tc.frame)
				if tc.status != "" {
					w.Header().Set("Grpc-Status", tc.status)
				}
				w.Header().Set("Grpc-Message", "denied%20+reason")
			})
			c := NewGRPCClient()
			defer c.Close()
			if got, err := c.GetServiceInfo(t.Context(), s.URL); got != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, %v; want error containing %q", got, err, tc.want)
			}
		})
	}
}

func TestSubmissionNotReplayed(t *testing.T) {
	var calls atomic.Int32
	s := testServer(t, false, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, r.Body)
		http.Redirect(w, r, "/other", http.StatusFound)
	})
	c := NewGRPCClient()
	defer c.Close()
	call := func(endpoint string) error {
		_, err := c.ExecuteTransaction(t.Context(), endpoint, []byte{1}, [][]byte{{2}})
		return err
	}
	if err := call(s.URL); !errors.Is(err, ErrSubmissionUnknown) || calls.Load() != 1 {
		t.Fatalf("redirect: %v, calls: %d", err, calls.Load())
	}
	s.Close()
	refused := NewGRPCClient()
	defer refused.Close()
	_, err := refused.ExecuteTransaction(t.Context(), s.URL, []byte{1}, [][]byte{{2}})
	if err == nil || errors.Is(err, ErrSubmissionUnknown) {
		t.Fatalf("connection refused: %v", err)
	}
}

func TestCancelSubmission(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := testServer(t, false, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		cancel()
		<-r.Context().Done()
	})
	c := NewGRPCClient()
	defer c.Close()
	_, err := c.ExecuteTransaction(ctx, s.URL, []byte{1}, [][]byte{{2}})
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrSubmissionUnknown) {
		t.Fatal(err)
	}
}

func TestNormalizeEndpoint(t *testing.T) {
	for endpoint, want := range map[string]string{
		"dns:///example.com":       "https://example.com:443",
		"passthrough:///localhost": "http://localhost:443",
		"grpc://example.com":       "http://example.com:443",
		"http://example.com":       "http://example.com:80",
		"https://127.0.0.1:8443":   "https://127.0.0.1:8443",
		"[::1]":                    "http://[::1]:443",
		"dns:///":                  "",
		"https:///missing":         "",
		"ftp://example.com":        "",
	} {
		got, err := normalizeEndpoint(endpoint)
		if got != want || (err != nil) != (want == "") {
			t.Errorf("%s: got %q, %v; want %q", endpoint, got, err, want)
		}
	}
}
