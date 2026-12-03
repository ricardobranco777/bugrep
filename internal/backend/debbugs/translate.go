// SPDX-License-Identifier: BSD-2-Clause
// SPDX-FileCopyrightText: 2026 Rafael Passos <rafael@rcpassos.me>
// SPDX-FileCopyrightText: 2026 Ricardo Branco

package debbugs

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ricardobranco777/bugrep/internal/core"
)

const (
	// statusBatchSize caps how many bug IDs one get_status call hydrates.
	statusBatchSize = 200
	// unfilteredNewestCap is how many bugs newest_bugs is asked for when a
	// search has no selective get_bugs key (get_bugs dies without one, and
	// scanning the whole ~1M-bug flatfile is not an option).
	unfilteredNewestCap = 500
)

// searchPlan is the translation of a core.Query into Debbugs requests: a
// set of get_bugs pair-lists whose results are unioned, plus optional UDD
// and newest-bugs sources.
type searchPlan struct {
	queries [][]soapKV
	udd     bool
	newest  bool
}

// statePairs maps the normalized state onto get_bugs' archive parameter.
// Closed bugs move from index.db to index.archive 28 days after being
// closed, so closed/all searches must scan both archives.
//
// Deliberately omits get_bugs' "status" key: Debbugs::Bugs::get_bugs_by_idx
// and get_bugs_by_db do not accept "status", so passing it forces Debbugs
// off the fast MLDBM/DB indices onto a full linear scan of index.db /
// index.archive (causing 504 gateway timeouts on large packages). State is
// instead enforced on the hydrated status records in keep().
func statePairs(state core.State) []soapKV {
	switch state {
	case core.StateClosed, core.StateAll:
		return []soapKV{{Key: "archive", Value: "both"}}
	default: // open (and "")
		return []soapKV{{Key: "archive", Value: "0"}}
	}
}

// packageSelectors expands a package list into the get_bugs alternatives
// that, unioned, cover both binary and source packages (matching
// pkgreport.cgi): a bare name matches as package, as source, and via
// affects (both binary and "src:"-prefixed); a "src:"-prefixed name matches
// as source and via affects only. Each returned entry is one alternative
// query fragment.
func packageSelectors(pkgs []string) [][]soapKV {
	var bare, srcs, affects []string
	for _, p := range pkgs {
		if s, ok := strings.CutPrefix(p, "src:"); ok {
			srcs = append(srcs, s)
			affects = append(affects, p)
		} else {
			bare = append(bare, p)
			affects = append(affects, p, "src:"+p)
		}
	}
	var sels [][]soapKV
	if len(bare) > 0 {
		sels = append(sels, []soapKV{{Key: "package", Values: bare}})
	}
	if all := append(slices.Clone(bare), srcs...); len(all) > 0 {
		sels = append(sels, []soapKV{{Key: "src", Values: all}})
	}
	if len(affects) > 0 {
		sels = append(sels, []soapKV{{Key: "affects", Values: affects}})
	}
	return sels
}

// cartesian combines the base pairs with every alternative of every
// dimension (OR within a dimension, AND across dimensions).
func cartesian(base []soapKV, dims [][][]soapKV) [][]soapKV {
	queries := [][]soapKV{slices.Clone(base)}
	for _, dim := range dims {
		var next [][]soapKV
		for _, prefix := range queries {
			for _, alt := range dim {
				next = append(next, append(slices.Clone(prefix), alt...))
			}
		}
		queries = next
	}
	return queries
}

