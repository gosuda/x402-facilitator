package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	_ "github.com/gosuda/x402-facilitator/api/swagger"
	"github.com/labstack/echo/v4"
	echomiddleware "github.com/labstack/echo/v4/middleware"
	echoSwagger "github.com/swaggo/echo-swagger"

	"github.com/gosuda/x402-facilitator/api/middleware"
	"github.com/gosuda/x402-facilitator/scheme"
	"github.com/gosuda/x402-facilitator/types"
)

// @title        x402 Facilitator API
// @version      1.0
// @description  API server for x402 payment facilitator
type server struct {
	*echo.Echo
	facilitator         scheme.Facilitator
	maxRequestBodyBytes int64
	requestTimeout      time.Duration
	sem                 chan struct{}
}

var _ http.Handler = (*server)(nil)

// DefaultMaxRequestBodyBytes bounds the JSON body accepted by the verify and settle handlers. The 1 MiB default is far above a signed payment payload and its requirements, while capping per-request memory.
const DefaultMaxRequestBodyBytes int64 = 1 << 20

// DefaultMaxConcurrentRequests bounds the number of verify and settle requests processed concurrently.
const DefaultMaxConcurrentRequests = 8

// DefaultRequestTimeout bounds how long a verify or settle request may take.
const DefaultRequestTimeout = 30 * time.Second

// ServerOption configures a server created by NewServer.
type ServerOption func(*server)

// WithMaxRequestBodyBytes sets the maximum request body size in bytes. A non-positive limit keeps the existing value.
func WithMaxRequestBodyBytes(limit int64) ServerOption {
	return func(s *server) {
		if limit > 0 {
			s.maxRequestBodyBytes = limit
		}
	}
}

// WithMaxConcurrentRequests sets the maximum number of verify and settle requests processed concurrently. A non-positive limit keeps the existing value.
func WithMaxConcurrentRequests(limit int) ServerOption {
	return func(s *server) {
		if limit > 0 {
			s.sem = make(chan struct{}, limit)
		}
	}
}

// WithRequestTimeout sets the timeout for verify and settle requests. A non-positive timeout keeps the existing value.
func WithRequestTimeout(timeout time.Duration) ServerOption {
	return func(s *server) {
		if timeout > 0 {
			s.requestTimeout = timeout
		}
	}
}

func NewServer(facilitator scheme.Facilitator, opts ...ServerOption) *server {
	s := &server{
		Echo:                echo.New(),
		facilitator:         facilitator,
		maxRequestBodyBytes: DefaultMaxRequestBodyBytes,
		requestTimeout:      DefaultRequestTimeout,
	}

	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}

	if s.sem == nil {
		s.sem = make(chan struct{}, DefaultMaxConcurrentRequests)
	}

	s.Use(middleware.RequestID())
	s.Use(middleware.Logger())
	s.Use(middleware.ErrorWrapper())
	s.Use(echomiddleware.RecoverWithConfig(echomiddleware.RecoverConfig{
		DisableErrorHandler: true,
	}))
	s.Use(echomiddleware.CORS())

	s.POST("/verify", s.Verify)
	s.POST("/settle", s.Settle)
	s.GET("/supported", s.Supported)
	s.GET("/swagger/*", echoSwagger.WrapHandler)

	return s
}

// acquireWorkSlot takes a concurrency slot without blocking. The returned
// release function frees the slot. When no slot is available it sets a
// Retry-After header and returns a 503 error.
func (s *server) acquireWorkSlot(c echo.Context) (func(), error) {
	select {
	case s.sem <- struct{}{}:
		return func() {
			<-s.sem
		}, nil
	default:
		c.Response().Header().Set(echo.HeaderRetryAfter, "1")
		return nil, echo.NewHTTPError(http.StatusServiceUnavailable, "too many concurrent requests")
	}
}

func requestBodyTooLargeError() error {
	return echo.NewHTTPError(http.StatusRequestEntityTooLarge, "request body too large")
}

