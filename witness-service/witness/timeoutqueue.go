package witness

import (
	"sort"

	"github.com/pkg/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// timeoutQueue orders transfers so that the ones whose last relayer call timed
// out go after all others, least recently timed out first. A cycle stops at the
// first timeout, so each timeout pushes that transfer to the very back: no
// transfer, timed out or not, can be starved by another that keeps timing out.
// It is used only from the cashier's process loop and needs no locking.
type timeoutQueue struct {
	seq uint64
	at  map[string]uint64 // transfer key -> sequence of its last timeout
}

func transferKey(t AbstractTransfer) string {
	return t.Cashier().String() + "/" + t.Token().String() + "/" + t.Index().String()
}

// order returns transfers with the timed-out ones moved behind the rest, the
// rest keeping their order, and forgets transfers that are no longer listed.
func (q *timeoutQueue) order(transfers []AbstractTransfer) []AbstractTransfer {
	listed := make(map[string]struct{}, len(transfers))
	ordered := make([]AbstractTransfer, 0, len(transfers))
	var late []AbstractTransfer
	for _, t := range transfers {
		key := transferKey(t)
		listed[key] = struct{}{}
		if _, ok := q.at[key]; ok {
			late = append(late, t)
		} else {
			ordered = append(ordered, t)
		}
	}
	for key := range q.at {
		if _, ok := listed[key]; !ok {
			delete(q.at, key)
		}
	}
	sort.SliceStable(late, func(i, j int) bool {
		return q.at[transferKey(late[i])] < q.at[transferKey(late[j])]
	})
	return append(ordered, late...)
}

// note records the outcome of the relayer call for t and reports whether it
// timed out.
func (q *timeoutQueue) note(t AbstractTransfer, err error) bool {
	key := transferKey(t)
	if err != nil && status.Code(errors.Cause(err)) == codes.DeadlineExceeded {
		if q.at == nil {
			q.at = map[string]uint64{}
		}
		q.seq++
		q.at[key] = q.seq
		return true
	}
	delete(q.at, key)
	return false
}
