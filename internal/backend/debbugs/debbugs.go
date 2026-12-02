// SPDX-License-Identifier: BSD-2-Clause
// SPDX-FileCopyrightText: 2026 Rafael Passos <rafael@rcpassos.me>
// SPDX-FileCopyrightText: 2026 Ricardo Branco

// Package debbugs implements the bugrep Backend for Debbugs, the Debian
// Bug Tracking System (bugs.debian.org, debbugs.gnu.org, ...), registered
// as both "debbugs" and "bts".
//
// Debbugs has no REST API; bugrep talks to its SOAP 1.1 endpoint
// (cgi-bin/soap.cgi), which is read-only and unauthenticated. Optionally,
// bugs in packages the configured user maintains or uploads are also
// discovered through the Ultimate Debian Database (udd.debian.org).
package debbugs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ricardobranco777/bugrep/internal/backend"
	"github.com/ricardobranco777/bugrep/internal/config"
	"github.com/ricardobranco777/bugrep/internal/core"
	"github.com/ricardobranco777/bugrep/internal/httpx"
)

// defaultUDDURL is the Ultimate Debian Database bugs search endpoint.
const defaultUDDURL = "https://udd.debian.org/bugs/"

func init() {
	backend.Register("debbugs", New)
	backend.Register("bts", New)
}

// Backend is the Debbugs tracker implementation. typ is "debbugs" or
// "bts", exactly as configured.
type Backend struct {
	name    string
	typ     string
	client  *client
	webURL  string // base URL for bug links, e.g. "https://bugs.debian.org"
	workers int    // concurrent get_status batches

	packages         []string
	user             string
	udd              bool
	uddIgnoreSponsor bool
	ignorePending    bool
}

// New constructs a Debbugs Backend from its configuration.
func New(_ context.Context, name string, tc config.TrackerConfig, httpOpts httpx.Options) (core.Backend, error) {
	if tc.URL == "" {
		return nil, fmt.Errorf("%s tracker %q: missing url", tc.Type, name)
	}
	if tc.UDD && tc.User == "" {
		return nil, fmt.Errorf("%s tracker %q: udd = true requires user (email) to be set", tc.Type, name)
	}

	// Accept either the tracker base URL or a direct SOAP endpoint.
	u := strings.TrimSuffix(tc.URL, "/")
	webURL, soapURL := u, u+"/cgi-bin/soap.cgi"
	if w, ok := strings.CutSuffix(u, "/cgi-bin/soap.cgi"); ok {
		webURL, soapURL = w, u
	} else if w, ok := strings.CutSuffix(u, "/soap.cgi"); ok {
		webURL, soapURL = w, u
	}

	uddURL := tc.UDDURL
	if uddURL == "" {
		uddURL = defaultUDDURL
	}
	uddIgnoreSponsor := true
	if tc.UDDIgnoreSponsor != nil {
		uddIgnoreSponsor = *tc.UDDIgnoreSponsor
	}

	return &Backend{
		name: name,
		typ:  tc.Type,
		client: &client{
			http:    httpx.NewClient(httpOpts),
			soapURL: soapURL,
			uddURL:  uddURL,
		},
		webURL:           webURL,
		workers:          tc.Workers(),
		packages:         tc.Packages,
		user:             tc.User,
		udd:              tc.UDD,
		uddIgnoreSponsor: uddIgnoreSponsor,
		ignorePending:    tc.IgnorePending,
	}, nil
}

func (b *Backend) Name() string { return b.name }
func (b *Backend) Type() string { return b.typ }

func (b *Backend) Capabilities() core.Caps {
	return core.Caps{Labels: true, Component: false, Reporter: true}
}

// Check verifies connectivity to the SOAP endpoint, and to the UDD
// endpoint when udd is enabled.
func (b *Backend) Check(ctx context.Context) error {
	if _, err := b.client.newestBugs(ctx, 1); err != nil {
		return err
	}
	if b.udd {
		if _, err := b.client.uddBugs(ctx, b.user, b.uddIgnoreSponsor); err != nil {
			return fmt.Errorf("UDD check: %w", err)
		}
	}
	return nil
}

