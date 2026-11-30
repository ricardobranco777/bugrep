// SPDX-License-Identifier: BSD-2-Clause

// Package search runs a Query against several backends concurrently and
// merges the results into one sorted list.
package search

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/ricardobranco777/bugrep/internal/core"
)

// TrackerError records a single tracker's failure. Search returns these
// alongside any successful results, so one failing tracker doesn't hide the
// others' results.
type TrackerError struct {
	Tracker string
	Err     error
}

func (e TrackerError) Error() string {
	return fmt.Sprintf("%s: %v", e.Tracker, e.Err)
}

// Result is the outcome of a federated search: the merged, sorted issues
// plus any per-tracker errors.
type Result struct {
	Issues []core.Issue
	// Errors lists the trackers that failed and contributed no issues.
	Errors []TrackerError
	// Incomplete lists the trackers that ran out of time: their issues are
	// in Issues, but some matches are missing. Each Err is a
	// *core.IncompleteError.
	Incomplete []TrackerError
}

// Run queries every backend in backends concurrently, each bounded by
// timeout, and merges the results sorted by q.Sort. A failing backend is
// recorded in Result.Errors rather than aborting the whole search; a backend
// that ran out of time after reading some results contributes them and is
// recorded in Result.Incomplete.
func Run(ctx context.Context, backends []core.Backend, q core.Query, timeout time.Duration) Result {
	type outcome struct {
		issues     []core.Issue
		err        *TrackerError
		incomplete bool
	}

	outcomes := make([]outcome, len(backends))
	var wg sync.WaitGroup
	for i, b := range backends {
		wg.Add(1)
		go func(i int, b core.Backend) {
			defer wg.Done()
			bctx := ctx
			var cancel context.CancelFunc
			if timeout > 0 {
				bctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			issues, err := b.Search(bctx, q)
			var inc *core.IncompleteError
			switch {
			case err == nil:
				outcomes[i] = outcome{issues: issues}
			case errors.As(err, &inc):
				inc.Fetched = len(issues)
				outcomes[i] = outcome{issues: issues, err: &TrackerError{Tracker: b.Name(), Err: err}, incomplete: true}
			default:
				outcomes[i] = outcome{err: &TrackerError{Tracker: b.Name(), Err: err}}
			}
		}(i, b)
	}
	wg.Wait()

	var res Result
	for _, o := range outcomes {
		switch {
		case o.incomplete:
			res.Incomplete = append(res.Incomplete, *o.err)
		case o.err != nil:
			res.Errors = append(res.Errors, *o.err)
			continue
		}
		res.Issues = append(res.Issues, o.issues...)
	}

	sortIssues(res.Issues, q.Sort)
	return res
}

func sortIssues(issues []core.Issue, field core.SortField) {
	switch field {
	case core.SortCreated:
		sort.SliceStable(issues, func(i, j int) bool { return issues[i].Created.After(issues[j].Created) })
	case core.SortPriority:
		sort.SliceStable(issues, func(i, j int) bool { return issues[i].Priority < issues[j].Priority })
	case core.SortUpdated, "":
		sort.SliceStable(issues, func(i, j int) bool { return issues[i].Updated.After(issues[j].Updated) })
	}
}
