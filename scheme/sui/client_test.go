package sui

import (
	"bytes"
	"context"
	"encoding/base64"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	suigrpc "github.com/gosuda/x402-facilitator/scheme/sui/grpc"
	rpcv2 "github.com/gosuda/x402-facilitator/scheme/sui/grpc/pb/sui/rpc/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestClientCallRejectsUninitializedGRPCClient(t *testing.T) {
	client := &Client{url: "127.0.0.1:50051"}

	err := client.call(context.Background(), func(context.Context, string) error {
		t.Fatal("action should not be called")
		return nil
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("expected uninitialized gRPC client error, got %v", err)
	}
}

// Keep the server on the full generated API, independent of the client codec.
type paymentNode struct {
	rpcv2.UnimplementedLedgerServiceServer
	rpcv2.UnimplementedTransactionExecutionServiceServer
	rpcv2.UnimplementedSignatureVerificationServiceServer
	tx []byte
}

const genesisDigest = "4btiuiMPvEENsttpZC7CZ53DruC3MAgfznDbASZ7DR6S"

func (n *paymentNode) GetServiceInfo(context.Context, *rpcv2.GetServiceInfoRequest) (*rpcv2.GetServiceInfoResponse, error) {
	return &rpcv2.GetServiceInfoResponse{Epoch: ptr(uint64(42))}, nil
}

func (n *paymentNode) GetCheckpoint(_ context.Context, req *rpcv2.GetCheckpointRequest) (*rpcv2.GetCheckpointResponse, error) {
	if _, ok := req.GetCheckpointId().(*rpcv2.GetCheckpointRequest_SequenceNumber); !ok || req.GetSequenceNumber() != 0 {
		return nil, status.Error(codes.InvalidArgument, "explicit genesis sequence required")
	}
	return &rpcv2.GetCheckpointResponse{Checkpoint: &rpcv2.Checkpoint{Digest: ptr(genesisDigest)}}, nil
}

func (n *paymentNode) GetTransaction(_ context.Context, req *rpcv2.GetTransactionRequest) (*rpcv2.GetTransactionResponse, error) {
	tx := suiExecutedTransactionGRPCResult(req.GetDigest(), "0xabc", TestnetUSDCType, "123")
	tx.Checkpoint = ptr(uint64(0))
	tx.Timestamp = &timestamppb.Timestamp{Seconds: 123, Nanos: 456000000}
	return &rpcv2.GetTransactionResponse{Transaction: tx}, nil
}

func (n *paymentNode) SimulateTransaction(_ context.Context, req *rpcv2.SimulateTransactionRequest) (*rpcv2.SimulateTransactionResponse, error) {
	bcs := req.GetTransaction().GetBcs()
	if bcs.GetName() != "TransactionData" || !bytes.Equal(bcs.GetValue(), n.tx) {
		return nil, status.Error(codes.InvalidArgument, "incorrect BCS transaction")
	}
	tx := suiExecutedTransactionGRPCResult("", "0xabc", TestnetUSDCType, "123")
	tx.Effects.ChangedObjects = []*rpcv2.ChangedObject{{
		ObjectId: ptr("0x123"), OutputDigest: ptr(genesisDigest), OutputVersion: ptr(uint64(3)),
		OutputState: rpcv2.ChangedObject_OUTPUT_OBJECT_STATE_OBJECT_WRITE.Enum(),
		IdOperation: rpcv2.ChangedObject_CREATED.Enum(),
	}}
	return &rpcv2.SimulateTransactionResponse{Transaction: tx}, nil
}

func (n *paymentNode) VerifySignature(_ context.Context, req *rpcv2.VerifySignatureRequest) (*rpcv2.VerifySignatureResponse, error) {
	sig := req.GetSignature().GetBcs()
	valid := req.GetAddress() == "0x123" && req.GetMessage().GetName() == "TransactionData" &&
		bytes.Equal(req.GetMessage().GetValue(), n.tx) && sig.GetName() == "UserSignature" &&
		bytes.Equal(sig.GetValue(), []byte("signature"))
	return &rpcv2.VerifySignatureResponse{IsValid: &valid}, nil
}

func TestPaymentRPCInteroperability(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := BuildGaslessStablecoinTransferTransaction(ctx, GaslessStablecoinTransfer{
		Sender: "0x123", Recipient: "0xabc", Network: "sui:testnet", Asset: "USDC",
		Amount: "123", Expiration: testValidDuringExpiration(t),
	})
	require.NoError(t, err)
	node := &paymentNode{tx: tx}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	rpcv2.RegisterLedgerServiceServer(server, node)
	rpcv2.RegisterTransactionExecutionServiceServer(server, node)
	rpcv2.RegisterSignatureVerificationServiceServer(server, node)
	go func() { _ = server.Serve(ln) }()
	defer server.Stop()
	client := NewClientWithEndpoints(ln.Addr().String(), nil)
	defer client.Close()

	exp, err := client.ResolveGaslessStablecoinExpiration(ctx, "")
	require.NoError(t, err)
	require.Equal(t, genesisDigest, exp.ValidDuring.Chain.String())
	require.Equal(t, uint64(43), *exp.ValidDuring.MaxEpoch)
	digest, err := TransactionDigest(tx)
	require.NoError(t, err)
	got, err := client.GetTransactionBlock(ctx, digest)
	require.NoError(t, err)
	require.Equal(t, digest, got.Digest.String())
	require.Equal(t, "0", *got.Checkpoint)
	require.Equal(t, "123456", *got.TimestampMs)
	require.Equal(t, "123", TransactionResultBalanceDelta(got, "0xabc", TestnetUSDCType).String())

	dry, err := client.DryRunTransactionBlock(ctx, base64.StdEncoding.EncodeToString(tx))
	require.NoError(t, err)
	require.True(t, dry.Success())
	require.ErrorContains(t, dry.ValidateGaslessStablecoinPayment(TestnetUSDCType), "writes objects")
	for _, sig := range []string{"signature", "different"} {
		valid, err := client.VerifyZkLoginSignature(ctx, "0x123", tx, base64.StdEncoding.EncodeToString([]byte(sig)))
		require.NoError(t, err)
		require.Equal(t, sig == "signature", valid)
	}
}

func TestExecutionDoesNotReplayAfterSubmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var submissions atomic.Int32
	first, stop := newSuiTransactionGRPCTestServer(t, &suiTransactionGRPCTestServer{
		execute: func(context.Context, *rpcv2.ExecuteTransactionRequest) (*rpcv2.ExecuteTransactionResponse, error) {
			submissions.Add(1)
			return nil, status.Error(codes.Unavailable, "lost result")
		},
	})
	defer stop()
	second, stopSecond := newSuiTransactionGRPCTestServer(t, &suiTransactionGRPCTestServer{
		execute: func(context.Context, *rpcv2.ExecuteTransactionRequest) (*rpcv2.ExecuteTransactionResponse, error) {
			submissions.Add(1)
			return &rpcv2.ExecuteTransactionResponse{Transaction: suiExecutedTransactionGRPCResult(genesisDigest, "", "", "")}, nil
		},
		getBalance: func(context.Context, *rpcv2.GetBalanceRequest) (*rpcv2.GetBalanceResponse, error) {
			return suiBalanceGRPCResult(TestnetUSDCType, 42, 0), nil
		},
	})
	defer stopSecond()
	client := NewClientWithEndpoints("unsupported://node", []string{first, second})
	defer client.Close()
	_, err := client.ExecuteTransactionBlock(ctx, "AQ==", []string{"Ag=="})
	require.ErrorIs(t, err, suigrpc.ErrSubmissionUnknown)
	require.Equal(t, int32(1), submissions.Load())

	// Read-only calls still fail over on a server error.
	balance, err := client.AddressBalance(ctx, "0x123", TestnetUSDCType)
	require.NoError(t, err)
	require.Equal(t, uint64(42), balance)
	require.Equal(t, second, client.ActiveEndpoint())
}