// Search discovers matching bug IDs with get_bugs (or newest_bugs when the
// query has no selective key) plus optional UDD results, then hydrates
// them with concurrent batched get_status calls and applies the filters
// Debbugs can't express natively.
func (b *Backend) Search(ctx context.Context, q core.Query) ([]core.Issue, error) {
	if q.Assignee == "me" || q.Reporter == "me" {
		if b.user == "" {
			return nil, fmt.Errorf(`%s tracker %q: debbugs has no anonymous "me": set "user" (your email) in this tracker's config`, b.typ, b.name)
		}
		if q.Assignee == "me" {
			q.Assignee = b.user
		}
		if q.Reporter == "me" {
			q.Reporter = b.user
		}
	}

	plan, err := b.buildPlan(q)
	if err != nil {
		return nil, err
	}

	if plan.newest && q.UpdatedSince.IsZero() && q.CreatedSince.IsZero() {
		q.UpdatedSince = time.Now().AddDate(0, 0, -30)
		fmt.Fprintf(os.Stderr, "bugrep: warning: %s: unfiltered debbugs search limited to newest %d bugs updated in the last 30d; pass -p, -a, -r, -l, or --since to narrow or adjust\n", b.name, unfilteredNewestCap)
	}

	ids, partialDiscovery, err := b.collectIDs(ctx, plan)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		if partialDiscovery && core.TimedOut(ctx) {
			return nil, &core.IncompleteError{Fetched: 0, Total: -1, Err: ctx.Err()}
		}
		return nil, nil
	}
	// Higher IDs are newer, so a timeout keeps the newest bugs.
	sort.Sort(sort.Reverse(sort.IntSlice(ids)))

	reports, err := b.hydrate(ctx, ids)
	if err != nil && (!core.TimedOut(ctx) || (len(reports) == 0 && !partialDiscovery)) {
		return nil, err
	}

	var issues []core.Issue
	for _, r := range reports {
		if b.keep(r, q) {
			issues = append(issues, b.toIssue(r))
		}
	}
	if err != nil || (partialDiscovery && core.TimedOut(ctx)) {
		cause := err
		if cause == nil {
			cause = ctx.Err()
		}
		total := len(ids)
		if partialDiscovery || b.hasPostFilters(q, plan) {
			total = -1 // post-filtering or incomplete discovery makes it unknown
		}
		return issues, &core.IncompleteError{Fetched: len(issues), Total: total, Err: cause}
	}
	return issues, nil
}

// collectIDs runs every discovery query of the plan concurrently and
// returns the unioned, deduplicated bug IDs, plus whether any discovery
// query failed. A query that fails doesn't abort the others; Search only
// fails when every query failed.
func (b *Backend) collectIDs(ctx context.Context, plan searchPlan) ([]int, bool, error) {
	type result struct {
		ids []int
		err error
	}
	n := len(plan.queries)
	if plan.newest {
		n++
	}
	if plan.udd {
		n++
	}
	results := make(chan result, n)
	var wg sync.WaitGroup
	run := func(fn func(context.Context) ([]int, error)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids, err := fn(ctx)
			results <- result{ids, err}
		}()
	}
	for _, pairs := range plan.queries {
		run(func(ctx context.Context) ([]int, error) { return b.client.getBugs(ctx, pairs) })
	}
	if plan.newest {
		run(func(ctx context.Context) ([]int, error) { return b.client.newestBugs(ctx, unfilteredNewestCap) })
	}
	if plan.udd {
		run(func(ctx context.Context) ([]int, error) { return b.client.uddBugs(ctx, b.user, b.uddIgnoreSponsor) })
	}
	wg.Wait()
	close(results)

	seen := make(map[int]bool)
	var ids []int
	var errs []error
	for res := range results {
		if res.err != nil {
			errs = append(errs, res.err)
			continue
		}
		for _, id := range res.ids {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	if len(errs) == n {
		return nil, false, errors.Join(errs...)
	}
	for _, err := range errs {
		fmt.Fprintf(os.Stderr, "bugrep: warning: %s: %v\n", b.name, err)
	}
	return ids, len(errs) > 0, nil
}

// hydrate fetches the status records of ids in concurrent batches of
// statusBatchSize, bounded by b.workers. When the context deadline expires
// after a contiguous prefix of newest-first batches completed, it returns
// those records together with the context error; Search turns that into an
// *core.IncompleteError. Any non-timeout error cancels remaining batches
// immediately.
func (b *Backend) hydrate(ctx context.Context, ids []int) ([]bugReport, error) {
	var batches [][]int
	for start := 0; start < len(ids); start += statusBatchSize {
		batches = append(batches, ids[start:min(start+statusBatchSize, len(ids))])
	}

	type outcome struct {
		reports []bugReport
		err     error
		done    bool
	}
	outcomes := make([]outcome, len(batches))
	hctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Workers pull the lowest unstarted batch index, so batches are
	// processed newest-first (ids are sorted descending) and a timeout
	// keeps the newest bugs without gaps.
	var mu sync.Mutex
	next := 0
	var wg sync.WaitGroup
	for range max(b.workers, 1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				if next >= len(batches) {
					mu.Unlock()
					return
				}
				i := next
				next++
				mu.Unlock()

				if hctx.Err() != nil {
					if ctx.Err() != nil {
						outcomes[i].err = ctx.Err()
					} else {
						outcomes[i].err = hctx.Err()
					}
					continue
				}
				m, err := b.client.getStatus(hctx, batches[i])
				if err != nil {
					if ctx.Err() != nil {
						outcomes[i].err = ctx.Err()
					} else {
						outcomes[i].err = err
						cancel() // abort sibling batches on hard failure
					}
					continue
				}
				for _, id := range batches[i] {
					if r, ok := m[id]; ok {
						outcomes[i].reports = append(outcomes[i].reports, r)
					}
				}
				outcomes[i].done = true
			}
		}()
	}
	wg.Wait()

	var reports []bugReport
	var firstErr error
	gap := false
	for _, o := range outcomes {
		if o.err != nil && firstErr == nil {
			firstErr = o.err
		}
		if !o.done {
			gap = true
		}
		if !gap {
			reports = append(reports, o.reports...)
		}
	}
	if firstErr == nil {
		return reports, nil
	}
	if core.TimedOut(ctx) && len(reports) > 0 {
		return reports, ctx.Err()
	}
	return nil, firstErr
}

