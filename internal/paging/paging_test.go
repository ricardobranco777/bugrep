// SPDX-License-Identifier: BSD-2-Clause

package paging

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeServer serves the integers 1..total like an offset-based API that
// caps every page at pageSize items.
type fakeServer struct {
	total     int
	pageSize  int
	sendTotal bool
	jitter    bool // random delay per request, to shuffle completion order

	mu        sync.Mutex
	requests  []Request
	inFlight  atomic.Int32
	maxFlight atomic.Int32
}

func (s *fakeServer) fetch(ctx context.Context, r Request) (Page[int], error) {
	s.mu.Lock()
	s.requests = append(s.requests, r)
	s.mu.Unlock()

	n := s.inFlight.Add(1)
	defer s.inFlight.Add(-1)
	for {
		m := s.maxFlight.Load()
		if n <= m || s.maxFlight.CompareAndSwap(m, n) {
			break
		}
	}
	if s.jitter {
		time.Sleep(time.Duration(rand.IntN(3)) * time.Millisecond)
	} else {
		time.Sleep(time.Millisecond) // let concurrent requests overlap
	}
	if err := ctx.Err(); err != nil {
		return Page[int]{}, err
	}

	var items []int
	for v := r.Offset + 1; v <= min(r.Offset+s.pageSize, s.total); v++ {
		items = append(items, v)
	}
	total := -1
	if s.sendTotal {
		total = s.total
	}
	return Page[int]{Items: items, Total: total}, nil
}

func (s *fakeServer) offsets() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []int
	for _, r := range s.requests {
		out = append(out, r.Offset)
	}
	slices.Sort(out)
	return out
}

func seq(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i + 1
	}
	return out
}

func TestAllConcurrentWithTotal(t *testing.T) {
	s := &fakeServer{total: 205, pageSize: 20, sendTotal: true, jitter: true}
	got, err := All(t.Context(), 4, s.fetch)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, seq(205)) {
		t.Fatalf("items out of order or incomplete: got %d items", len(got))
	}
	if want := []int{0, 20, 40, 60, 80, 100, 120, 140, 160, 180, 200}; !slices.Equal(s.offsets(), want) {
		t.Errorf("offsets = %v, want %v", s.offsets(), want)
	}
	if m := s.maxFlight.Load(); m < 2 || m > 4 {
		t.Errorf("max concurrent requests = %d, want between 2 and 4", m)
	}
}

func TestAllIndexMatchesOffset(t *testing.T) {
	var mu sync.Mutex
	var bad []Request
	s := &fakeServer{total: 95, pageSize: 30, sendTotal: true}
	_, err := All(t.Context(), 3, func(ctx context.Context, r Request) (Page[int], error) {
		if r.Offset != r.Index*30 {
			mu.Lock()
			bad = append(bad, r)
			mu.Unlock()
		}
		return s.fetch(ctx, r)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) > 0 {
		t.Errorf("Index and Offset disagree for page-numbered callers: %+v", bad)
	}
}

func TestAllSequentialWithoutTotal(t *testing.T) {
	s := &fakeServer{total: 45, pageSize: 20}
	got, err := All(t.Context(), 4, s.fetch)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, seq(45)) {
		t.Fatalf("got %v", got)
	}
	// 0, 20, 40, then 45 returns the empty page that ends the search.
	if want := []int{0, 20, 40, 45}; !slices.Equal(s.offsets(), want) {
		t.Errorf("offsets = %v, want %v", s.offsets(), want)
	}
	if m := s.maxFlight.Load(); m != 1 {
		t.Errorf("without a total the pages must be read one at a time, saw %d at once", m)
	}
}

func TestAllSinglePage(t *testing.T) {
	for _, sendTotal := range []bool{true, false} {
		s := &fakeServer{total: 7, pageSize: 20, sendTotal: sendTotal}
		got, err := All(t.Context(), 4, s.fetch)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, seq(7)) {
			t.Fatalf("sendTotal=%v: got %v", sendTotal, got)
		}
		want := 1
		if !sendTotal {
			want = 2 // the empty second page proves the end
		}
		if len(s.requests) != want {
			t.Errorf("sendTotal=%v: %d requests, want %d", sendTotal, len(s.requests), want)
		}
	}
}

