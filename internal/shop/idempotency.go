package shop

import (
	"container/list"
	"context"
	"net/http"
	"sync"
)

const (
	idempotencyHeader  = "Idempotency-Key"
	maxIdempotencyKeys = 10000
)

type chargeOutcome struct {
	status    int
	paymentID string
	amount    float64
	currency  string
	refundID  string
}

type idemEntry struct {
	key  string
	elem *list.Element
	done chan struct{}
	out  *chargeOutcome
}

type idempotencyStore struct {
	mu      sync.Mutex
	max     int
	entries map[string]*idemEntry
	order   *list.List
}

func newIdempotencyStore(maxKeys int) *idempotencyStore {
	return &idempotencyStore{
		max:     max(maxKeys, 1),
		entries: make(map[string]*idemEntry),
		order:   list.New(),
	}
}

func (s *idempotencyStore) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

func (s *idempotencyStore) begin(key string) (*idemEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[key]; ok {
		return e, false
	}
	e := &idemEntry{key: key, done: make(chan struct{})}
	e.elem = s.order.PushBack(e)
	s.entries[key] = e
	for len(s.entries) > s.max {
		oldest := s.order.Front()
		s.drop(oldest.Value.(*idemEntry))
	}
	return e, true
}

func (s *idempotencyStore) drop(e *idemEntry) {
	if e.elem != nil {
		s.order.Remove(e.elem)
		e.elem = nil
	}
	if s.entries[e.key] == e {
		delete(s.entries, e.key)
	}
}

func (s *idempotencyStore) finish(e *idemEntry, out *chargeOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.out = out
	if out == nil {
		s.drop(e)
	}
	close(e.done)
}

func awaitDone(ctx context.Context, e *idemEntry) error {
	select {
	case <-e.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *idempotencyStore) wait(ctx context.Context, e *idemEntry) (*chargeOutcome, error) {
	if err := awaitDone(ctx, e); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.out == nil {
		return nil, nil
	}
	out := *e.out
	return &out, nil
}

func (s *idempotencyStore) refund(ctx context.Context, key string, newID func() string) (out chargeOutcome, fresh bool, err error) {
	s.mu.Lock()
	e, ok := s.entries[key]
	s.mu.Unlock()
	if !ok {
		return chargeOutcome{}, false, nil
	}
	if err := awaitDone(ctx, e); err != nil {
		return chargeOutcome{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.out == nil || e.out.status != http.StatusOK {
		return chargeOutcome{}, false, nil
	}
	if e.out.refundID == "" {
		e.out.refundID = newID()
		fresh = true
	}
	return *e.out, fresh, nil
}