func isRequestBodyTooLarge(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

func drainRequestBodyTooLarge(r io.Reader) bool {
	_, err := io.Copy(io.Discard, r)
	return isRequestBodyTooLarge(err)
}

func (s *server) decodeRequestBody(c echo.Context, dst any, malformed string) error {
	req := c.Request()
	if req.Body == nil {
		return echo.NewHTTPError(http.StatusBadRequest, malformed)
	}
	limit := s.maxRequestBodyBytes
	if req.ContentLength > limit {
		return requestBodyTooLargeError()
	}
	limited := http.MaxBytesReader(c.Response().Writer, req.Body, limit)
	dec := json.NewDecoder(limited)
	if err := dec.Decode(dst); err != nil {
		if isRequestBodyTooLarge(err) || drainRequestBodyTooLarge(limited) {
			return requestBodyTooLargeError()
		}
		return echo.NewHTTPError(http.StatusBadRequest, malformed)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		if isRequestBodyTooLarge(err) || drainRequestBodyTooLarge(limited) {
			return requestBodyTooLargeError()
		}
		return echo.NewHTTPError(http.StatusBadRequest, malformed)
	}
	if drainRequestBodyTooLarge(limited) {
		return requestBodyTooLargeError()
	}
	return echo.NewHTTPError(http.StatusBadRequest, malformed)
}

// checkX402Version rejects payment payloads that do not target the v2
// protocol, the only version this facilitator implements.
func checkX402Version(version int) error {
	if version != int(types.X402VersionV2) {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("unsupported x402Version %d: only v2 (%d) is supported", version, int(types.X402VersionV2)))
	}
	return nil
}

// Settle handles payment settlement requests
// @Summary      Settle payment
// @Description  Settle a payment using the facilitator
// @Tags         payments
// @Accept       json
// @Produce      json
// @Param        body  body      types.PaymentSettleRequest  true  "Settlement request"
// @Success      200   {object}  types.PaymentSettleResponse
// @Failure      400   {object}  echo.HTTPError
// @Failure      413   {object}  echo.HTTPError
// @Failure      503   {object}  echo.HTTPError
// @Failure      504   {object}  echo.HTTPError
// @Failure      500   {object}  echo.HTTPError
// @Router       /settle [post]
func (s *server) Settle(c echo.Context) error {
	release, err := s.acquireWorkSlot(c)
	if err != nil {
		return err
	}
	defer release()

	settleRequest := &types.PaymentSettleRequest{}
	if err := s.decodeRequestBody(c, settleRequest, "Received malformed settlement request"); err != nil {
		return err
	}

	if err := checkX402Version(settleRequest.PaymentPayload.X402Version); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(c.Request().Context(), s.requestTimeout)
	defer cancel()

	settle, err := s.facilitator.Settle(ctx, &settleRequest.PaymentPayload, &settleRequest.PaymentRequirements)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return echo.NewHTTPError(http.StatusGatewayTimeout, err.Error())
		}
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	return c.JSON(http.StatusOK, settle)
}

// Verify handles payment verification requests
// @Summary      Verify payment
// @Description  Verify a payment using the facilitator
// @Tags         payments
// @Accept       json
// @Produce      json
// @Param        body  body      types.PaymentVerifyRequest  true  "Payment verification request"
// @Success      200   {object}  types.PaymentVerifyResponse
// @Failure      400   {object}  echo.HTTPError
// @Failure      413   {object}  echo.HTTPError
// @Failure      503   {object}  echo.HTTPError
// @Failure      504   {object}  echo.HTTPError
// @Failure      500   {object}  echo.HTTPError
// @Router       /verify [post]
func (s *server) Verify(c echo.Context) error {
	release, err := s.acquireWorkSlot(c)
	if err != nil {
		return err
	}
	defer release()

	requirement := &types.PaymentVerifyRequest{}
	if err := s.decodeRequestBody(c, requirement, "Received malformed payment requirements"); err != nil {
		return err
	}

	if err := checkX402Version(requirement.PaymentPayload.X402Version); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(c.Request().Context(), s.requestTimeout)
	defer cancel()

	verified, err := s.facilitator.Verify(ctx, &requirement.PaymentPayload, &requirement.PaymentRequirements)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return echo.NewHTTPError(http.StatusGatewayTimeout, err.Error())
		}
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}

	return c.JSON(http.StatusOK, verified)
}

// Supported returns the list of supported payment kinds
// @Summary      List supported kinds
// @Description  Get supported payment kinds
// @Tags         payments
// @Produce      json
// @Success      200  {object}  types.SupportedResponse
// @Failure      404  {object}  echo.HTTPError
// @Router       /supported [get]
func (s *server) Supported(c echo.Context) error {
	resp := s.facilitator.Supported()
	if resp == nil || len(resp.Kinds) == 0 {
		return echo.NewHTTPError(http.StatusNotFound, "No supported payment kinds found")
	}

	return c.JSON(http.StatusOK, resp)
}
