package suigrpc

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	rpcv2 "github.com/gosuda/x402-facilitator/scheme/sui/grpc/wire"
)

const (
	BcsNameTransactionData = "TransactionData"
	BcsNameUserSignature   = "UserSignature"
)

var (
	simulateTransactionReadMask = readMask(
		"transaction.effects.status",
		"transaction.effects.changed_objects",
		"transaction.balance_changes",
	)
	executedTransactionReadMask = readMask(
		"digest",
		"effects.status",
		"balance_changes",
		"checkpoint",
		"timestamp",
	)
	checkpointDigestReadMask = readMask("digest")
)

type GRPCClient struct {
	once      sync.Once
	transport http.Transport
}

func NewGRPCClient() *GRPCClient {
	return &GRPCClient{}
}

func (c *GRPCClient) initTransport() {
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)
	c.transport.Protocols = protocols
	c.transport.DisableCompression = true
}

func (c *GRPCClient) SimulateTransaction(ctx context.Context, endpoint string, txBytes []byte) (*rpcv2.SimulateTransactionResponse, error) {
	if len(txBytes) == 0 {
		return nil, errors.New("empty transaction")
	}
	return unary(ctx, c, endpoint, rpcv2.SimulateTransactionPath, &rpcv2.SimulateTransactionRequest{
		Transaction: transactionFromBCS(txBytes),
		ReadMask:    simulateTransactionReadMask,
	}, new(rpcv2.SimulateTransactionResponse))
}

func (c *GRPCClient) ExecuteTransaction(ctx context.Context, endpoint string, txBytes []byte, signatures [][]byte) (*rpcv2.ExecuteTransactionResponse, error) {
	if len(txBytes) == 0 {
		return nil, errors.New("empty transaction")
	}
	if len(signatures) == 0 {
		return nil, errors.New("empty signatures")
	}
	return unary(ctx, c, endpoint, rpcv2.ExecuteTransactionPath, &rpcv2.ExecuteTransactionRequest{
		Transaction: transactionFromBCS(txBytes),
		Signatures:  userSignatures(signatures),
		ReadMask:    executedTransactionReadMask,
	}, new(rpcv2.ExecuteTransactionResponse))
}

func (c *GRPCClient) GetTransaction(ctx context.Context, endpoint string, digest string) (*rpcv2.GetTransactionResponse, error) {
	digest = strings.TrimSpace(digest)
	if digest == "" {
		return nil, errors.New("empty transaction digest")
	}
	return unary(ctx, c, endpoint, rpcv2.GetTransactionPath, &rpcv2.GetTransactionRequest{
		Digest:   &digest,
		ReadMask: executedTransactionReadMask,
	}, new(rpcv2.GetTransactionResponse))
}

func (c *GRPCClient) GetServiceInfo(ctx context.Context, endpoint string) (*rpcv2.GetServiceInfoResponse, error) {
	return unary(ctx, c, endpoint, rpcv2.GetServiceInfoPath, &rpcv2.GetServiceInfoRequest{}, new(rpcv2.GetServiceInfoResponse))
}

func (c *GRPCClient) GetCheckpoint(ctx context.Context, endpoint string, sequence uint64) (*rpcv2.GetCheckpointResponse, error) {
	return unary(ctx, c, endpoint, rpcv2.GetCheckpointPath, &rpcv2.GetCheckpointRequest{
		SequenceNumber: &sequence,
		ReadMask:       checkpointDigestReadMask,
	}, new(rpcv2.GetCheckpointResponse))
}

func (c *GRPCClient) GetBalance(ctx context.Context, endpoint string, owner string, coinType string) (*rpcv2.GetBalanceResponse, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, errors.New("empty owner")
	}
	coinType = strings.TrimSpace(coinType)
	if coinType == "" {
		return nil, errors.New("empty coin type")
	}
	return unary(ctx, c, endpoint, rpcv2.GetBalancePath, &rpcv2.GetBalanceRequest{
		Owner:    &owner,
		CoinType: &coinType,
	}, new(rpcv2.GetBalanceResponse))
}

func (c *GRPCClient) ListOwnedObjects(ctx context.Context, endpoint string, req *rpcv2.ListOwnedObjectsRequest) (*rpcv2.ListOwnedObjectsResponse, error) {
	if req == nil {
		return nil, errors.New("nil list owned objects request")
	}
	return unary(ctx, c, endpoint, rpcv2.ListOwnedObjectsPath, req, new(rpcv2.ListOwnedObjectsResponse))
}

func (c *GRPCClient) VerifySignature(ctx context.Context, endpoint string, author string, txBytes []byte, signature string) (bool, error) {
	author = strings.TrimSpace(author)
	if author == "" {
		return false, errors.New("empty author")
	}
	signatureBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(signature))
	if err != nil {
		return false, err
	}
	response, err := unary(ctx, c, endpoint, rpcv2.VerifySignaturePath, &rpcv2.VerifySignatureRequest{
		Message: &rpcv2.Bcs{
			Name:  ptr(BcsNameTransactionData),
			Value: txBytes,
		},
		Signature: userSignature(signatureBytes),
		Address:   &author,
	}, new(rpcv2.VerifySignatureResponse))
	if err != nil {
		return false, err
	}
	return response.GetIsValid(), nil
}

func (c *GRPCClient) Close() error {
	if c != nil {
		c.once.Do(c.initTransport)
		c.transport.CloseIdleConnections()
	}
	return nil
}

func normalizeEndpoint(endpoint string) (string, error) {
	endpoint = strings.TrimSpace(endpoint)
	for _, prefix := range []string{"dns:///", "passthrough:///"} {
		if strings.HasPrefix(endpoint, prefix) {
			endpoint = strings.TrimSpace(strings.TrimPrefix(endpoint, prefix))
			break
		}
	}
	implicit := !strings.Contains(endpoint, "://")
	if implicit {
		if net.ParseIP(endpoint) != nil && strings.Contains(endpoint, ":") {
			endpoint = "[" + endpoint + "]"
		}
		endpoint = "https://" + endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	host := u.Hostname()
	if host == "" || u.User != nil {
		return "", errors.New("invalid Sui gRPC endpoint target")
	}
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	switch u.Scheme {
	case "http", "grpc":
		u.Scheme = "http"
	case "https", "grpcs":
		u.Scheme = "https"
		if implicit && (strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1") {
			u.Scheme = "http"
		}
	default:
		return "", fmt.Errorf("unsupported Sui gRPC endpoint scheme %q", u.Scheme)
	}
	return (&url.URL{Scheme: u.Scheme, Host: net.JoinHostPort(host, port)}).String(), nil
}

func transactionFromBCS(txBytes []byte) *rpcv2.Transaction {
	return &rpcv2.Transaction{
		Bcs: &rpcv2.Bcs{
			Name:  ptr(BcsNameTransactionData),
			Value: txBytes,
		},
	}
}

func userSignatures(signatures [][]byte) []*rpcv2.UserSignature {
	result := make([]*rpcv2.UserSignature, 0, len(signatures))
	for _, signature := range signatures {
		result = append(result, userSignature(signature))
	}
	return result
}

func userSignature(signature []byte) *rpcv2.UserSignature {
	return &rpcv2.UserSignature{
		Bcs: &rpcv2.Bcs{
			Name:  ptr(BcsNameUserSignature),
			Value: signature,
		},
	}
}

func readMask(paths ...string) *rpcv2.FieldMask {
	return &rpcv2.FieldMask{Paths: paths}
}

func ptr[T any](value T) *T {
	return &value
}
