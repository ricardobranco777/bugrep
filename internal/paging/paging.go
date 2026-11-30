// SPDX-License-Identifier: BSD-2-Clause

// Package paging reads every page of a paginated list endpoint, fetching
// pages concurrently when the server reports the total number of matches.
//
// It works for both offset-based APIs (Bugzilla, Redmine, Jira Server) and
// page-numbered ones (Gitea/Forgejo, GitLab), and it never assumes that the
// server honored the requested page size: servers cap it silently
// (bugzilla.redhat.com always returns 20 bugs, Gitea applies
// MAX_RESPONSE_ITEMS), so the size of the first page is taken as the real
// page size.
package paging

import (
	"context"
	"sync"
)

// DefaultWorkers is the number of pages fetched at once from one tracker
// when its configuration doesn't say otherwise. It is deliberately small:
// most trackers bugrep talks to are public servers run by volunteers.
const DefaultWorkers = 4

// MaxWorkers caps the configurable concurrency.
const MaxWorkers = 16

// Request identifies the page to fetch.
type Request struct {
	// Index is the 0-based page number. Page-numbered APIs send Index+1.
	Index int
	// Offset is the number of items before this page. Offset-based APIs
	// send it as their offset/startAt parameter.
	Offset int
}

// Page is one fetched page.
type Page[T any] struct {
	Items []T
	// Total is the number of matches the server reported, or -1 when it
	// didn't report one (Bugzilla other than Red Hat's fork, GitLab above
	// 10,000 matches, Jira when it omits "total").
	Total int
}

// Fetch fetches one page. Callers always send the same requested page size;
// only the page position changes.
type Fetch[T any] func(ctx context.Context, r Request) (Page[T], error)

// All returns the items of every page, in order.
//
// It fetches the first page, and then:
//   - if the server reported a total, it computes how many pages remain from
//     the size of the first page and fetches them with up to workers
//     concurrent requests. If the total grew while that ran, the new pages
//     are read afterwards.
//   - otherwise it reads the remaining pages one after another until an
//     empty page, because a short page doesn't prove that it's the last.
//
// The first error cancels the requests still running and is returned
// without any items.
func All[T any](ctx context.Context, workers int, fetch Fetch[T]) ([]T, error) {
	first, err := fetch(ctx, Request{})
	if err != nil {
		return nil, err
	}
	size := len(first.Items)
	if size == 0 || (first.Total >= 0 && size >= first.Total) {
		return first.Items, nil
	}
	if first.Total < 0 {
		return sequential(ctx, first, fetch)
	}

	pages := (first.Total + size - 1) / size
	rest, err := fetchRange(ctx, 1, pages, size, max(workers, 1), fetch)
	if err != nil {
		return nil, err
	}

	all := first.Items
	total := first.Total
	for _, p := range rest {
		all = append(all, p.Items...)
		total = max(total, p.Total)
	}

	// Matches added while the pages were being fetched push later items
	// past the computed last page.
	for i := pages; i*size < total; i++ {
		p, err := fetch(ctx, Request{Index: i, Offset: i * size})
		if err != nil {
			return nil, err
		}
		if len(p.Items) == 0 {
			break
		}
		all = append(all, p.Items...)
		total = max(total, p.Total)
	}
	return all, nil
}

// sequential reads the pages after first one at a time, advancing the
// offset by the number of items actually received, until an empty page or a
// reported total is reached.
func sequential[T any](ctx context.Context, first Page[T], fetch Fetch[T]) ([]T, error) {
	all := first.Items
	for i := 1; ; i++ {
		p, err := fetch(ctx, Request{Index: i, Offset: len(all)})
		if err != nil {
			return nil, err
		}
		if len(p.Items) == 0 {
			return all, nil
		}
		all = append(all, p.Items...)
		if p.Total >= 0 && len(all) >= p.Total {
			return all, nil
		}
	}
}

// fetchRange fetches pages [from, to) with a pool of workers and returns
// them in page order.
func fetchRange[T any](ctx context.Context, from, to, size, workers int, fetch Fetch[T]) ([]Page[T], error) {
	if from >= to {
		return nil, nil
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	pages := make([]Page[T], to-from)
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(workers, to-from) {
		wg.Go(func() {
			for i := range next {
				p, err := fetch(ctx, Request{Index: i, Offset: i * size})
				if err != nil {
					cancel(err) // only the first cause is kept
					return
				}
				pages[i-from] = p
			}
		})
	}

feed:
	for i := from; i < to; i++ {
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()

	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return pages, nil
}
