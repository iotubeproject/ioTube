package witness

import (
	"bytes"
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

	// 2 keeps timing out: the next cycles try it last, so 3 and 4 still go
	// through, and each cycle stops at most once.
	for cycle := 0; cycle < 2; cycle++ {
		relayer.submitted, rec.confirmed = nil, nil
		tc.submitEach(relayer, stored)
		if !reflect.DeepEqual(relayer.submitted, []int64{1, 3, 4, 2}) {
			t.Fatalf("cycle %d submitted %v, want 2 last", cycle, relayer.submitted)
		}
		if !reflect.DeepEqual(rec.confirmed, []uint64{1, 3, 4}) {
			t.Fatalf("cycle %d confirmed %v", cycle, rec.confirmed)
		}
	}

	// Once 2 answers again it is forgotten and the original order returns.
	relayer.timeoutIndex = 0
	relayer.submitted = nil
	tc.submitEach(relayer, stored)
	relayer.submitted = nil
	tc.submitEach(relayer, stored)
	if !reflect.DeepEqual(relayer.submitted, []int64{1, 2, 3, 4}) {
		t.Fatalf("submitted %v after recovery, want original order", relayer.submitted)
	}
}

// slowCheckRelayer never answers Check for one transfer ID.
type slowCheckRelayer struct {
	services.UnimplementedRelayServiceServer
	slowID  []byte
	release chan struct{}
}

func (r *slowCheckRelayer) Check(ctx context.Context, req *services.CheckRequest) (*services.CheckResponse, error) {
	if bytes.Equal(req.Id, r.slowID) {
		select {
		case <-ctx.Done():
		case <-r.release:
		}
	}
	return &services.CheckResponse{Status: services.Status_SETTLED}, nil
}

type settleRecorder struct {
	AbstractRecorder
	toSettle []AbstractTransfer
	settled  []uint64
}

func (r *settleRecorder) TransfersToSettle(string) ([]AbstractTransfer, error) {
	return r.toSettle, nil
}

func (r *settleRecorder) SettleTransfer(t AbstractTransfer) error {
	r.settled = append(r.settled, t.Index().Uint64())
	return nil
}

func TestCheckTransfersTriesTimedOutLast(t *testing.T) {
	var stored []AbstractTransfer
	for i := uint64(1); i <= 3; i++ {
		tr := sampleTransfer()
		tr.index = i
		tr.SetID(common.BigToHash(new(big.Int).SetUint64(i)))
		stored = append(stored, tr)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	relayer := &slowCheckRelayer{slowID: stored[0].ID(), release: make(chan struct{})}
	services.RegisterRelayServiceServer(srv, relayer)
	go srv.Serve(lis)
	t.Cleanup(func() {
		close(relayer.release)
		srv.Stop()
	})
	old := relayerRPCTimeout
	relayerRPCTimeout = 100 * time.Millisecond
	t.Cleanup(func() { relayerRPCTimeout = old })

	rec := &settleRecorder{toSettle: stored}
	tc := &tokenCashierBase{
		recorder:            rec,
		relayerURL:          lis.Addr().String(),
		cashierContractAddr: util.ETHAddressToAddress(common.HexToAddress("0xc1")),
	}
	if err := tc.CheckTransfers(); err == nil {
		t.Fatal("first cycle: want the timeout on 1")
	}
	if len(rec.settled) != 0 {
		t.Fatalf("first cycle settled %v", rec.settled)
	}
	rec.settled = nil
	if err := tc.CheckTransfers(); err == nil {
		t.Fatal("second cycle: want the timeout on 1 again")
	}
	if !reflect.DeepEqual(rec.settled, []uint64{2, 3}) {
		t.Fatalf("second cycle settled %v, want 2 and 3 before the slow 1", rec.settled)
	}
}

type orderCashier struct {
	TokenCashier
	calls []string
}

func (c *orderCashier) ID() string                 { return "fake" }
func (c *orderCashier) PullTransfers(uint16) error { c.calls = append(c.calls, "pull"); return nil }
func (c *orderCashier) SubmitTransfers() error     { c.calls = append(c.calls, "submit"); return nil }
func (c *orderCashier) CheckTransfers() error {
	c.calls = append(c.calls, "check")
	return errors.New("check failed")
}
func (c *orderCashier) ProcessStales() error { c.calls = append(c.calls, "stales"); return nil }

func TestProcessRunsStalesAfterCheckFailure(t *testing.T) {
	c := &orderCashier{}
	s := &service{cashiers: []TokenCashier{c}, batchSize: 1}
	if err := s.process(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.calls, []string{"pull", "submit", "check", "stales"}) {
		t.Fatalf("calls %v, want the heartbeat even after a failed check", c.calls)
	}
}
