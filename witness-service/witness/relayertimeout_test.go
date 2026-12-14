package witness

import (
	"context"
	"math/big"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/pkg/errors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/ioTube/witness-service/grpc/services"
	"github.com/iotexproject/ioTube/witness-service/grpc/types"
	"github.com/iotexproject/ioTube/witness-service/util"
)

// silentRelayer accepts the call but never answers, like a relayer whose
// response was lost on a dropped connection.
type silentRelayer struct {
	services.UnimplementedRelayServiceServer
	release chan struct{}
}

func (r *silentRelayer) StaleHeights(ctx context.Context, _ *services.StaleHeightsRequest) (*services.StaleHeightsResponse, error) {
	select {
	case <-ctx.Done():
	case <-r.release:
	}
	return &services.StaleHeightsResponse{}, nil
}

func TestRelayerCallWithoutAnswerTimesOut(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	relayer := &silentRelayer{release: make(chan struct{})}
	services.RegisterRelayServiceServer(srv, relayer)
	go srv.Serve(lis)
	t.Cleanup(func() {
		close(relayer.release)
		srv.Stop()
	})

	old := relayerRPCTimeout
	relayerRPCTimeout = 200 * time.Millisecond
	t.Cleanup(func() { relayerRPCTimeout = old })

	tc := &tokenCashierBase{
		id:                  "test",
		relayerURL:          lis.Addr().String(),
		cashierContractAddr: util.ETHAddressToAddress(common.HexToAddress("0xc1")),
		signerAddr:          common.HexToAddress("0x5160").Bytes(),
	}
	done := make(chan error, 1)
	go func() { done <- tc.ProcessStales() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("ProcessStales returned nil, want a deadline error")
		}
		if status.Code(errors.Cause(err)) != codes.DeadlineExceeded {
			t.Fatalf("err %v, want DeadlineExceeded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ProcessStales still blocked on a relayer that never answers")
	}
}

func TestRelayerDeadlineInterceptorKeepsCallerDeadline(t *testing.T) {
	old := relayerRPCTimeout
	relayerRPCTimeout = time.Hour
	t.Cleanup(func() { relayerRPCTimeout = old })

	var got time.Time
	invoker := func(ctx context.Context, _ string, _, _ interface{}, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
		d, ok := ctx.Deadline()
		if !ok {
			t.Fatal("no deadline reached the invoker")
		}
		got = d
		return nil
	}

	// Caller deadlines shorter and longer than the fallback are both kept.
	for _, d := range []time.Duration{time.Second, 2 * time.Hour} {
		want := time.Now().Add(d)
		ctx, cancel := context.WithDeadline(context.Background(), want)
		err := relayerDeadlineInterceptor(ctx, "/m", nil, nil, nil, invoker)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if !got.Equal(want) {
			t.Fatalf("deadline %v, want caller's %v", got, want)
		}
	}

	before := time.Now()
	if err := relayerDeadlineInterceptor(context.Background(), "/m", nil, nil, nil, invoker); err != nil {
		t.Fatal(err)
	}
	if got.Before(before.Add(relayerRPCTimeout)) || got.After(time.Now().Add(relayerRPCTimeout)) {
		t.Fatalf("deadline %v, want now+%v", got, relayerRPCTimeout)
	}
}

type timeoutRelayer struct {
	services.RelayServiceClient
	timeoutIndex int64
	submitted    []int64
}

func (r *timeoutRelayer) Submit(_ context.Context, w *types.Witness, _ ...grpc.CallOption) (*services.WitnessSubmissionResponse, error) {
	r.submitted = append(r.submitted, w.Transfer.Index)
	if w.Transfer.Index == r.timeoutIndex {
		return nil, status.Error(codes.DeadlineExceeded, "context deadline exceeded")
	}
	return &services.WitnessSubmissionResponse{Success: true}, nil
}

func TestSubmitEachStopsAfterRelayerTimeout(t *testing.T) {
	transfer := func(index uint64) *Transfer {
		tr := sampleTransfer()
		tr.index = index
		tr.coToken = util.ETHAddressToAddress(common.HexToAddress("0xc0"))
		return tr
	}
	var stored []AbstractTransfer
	for i := uint64(1); i <= 4; i++ {
		stored = append(stored, transfer(i))
	}
	rec := &confirmRecorder{}
	tc := &tokenCashierBase{
		recorder:          rec,
		calcConfirmHeight: func(h uint64, _ uint16) (uint64, uint64, error) { return h, h, nil },
		pullTransfers: func(uint64, uint64) ([]AbstractTransfer, error) {
			var fresh []AbstractTransfer
			for i := uint64(1); i <= 4; i++ {
				fresh = append(fresh, transfer(i))
			}
			return fresh, nil
		},
		hasEnoughBalance: func(util.Address, *big.Int) bool { return true },
		signHandler: func(tr AbstractTransfer, _ []byte) (common.Hash, []byte, []byte, error) {
			return common.BigToHash(tr.Index()), []byte{1}, []byte{2}, nil
		},
	}
	relayer := &timeoutRelayer{timeoutIndex: 2}
	tc.submitEach(relayer, stored)

	if !reflect.DeepEqual(relayer.submitted, []int64{1, 2}) {
		t.Fatalf("submitted %v, want to stop after the timeout on 2", relayer.submitted)
	}
	if !reflect.DeepEqual(rec.confirmed, []uint64{1}) {
		t.Fatalf("confirmed %v, want only 1", rec.confirmed)
	}
}