// rawPairs parses a --raw query ("package=apt&severity=serious") into
// get_bugs pairs, normalizing keys to lowercase. Repeated values for a key
// become a SOAP string array, which get_bugs ORs within the key; the
// "bugs" key takes integers.
func rawPairs(raw string) ([]soapKV, error) {
	vals, err := url.ParseQuery(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid --raw query: %w", err)
	}
	if len(vals) == 0 {
		return nil, errors.New("empty --raw query")
	}
	norm := make(map[string][]string, len(vals))
	for k, vs := range vals {
		lk := strings.ToLower(k)
		norm[lk] = append(norm[lk], vs...)
	}
	keys := make([]string, 0, len(norm))
	for k := range norm {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]soapKV, 0, len(keys))
	for _, k := range keys {
		vs := norm[k]
		if k == "bugs" {
			ints := make([]int, 0, len(vs))
			for _, v := range vs {
				n, err := strconv.Atoi(v)
				if err != nil {
					return nil, fmt.Errorf("invalid bugs value %q: %w", v, err)
				}
				ints = append(ints, n)
			}
			pairs = append(pairs, soapKV{Key: k, Ints: ints})
			continue
		}
		if len(vs) == 1 {
			pairs = append(pairs, soapKV{Key: k, Value: vs[0]})
		} else {
			pairs = append(pairs, soapKV{Key: k, Values: vs})
		}
	}
	return pairs, nil
}

// buildPlan translates q into a searchPlan. "me" must already have been
// resolved against the configured user.
func (b *Backend) buildPlan(q core.Query) (searchPlan, error) {
	if q.Raw != "" {
		pairs, err := rawPairs(q.Raw)
		if err != nil {
			return searchPlan{}, err
		}
		queries, err := b.enforceRawScope(pairs, q.Project)
		if err != nil {
			return searchPlan{}, err
		}
		return searchPlan{queries: queries}, nil
	}

	base := statePairs(q.State)
	if q.Reporter != "" {
		base = append(base, soapKV{Key: "submitter", Value: q.Reporter})
	}
	if len(q.Labels) > 0 {
		// get_bugs ORs array values within tag, but bugrep's repeatable
		// --label means AND; the exact match is enforced post-status.
		base = append(base, soapKV{Key: "tag", Values: slices.Clone(q.Labels)})
	}

	var dims [][][]soapKV
	pkgs, err := b.resolveProject(q.Project)
	if err != nil {
		return searchPlan{}, err
	}
	if len(pkgs) > 0 {
		dims = append(dims, packageSelectors(pkgs))
	}
	if q.Assignee != "" {
		// Debbugs has both a bug owner and a package maintainer; match
		// either.
		dims = append(dims, [][]soapKV{
			{{Key: "owner", Value: q.Assignee}},
			{{Key: "maint", Value: q.Assignee}},
		})
	}

	var plan searchPlan
	// UDD discovers all open bugs in packages maintained/uploaded by b.user,
	// so it only runs when no package scope (configured packages or -p) or
	// reporter filter restricts the search.
	if b.udd && b.user != "" && len(pkgs) == 0 && q.Reporter == "" &&
		q.State != core.StateClosed && (q.Assignee == "" || q.Assignee == b.user) {
		plan.udd = true
	}

	userQueries := func() [][]soapKV {
		return [][]soapKV{
			append(slices.Clone(base), soapKV{Key: "owner", Value: b.user}),
			append(slices.Clone(base), soapKV{Key: "maint", Value: b.user}),
		}
	}

	switch {
	case len(dims) > 0:
		plan.queries = cartesian(base, dims)
	case q.Reporter != "" || len(q.Labels) > 0:
		// submitter/tag are selective get_bugs keys on their own; when a
		// user is configured, still scope to their owned or maintained
		// bugs (alongside UDD when enabled) unless -r explicitly asks for
		// someone's reports.
		if q.Reporter == "" && b.user != "" {
			plan.queries = userQueries()
		} else {
			plan.queries = [][]soapKV{base}
		}
	case b.user != "":
		// A configured user with no explicit scope defaults to their own
		// owner/maint bugs (unioned with UDD when plan.udd is true, like
		// bugwarrior, so owned bugs outside maintained packages remain
		// visible).
		plan.queries = userQueries()
	default:
		// No selective key at all: get_bugs would die ("Need at least 1
		// key to search by"), so fall back to the newest bugs.
		plan.newest = true
	}
	return plan, nil
}

