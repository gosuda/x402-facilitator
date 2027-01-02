package wire

import (
	"bytes"
	"testing"
	"time"

	pb "github.com/gosuda/x402-facilitator/scheme/sui/grpc/pb/sui/rpc/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestCheckpointZeroPresence(t *testing.T) {
	var zero uint64
	request := GetCheckpointRequest{SequenceNumber: &zero, ReadMask: &FieldMask{Paths: []string{"digest"}}}
	var decoded pb.GetCheckpointRequest
	if err := proto.Unmarshal(request.Marshal(), &decoded); err != nil {
		t.Fatal(err)
	}
	if _, ok := decoded.CheckpointId.(*pb.GetCheckpointRequest_SequenceNumber); !ok || decoded.GetSequenceNumber() != 0 {
		t.Fatalf("missing explicit checkpoint zero: %v", &decoded)
	}
}

func TestMergeTransaction(t *testing.T) {
	var data []byte
	for _, tx := range []*pb.ExecutedTransaction{
		{Checkpoint: proto.Uint64(0), Timestamp: &timestamppb.Timestamp{Seconds: -1, Nanos: 1}, Transaction: &pb.Transaction{Sender: proto.String("ignored")}},
		{Effects: &pb.TransactionEffects{ChangedObjects: []*pb.ChangedObject{{IdOperation: pb.ChangedObject_CREATED.Enum()}}}},
	} {
		b, err := proto.Marshal(&pb.GetTransactionResponse{Transaction: tx})
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, b...)
	}
	var response GetTransactionResponse
	if err := response.Unmarshal(data); err != nil {
		t.Fatal(err)
	}
	tx := response.GetTransaction()
	if tx == nil || tx.Checkpoint == nil || tx.GetCheckpoint() != 0 || tx.Timestamp == nil || tx.Timestamp.AsTime() != time.Unix(-1, 1).UTC() {
		t.Fatalf("lost checkpoint or timestamp: %+v", tx)
	}
	if objects := tx.GetEffects().GetChangedObjects(); len(objects) != 1 || objects[0].GetIdOperation() != ChangedObject_CREATED {
		t.Fatalf("unexpected changes: %v", objects)
	}
}

func TestSkipUnknownFields(t *testing.T) {
	var response VerifySignatureResponse
	data := []byte{0x53, 0x59, 1, 2, 3, 4, 5, 6, 7, 8, 0x54, 0x65, 1, 2, 3, 4, 0x68, 0x80, 1, 0x72, 1, 9, 8, 1}
	if err := response.Unmarshal(data); err != nil || !response.GetIsValid() {
		t.Fatalf("failed to skip unknown fields: %v", err)
	}
	if err := response.Unmarshal(nil); err != nil || response.IsValid != nil {
		t.Fatal("unmarshal retained previous value")
	}
}

func TestRejectMalformed(t *testing.T) {
	for _, b := range [][]byte{
		{0}, {8, 1}, {10, 2, 8}, {10, 1, 10}, {10, 3, 10, 1, 0xff},
		{0x53, 0x5c}, {0x51, 1}, {0x55, 1}, {0x56}, {0x57},
		{0x80, 0x80, 0x80, 0x80, 0x10, 1},
		append([]byte{10}, bytes.Repeat([]byte{0xff}, 10)...),
		append(bytes.Repeat([]byte{0x53}, 65), bytes.Repeat([]byte{0x54}, 65)...),
	} {
		var response GetTransactionResponse
		if response.Unmarshal(b) == nil {
			t.Errorf("accepted malformed input %x", b)
		}
	}
}
