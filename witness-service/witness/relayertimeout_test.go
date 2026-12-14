package witness

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/pkg/errors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/ioTube/witness-service/grpc/services"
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

	want := time.Now().Add(time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), want)
	defer cancel()
	if err := relayerDeadlineInterceptor(ctx, "/m", nil, nil, nil, invoker); err != nil {
		t.Fatal(err)
	}
	if !got.Equal(want) {
		t.Fatalf("deadline %v, want caller's %v", got, want)
	}

	before := time.Now()
	if err := relayerDeadlineInterceptor(context.Background(), "/m", nil, nil, nil, invoker); err != nil {
		t.Fatal(err)
	}
	if got.Before(before.Add(relayerRPCTimeout)) || got.After(time.Now().Add(relayerRPCTimeout)) {
		t.Fatalf("deadline %v, want now+%v", got, relayerRPCTimeout)
	}
}