// resolveProject narrows the search to q.Project, or to the configured
// packages when no project is given. A project outside the configured
// scope is an error; a bare project matching a configured "src:X" scope is
// mapped to "src:X" so it does not widen to binary package X.
func (b *Backend) resolveProject(project string) ([]string, error) {
	if project == "" {
		return b.packages, nil
	}
	if len(b.packages) > 0 {
		if !b.inScope(project) {
			return nil, fmt.Errorf("project %q is outside this tracker's configured packages (%s)", project, strings.Join(b.packages, ", "))
		}
		if !slices.Contains(b.packages, project) && slices.Contains(b.packages, "src:"+project) {
			project = "src:" + project
		}
	}
	return []string{project}, nil
}

// inScope reports whether a package selector (binary or "src:"-prefixed) is
// covered by the configured packages: a bare name in b.packages covers both
// binary and source (consistent with packageSelectors and -p), whereas a
// configured "src:X" covers "src:X" and bare "X".
func (b *Backend) inScope(pkg string) bool {
	if pkg == "" || pkg == "src:" {
		return false
	}
	name := strings.TrimPrefix(pkg, "src:")
	for _, p := range b.packages {
		if p == pkg || strings.TrimPrefix(p, "src:") == name {
			return true
		}
	}
	return false
}

// rawScopeAlts builds the get_bugs scope alternatives for pkgs: binary
// names use "package" and "src:"-prefixed names use "src", preserving exact
// binary vs. source scope semantics.
func rawScopeAlts(pkgs []string) [][]soapKV {
	var bins, srcs []string
	for _, p := range pkgs {
		if s, ok := strings.CutPrefix(p, "src:"); ok {
			srcs = append(srcs, s)
		} else {
			bins = append(bins, p)
		}
	}
	var alts [][]soapKV
	if len(bins) == 1 {
		alts = append(alts, []soapKV{{Key: "package", Value: bins[0]}})
	} else if len(bins) > 1 {
		alts = append(alts, []soapKV{{Key: "package", Values: bins}})
	}
	if len(srcs) == 1 {
		alts = append(alts, []soapKV{{Key: "src", Value: srcs[0]}})
	} else if len(srcs) > 1 {
		alts = append(alts, []soapKV{{Key: "src", Values: srcs}})
	}
	return alts
}

// enforceRawScope applies the configured package scope (and any -p project)
// to a --raw query: explicit package/src/affects values must be non-empty
// and inside scope, combining -p with a raw package/src/affects key is
// rejected rather than ignored or OR-widened via duplicate keys, and when
// the raw query has no scope key the effective scope is added.
func (b *Backend) enforceRawScope(pairs []soapKV, project string) ([][]soapKV, error) {
	var scopePkgs []string
	if project != "" {
		resolved, err := b.resolveProject(project)
		if err != nil {
			return nil, err
		}
		scopePkgs = resolved
	} else {
		scopePkgs = b.packages
	}

	hasScopeKey := false
	for _, kv := range pairs {
		if kv.Key != "package" && kv.Key != "src" && kv.Key != "affects" {
			continue
		}
		hasScopeKey = true
		if project != "" {
			return nil, fmt.Errorf("cannot combine -p %q with --raw %s=... (Debbugs ORs repeated keys)", project, kv.Key)
		}
		if len(b.packages) == 0 {
			continue
		}
		vals := kv.Values
		if len(vals) == 0 {
			vals = []string{kv.Value}
		}
		for _, v := range vals {
			if !b.inScope(v) {
				return nil, fmt.Errorf("--raw value %s=%q is outside this tracker's configured packages (%s)", kv.Key, v, strings.Join(b.packages, ", "))
			}
		}
	}
	if !hasScopeKey && len(scopePkgs) > 0 {
		return cartesian(pairs, [][][]soapKV{rawScopeAlts(scopePkgs)}), nil
	}
	return [][]soapKV{pairs}, nil
}