// toIssue converts a Debbugs status record into a core.Issue.
func (b *Backend) toIssue(r bugReport) core.Issue {
	key := strconv.Itoa(r.BugNum)
	issue := core.Issue{
		Tracker:  b.name,
		Type:     b.typ,
		Key:      key,
		Title:    r.Subject,
		State:    issueState(r),
		Status:   r.Pending,
		Severity: r.Severity, // Debbugs has severity but no separate priority
		Assignee: r.Owner,
		Reporter: r.Originator,
		Labels:   splitTags(r.Tags),
		Project:  r.Package,
		Created:  time.Unix(r.Date, 0).UTC(),
		Updated:  updatedAt(r),
		URL:      b.webURL + "/cgi-bin/bugreport.cgi?bug=" + key,
	}
	if issue.Project == "" {
		issue.Project = r.Source
	}
	extra := make(map[string]any)
	if r.Source != "" {
		extra["source"] = r.Source
	}
	if r.Forwarded != "" {
		extra["forwarded"] = r.Forwarded
	}
	if r.Done != "" {
		extra["done"] = r.Done
	}
	if r.Affects != "" {
		extra["affects"] = r.Affects
	}
	if r.Blocks != "" {
		extra["blocks"] = r.Blocks
	}
	if r.BlockedBy != "" {
		extra["blockedby"] = r.BlockedBy
	}
	if r.MergedWith != "" {
		extra["mergedwith"] = r.MergedWith
	}
	if len(r.FoundVersions) > 0 {
		extra["found_versions"] = r.FoundVersions
	}
	if len(r.FixedVersions) > 0 {
		extra["fixed_versions"] = r.FixedVersions
	}
	if r.Archived != "" {
		extra["archived"] = r.Archived == "1"
	}
	if len(extra) > 0 {
		issue.Extra = extra
	}
	return issue
}

// Get fetches one bug by its numeric ID, always populating Body from the
// first log message and, when withComments is set, Comments from the rest.
func (b *Backend) Get(ctx context.Context, key string, withComments bool) (*core.Issue, error) {
	id, err := strconv.Atoi(strings.TrimSpace(key))
	if err != nil || id <= 0 {
		return nil, fmt.Errorf("invalid debbugs bug number %q", key)
	}
	m, err := b.client.getStatus(ctx, []int{id})
	if err != nil {
		return nil, err
	}
	r, ok := m[id]
	if !ok {
		return nil, fmt.Errorf("bug %s not found", key)
	}
	issue := b.toIssue(r)

	msgs, err := b.client.getBugLog(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(msgs) > 0 {
		issue.Body = msgs[0].Body
		if withComments {
			for _, msg := range msgs[1:] {
				from, date := parseMessageMeta(msg.Header)
				issue.Comments = append(issue.Comments, core.Comment{
					Author:  from,
					Created: date,
					Body:    msg.Body,
				})
			}
		}
	}
	return &issue, nil
}
