package suigrpc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	rpcv2 "github.com/gosuda/x402-facilitator/scheme/sui/grpc/wire"
)

// ErrSubmissionUnknown means the transaction may have reached the server.
var ErrSubmissionUnknown = errors.New("Sui transaction submission outcome unknown")

const maxResponseSize = 4 << 20 // grpc-go's default receive limit

func unary[T interface{ Unmarshal([]byte) error }](ctx context.Context, c *GRPCClient, endpoint, path string, in interface{ Marshal() []byte }, out T) (T, error) {
	var zero T
	if c == nil {
		return zero, errors.New("nil Sui gRPC client")
	}
	base, err := normalizeEndpoint(endpoint)
	if err != nil {
		return zero, err
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	var connected atomic.Bool
	if path == rpcv2.ExecuteTransactionPath {
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
		})
	}
	if err := c.invoke(ctx, base+path, in.Marshal(), out); err != nil {
		if connected.Load() {
			err = errors.Join(ErrSubmissionUnknown, err)
		}
		return zero, err
	}
	return out, nil
}

func (c *GRPCClient) invoke(ctx context.Context, target string, data []byte, out interface{ Unmarshal([]byte) error }) error {
	if uint64(len(data)) > 1<<32-1 {
		return errors.New("gRPC request too large")
	}
	var frame [5]byte
	binary.BigEndian.PutUint32(frame[1:], uint32(len(data)))
	// Keep GetBody nil: a POST (especially ExecuteTransaction) must not be replayed.
	body := io.MultiReader(bytes.NewReader(frame[:]), bytes.NewReader(data))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, body)
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(data)) + 5
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Te", "trailers")
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return context.DeadlineExceeded
		}
		req.Header.Set("Grpc-Timeout", grpcTimeout(remaining))
	}
	c.once.Do(c.initTransport)
	// RoundTrip makes a single exchange, without following redirects.
	resp, err := c.transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected gRPC HTTP response: %s %s", resp.Proto, resp.Status)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || (mediaType != "application/grpc" && mediaType != "application/grpc+proto") {
		return fmt.Errorf("unexpected gRPC content type %q", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("Content-Encoding") != "" {
		return errors.New("unsupported HTTP content encoding")
	}
	if encoding := resp.Header.Get("Grpc-Encoding"); encoding != "" && encoding != "identity" {
		return fmt.Errorf("unsupported gRPC encoding %q", encoding)
	}
	if resp.Header.Values("Grpc-Status") != nil {
		if err := checkStatus(resp.Header); err != nil {
			return err
		}
		return errors.New("gRPC success without trailing status")
	}
	_, err = io.ReadFull(resp.Body, frame[:])
	if err == io.EOF {
		if err := checkStatus(resp.Trailer); err != nil {
			return err
		}
		return errors.New("missing unary gRPC message")
	}
	if err != nil {
		return fmt.Errorf("reading gRPC header: %w", err)
	}
	if frame[0] != 0 {
		return fmt.Errorf("unsupported gRPC compression flag %d", frame[0])
	}
	size := binary.BigEndian.Uint32(frame[1:])
	if size > maxResponseSize {
		return fmt.Errorf("gRPC message too large: %d bytes", size)
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(resp.Body, payload); err != nil {
		return fmt.Errorf("reading gRPC message: %w", err)
	}
	// Reading to EOF populates Trailer. A unary response has exactly one frame.
	if _, err := io.ReadFull(resp.Body, frame[:1]); err == nil {
		return errors.New("extra data after unary gRPC message")
	} else if err != io.EOF {
		return fmt.Errorf("reading gRPC trailers: %w", err)
	}
	if err := checkStatus(resp.Trailer); err != nil {
		return err
	}
	return out.Unmarshal(payload)
}

func checkStatus(h http.Header) error {
	values := h.Values("Grpc-Status")
	if len(values) != 1 || values[0] == "" {
		return errors.New("missing or ambiguous grpc-status")
	}
	if values[0] == "0" {
		return nil
	}
	message := h.Get("Grpc-Message")
	if decoded, err := url.PathUnescape(message); err == nil {
		message = decoded
	}
	return fmt.Errorf("grpc-status %s: %s", values[0], message)
}

func grpcTimeout(d time.Duration) string {
	// Use the finest unit that fits in eight digits, rounding up.
	for i, unit := range [...]time.Duration{time.Nanosecond, time.Microsecond, time.Millisecond, time.Second, time.Minute, time.Hour} {
		if n := (d-1)/unit + 1; n < 100000000 {
			return strconv.FormatInt(int64(n), 10) + string("numSMH"[i])
		}
	}
	panic("unrepresentable duration")
}