// issueState normalizes a bug record's state: done/fixed (or a non-empty
// done field naming who closed it) is closed; everything else is open.
func issueState(r bugReport) core.State {
	if r.Done != "" || r.Pending == "done" || r.Pending == "fixed" {
		return core.StateClosed
	}
	return core.StateOpen
}

// createdAt is a record's creation time, or the zero Time if unset.
func createdAt(r bugReport) time.Time {
	if r.Date <= 0 {
		return time.Time{}
	}
	return time.Unix(r.Date, 0).UTC()
}

// updatedAt is a record's modification time (the later of last_modified and
// log_modified, falling back to date), or the zero Time if all are unset.
func updatedAt(r bugReport) time.Time {
	ts := max(r.LastModified, r.LogModified)
	if ts <= 0 {
		ts = r.Date
	}
	if ts <= 0 {
		return time.Time{}
	}
	return time.Unix(ts, 0).UTC()
}

// splitTags splits a Debbugs tag field (space- or comma-separated) into
// labels.
func splitTags(tags string) []string {
	return strings.FieldsFunc(tags, func(r rune) bool { return r == ' ' || r == ',' })
}

// hasAllTags reports whether every requested label appears in the record's
// tags (case-insensitive), giving bugrep's --label its AND semantics.
func hasAllTags(tags string, labels []string) bool {
	have := make(map[string]bool)
	for _, t := range splitTags(tags) {
		have[strings.ToLower(t)] = true
	}
	for _, l := range labels {
		if !have[strings.ToLower(l)] {
			return false
		}
	}
	return true
}

// matchesText reports whether every whitespace-separated term of text is a
// case-insensitive substring of the record's subject, summary, package or
// source (like Bugzilla's allwordssubstr). get_bugs has no free-text
// filter, so this runs client-side.
func matchesText(r bugReport, text string) bool {
	haystack := strings.ToLower(r.Subject + " " + r.Summary + " " + r.Package + " " + r.Source)
	for _, term := range strings.Fields(strings.ToLower(text)) {
		if !strings.Contains(haystack, term) {
			return false
		}
	}
	return true
}

// keep applies the filters get_bugs can't express natively (state, free
// text, timestamps, exact all-labels matching). When q.Raw is set, the
// default q.State filter is skipped so explicit --raw queries (e.g.
// archive=1 or bugs=NNN) are not silently filtered down to open bugs.
func (b *Backend) keep(r bugReport, q core.Query) bool {
	if q.Raw == "" {
		switch q.State {
		case core.StateClosed:
			if issueState(r) != core.StateClosed {
				return false
			}
		case core.StateAll:
			// keep both open and closed
		default: // open (and "")
			if issueState(r) != core.StateOpen {
				return false
			}
			if b.ignorePending && r.Pending == "pending-fixed" {
				return false
			}
		}
	}
	if len(q.Labels) > 0 && !hasAllTags(r.Tags, q.Labels) {
		return false
	}
	if q.Text != "" && !matchesText(r, q.Text) {
		return false
	}
	if !q.CreatedSince.IsZero() {
		if c := createdAt(r); !c.IsZero() && c.Before(q.CreatedSince) {
			return false
		}
	}
	if !q.UpdatedSince.IsZero() {
		if u := updatedAt(r); !u.IsZero() && u.Before(q.UpdatedSince) {
			return false
		}
	}
	return true
}

// hasPostFilters reports whether any client-side filter may drop hydrated
// bugs, in which case the exact total of matches is unknown.
func (b *Backend) hasPostFilters(q core.Query, plan searchPlan) bool {
	if q.Raw == "" && q.State != core.StateAll {
		// State is always enforced post-hydration because get_bugs does
		// not filter by status on the indexed code path.
		return true
	}
	return q.Text != "" || len(q.Labels) > 0 ||
		!q.CreatedSince.IsZero() || !q.UpdatedSince.IsZero() ||
		plan.newest || plan.udd
}
