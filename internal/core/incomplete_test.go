// SPDX-License-Identifier: BSD-2-Clause

package core

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func timedOutContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Nanosecond)
	t.Cleanup(cancel)
	<-ctx.Done()
	return ctx
}

func TestIncompleteErrorMessage(t *testing.T) {
	wrapped := fmt.Errorf("Get %q: %w", "https://example.org/rest/bug?offset=40", context.DeadlineExceeded)
	cases := []struct {
		err  *IncompleteError
		want string
	}{
		{&IncompleteError{Fetched: 40, Total: 858, Err: wrapped}, "incomplete: timed out after 40 of 858 results"},
		{&IncompleteError{Fetched: 40, Total: -1, Err: wrapped}, "incomplete: timed out after 40 results, with more left"},
		{&IncompleteError{Fetched: 5, Total: 9, Err: errors.New("unexpected status 503")}, "incomplete: unexpected status 503 after 5 of 9 results"},
	}
	for _, c := range cases {
		if got := c.err.Error(); got != c.want {
			t.Errorf("Error() = %q, want %q", got, c.want)
		}
	}
	if !errors.Is(cases[0].err, context.DeadlineExceeded) {
		t.Error("IncompleteError should unwrap to its cause")
	}
}

func TestPartial(t *testing.T) {
	boom := errors.New("boom")
	issues := []Issue{{Key: "1"}, {Key: "2"}}

	got, err := Partial(timedOutContext(t), issues, 10, boom)
	var inc *IncompleteError
	if !errors.As(err, &inc) || len(got) != 2 || inc.Fetched != 2 || inc.Total != 10 {
		t.Fatalf("timed out with issues: got %d issues, err %v", len(got), err)
	}

	if got, err := Partial(timedOutContext(t), nil, 10, boom); got != nil || !errors.Is(err, boom) || IsIncomplete(err) {
		t.Fatalf("timed out with nothing read: got %v, err %v, want a plain error", got, err)
	}
	if got, err := Partial(t.Context(), issues, 10, boom); got != nil || IsIncomplete(err) {
		t.Fatalf("not timed out: got %v, err %v, want a plain error", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := Partial(ctx, issues, 10, boom); got != nil || IsIncomplete(err) {
		t.Fatalf("cancelled: got %v, err %v, want a plain error", got, err)
	}
}

func TestTally(t *testing.T) {
	var none Tally
	none.Complete(5)
	none.Failed(t.Context(), errors.New("404")) // not a timeout: just a failed target
	if err := none.Err(); err != nil {
		t.Fatalf("no target timed out, got %v", err)
	}

	var known Tally
	known.Complete(5)
	known.Partial(&IncompleteError{Fetched: 3, Total: 20, Err: context.DeadlineExceeded})
	var inc *IncompleteError
	if err := known.Err(); !errors.As(err, &inc) || inc.Total != 25 {
		t.Fatalf("want total 5+20 = 25, got %v", err)
	}

	var unknown Tally
	unknown.Complete(5)
	unknown.Partial(&IncompleteError{Fetched: 3, Total: 20, Err: context.DeadlineExceeded})
	unknown.Failed(timedOutContext(t), context.DeadlineExceeded) // a target that read nothing in time
	if err := unknown.Err(); !errors.As(err, &inc) || inc.Total != -1 {
		t.Fatalf("a target lost to the timeout makes the total unknown, got %v", err)
	}
}
