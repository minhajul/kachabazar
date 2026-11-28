package shop

import (
	"container/list"
	"context"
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

func (s *idempotencyStore) wait(ctx context.Context, e *idemEntry) (*chargeOutcome, error) {
	select {
	case <-e.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.out == nil {
		return nil, nil
	}
	out := *e.out
	return &out, nil
}
