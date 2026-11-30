// SPDX-License-Identifier: BSD-2-Clause

package core

import (
	"context"
	"errors"
	"fmt"
)

// IncompleteError is returned by Backend.Search, together with the issues it
// did read, when the search ran out of time before reading every page.
type IncompleteError struct {
	// Fetched is the number of issues returned with the error. The search
	// engine sets it from the returned slice.
	Fetched int
	// Total is the number of matches the tracker reported, or -1 if unknown.
	Total int
	// Err is the error that stopped the search.
	Err error
}

func (e *IncompleteError) Error() string {
	reason := "timed out"
	if e.Err != nil && !errors.Is(e.Err, context.DeadlineExceeded) {
		reason = e.Err.Error()
	}
	if e.Total >= 0 {
		return fmt.Sprintf("incomplete: %s after %d of %d results", reason, e.Fetched, e.Total)
	}
	return fmt.Sprintf("incomplete: %s after %d results, with more left", reason, e.Fetched)
}

func (e *IncompleteError) Unwrap() error { return e.Err }

// TimedOut reports whether ctx was stopped by its deadline, which is how the
// per-tracker timeout reaches a backend.
func TimedOut(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.DeadlineExceeded)
}

// Partial returns issues with an *IncompleteError when ctx timed out after at
// least one issue was read, and nil with err otherwise. total is the number
// of matches the tracker reported, or -1. It suits search loops that stop on
// their first error.
func Partial(ctx context.Context, issues []Issue, total int, err error) ([]Issue, error) {
	if len(issues) > 0 && TimedOut(ctx) {
		return issues, &IncompleteError{Fetched: len(issues), Total: total, Err: err}
	}
	return nil, err
}

// Tally combines the outcomes of a search that fans out over several targets
// (orgs, repos, groups, projects, Launchpad targets) into one IncompleteError
// when some target ran out of time.
type Tally struct {
	total      int
	unknown    bool
	incomplete bool
	err        error
}

// Complete records a target that returned all n of its matches.
func (t *Tally) Complete(n int) { t.total += n }

// Partial records a target that returned only part of its matches.
func (t *Tally) Partial(e *IncompleteError) {
	t.incomplete = true
	if t.err == nil {
		t.err = e.Err
	}
	if e.Total < 0 {
		t.unknown = true
	} else {
		t.total += e.Total
	}
}

// Failed records a target that returned nothing. It only matters when the
// failure was the timeout: the target's matches are then missing from the
// result, so it is incomplete with an unknown total.
func (t *Tally) Failed(ctx context.Context, err error) {
	if TimedOut(ctx) {
		t.incomplete = true
		t.unknown = true
		if t.err == nil {
			t.err = err
		}
	}
}

// Err returns an *IncompleteError if any target was incomplete, else nil.
func (t *Tally) Err() error {
	if !t.incomplete {
		return nil
	}
	total := t.total
	if t.unknown {
		total = -1
	}
	return &IncompleteError{Total: total, Err: t.err}
}

// IsIncomplete reports whether err is (or wraps) an *IncompleteError.
func IsIncomplete(err error) bool {
	var e *IncompleteError
	return errors.As(err, &e)
}