func TestAllEmpty(t *testing.T) {
	s := &fakeServer{total: 0, pageSize: 20, sendTotal: true}
	got, err := All(t.Context(), 4, s.fetch)
	if err != nil || len(got) != 0 || len(s.requests) != 1 {
		t.Fatalf("got %v, err %v, %d requests", got, err, len(s.requests))
	}
}

func TestAllZeroWorkersStillWorks(t *testing.T) {
	s := &fakeServer{total: 50, pageSize: 10, sendTotal: true}
	got, err := All(t.Context(), 0, s.fetch)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, seq(50)) {
		t.Fatalf("got %d items", len(got))
	}
	if m := s.maxFlight.Load(); m != 1 {
		t.Errorf("workers <= 1 must fetch one page at a time, saw %d", m)
	}
}

// Matches added during the concurrent phase must still be read.
func TestAllTotalGrowsDuringFetch(t *testing.T) {
	var calls atomic.Int32
	fetch := func(ctx context.Context, r Request) (Page[int], error) {
		total := 50
		if calls.Add(1) > 1 {
			total = 75 // grew after the first page was read
		}
		var items []int
		for v := r.Offset + 1; v <= min(r.Offset+20, total); v++ {
			items = append(items, v)
		}
		return Page[int]{Items: items, Total: total}, nil
	}
	got, err := All(t.Context(), 4, fetch)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, seq(75)) {
		t.Fatalf("got %d items, want 75", len(got))
	}
}

func TestAllTotalShrinksDuringFetch(t *testing.T) {
	var calls atomic.Int32
	fetch := func(ctx context.Context, r Request) (Page[int], error) {
		total := 100
		if calls.Add(1) > 1 {
			total = 30
		}
		var items []int
		for v := r.Offset + 1; v <= min(r.Offset+20, total); v++ {
			items = append(items, v)
		}
		return Page[int]{Items: items, Total: total}, nil
	}
	got, err := All(t.Context(), 4, fetch)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, seq(30)) {
		t.Fatalf("got %v", got)
	}
}

func TestAllErrorCancelsRemainingRequests(t *testing.T) {
	boom := errors.New("boom")
	var started, cancelled atomic.Int32
	fetch := func(ctx context.Context, r Request) (Page[int], error) {
		if r.Index == 0 {
			return Page[int]{Items: seq(10), Total: 1000}, nil
		}
		started.Add(1)
		if r.Index == 3 {
			return Page[int]{}, boom
		}
		select {
		case <-ctx.Done():
			cancelled.Add(1)
			return Page[int]{}, ctx.Err()
		case <-time.After(5 * time.Second):
			return Page[int]{Items: seq(10), Total: 1000}, nil
		}
	}

	done := make(chan struct{})
	var got []int
	var err error
	go func() {
		got, err = All(t.Context(), 4, fetch)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("All did not return promptly after an error")
	}
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the first error", err)
	}
	if got != nil {
		t.Errorf("no items should be returned on error, got %d", len(got))
	}
	if n := started.Load(); n > 8 {
		t.Errorf("%d pages were started after the error; the rest of the 99 should be skipped", n)
	}
	if cancelled.Load() == 0 {
		t.Error("in-flight requests should see their context cancelled")
	}
}

func TestAllFirstPageError(t *testing.T) {
	boom := errors.New("boom")
	_, err := All(t.Context(), 4, func(context.Context, Request) (Page[int], error) {
		return Page[int]{}, boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestAllSequentialError(t *testing.T) {
	boom := errors.New("boom")
	_, err := All(t.Context(), 4, func(_ context.Context, r Request) (Page[int], error) {
		if r.Index == 2 {
			return Page[int]{}, boom
		}
		return Page[int]{Items: seq(5), Total: -1}, nil
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestAllParentContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	fetch := func(ctx context.Context, r Request) (Page[int], error) {
		if r.Index == 0 {
			return Page[int]{Items: seq(10), Total: 1000}, nil
		}
		if r.Index == 2 {
			cancel()
		}
		<-ctx.Done()
		return Page[int]{}, ctx.Err()
	}
	_, err := All(ctx, 4, fetch)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
