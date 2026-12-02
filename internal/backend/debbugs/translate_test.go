// SPDX-License-Identifier: BSD-2-Clause
// SPDX-FileCopyrightText: 2026 Rafael Passos <rafael@rcpassos.me>
// SPDX-FileCopyrightText: 2026 Ricardo Branco

package debbugs

import (
	"strings"
	"testing"
	"time"

	"github.com/ricardobranco777/bugrep/internal/core"
)

func TestStatePairs(t *testing.T) {
	open := statePairs(core.StateOpen)
	if len(open) != 1 || open[0].Key != "archive" || open[0].Value != "0" {
		t.Errorf("open: %+v", open)
	}
	closed := statePairs(core.StateClosed)
	if len(closed) != 1 || closed[0].Key != "archive" || closed[0].Value != "both" {
		t.Errorf("closed: %+v", closed)
	}
	all := statePairs(core.StateAll)
	if len(all) != 1 || all[0].Key != "archive" || all[0].Value != "both" {
		t.Errorf("all: %+v", all)
	}
}

func TestPackageSelectors(t *testing.T) {
	sels := packageSelectors([]string{"apt"})
	if len(sels) != 3 {
		t.Fatalf("expected 3 selectors, got %v", sels)
	}
	if sels[0][0].Key != "package" || sels[1][0].Key != "src" || sels[2][0].Key != "affects" {
		t.Errorf("selectors: %v", sels)
	}
	if strings.Join(sels[2][0].Values, ",") != "apt,src:apt" {
		t.Errorf("bare affects selector: %v", sels[2])
	}

	sels = packageSelectors([]string{"src:linux"})
	if len(sels) != 2 || sels[0][0].Key != "src" || sels[0][0].Values[0] != "linux" {
		t.Fatalf("src: selectors: %v", sels)
	}
	if sels[1][0].Key != "affects" || sels[1][0].Values[0] != "src:linux" {
		t.Errorf("affects selector: %v", sels[1])
	}

	// Mixed binary and source packages share one query per aspect.
	sels = packageSelectors([]string{"apt", "src:linux"})
	if len(sels) != 3 || sels[1][0].Key != "src" || strings.Join(sels[1][0].Values, ",") != "apt,linux" {
		t.Errorf("mixed selectors: %v", sels)
	}
	if strings.Join(sels[2][0].Values, ",") != "apt,src:apt,src:linux" {
		t.Errorf("mixed affects: %v", sels[2])
	}
}

func testBackend(pkgs []string, user string) *Backend {
	return &Backend{name: "debian", typ: "bts", packages: pkgs, user: user, workers: 4}
}

func TestBuildPlanPackage(t *testing.T) {
	b := testBackend([]string{"apt"}, "")
	plan, err := b.buildPlan(core.Query{State: core.StateOpen})
	if err != nil {
		t.Fatal(err)
	}
	// package/src/affects alternatives, each ANDed with the state pairs.
	if len(plan.queries) != 3 || plan.newest || plan.udd {
		t.Fatalf("plan: %+v", plan)
	}
	for i, key := range []string{"package", "src", "affects"} {
		q := plan.queries[i]
		if q[0].Key != "archive" || q[len(q)-1].Key != key || q[len(q)-1].Values[0] != "apt" {
			t.Errorf("query %d: %v", i, q)
		}
	}
}

func TestBuildPlanProjectNarrowsConfiguredScope(t *testing.T) {
	b := testBackend([]string{"apt", "src:linux"}, "")
	plan, err := b.buildPlan(core.Query{State: core.StateOpen, Project: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	// Bare "linux" under configured "src:linux" maps to "src:linux" (src +
	// affects only, without widening to binary package=linux).
	if len(plan.queries) != 2 || plan.queries[0][1].Key != "src" || plan.queries[1][1].Key != "affects" {
		t.Fatalf("plan: %+v", plan)
	}
}

func TestBuildPlanProjectOutsideScope(t *testing.T) {
	b := testBackend([]string{"apt"}, "")
	if _, err := b.buildPlan(core.Query{Project: "nope"}); err == nil {
		t.Fatal("expected scope error")
	}
}

func TestBuildPlanProjectWithoutScope(t *testing.T) {
	b := testBackend(nil, "")
	plan, err := b.buildPlan(core.Query{Project: "apt"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.queries) != 3 || plan.newest {
		t.Fatalf("plan: %+v", plan)
	}
}

func TestBuildPlanAssigneeFanout(t *testing.T) {
	b := testBackend(nil, "")
	plan, err := b.buildPlan(core.Query{State: core.StateOpen, Assignee: "dev@debian.org"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.queries) != 2 {
		t.Fatalf("expected owner+maint queries, got %v", plan.queries)
	}
	if plan.queries[0][1].Key != "owner" || plan.queries[1][1].Key != "maint" {
		t.Errorf("queries: %v", plan.queries)
	}
}

func TestBuildPlanAssigneeAndPackage(t *testing.T) {
	b := testBackend(nil, "")
	plan, err := b.buildPlan(core.Query{State: core.StateOpen, Assignee: "dev@debian.org", Project: "apt"})
	if err != nil {
		t.Fatal(err)
	}
	// 3 package aspects x (owner, maint)
	if len(plan.queries) != 6 {
		t.Fatalf("expected 6 queries, got %d: %v", len(plan.queries), plan.queries)
	}
	for _, q := range plan.queries {
		last, prev := q[len(q)-1], q[len(q)-2]
		if last.Key != "owner" && last.Key != "maint" {
			t.Errorf("query missing assignee: %v", q)
		}
		if prev.Key != "package" && prev.Key != "src" && prev.Key != "affects" {
			t.Errorf("query missing package aspect: %v", q)
		}
	}
}

func TestBuildPlanUserDefault(t *testing.T) {
	b := testBackend(nil, "me@debian.org")
	plan, err := b.buildPlan(core.Query{State: core.StateOpen})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.queries) != 2 || plan.newest || plan.udd {
		t.Fatalf("plan: %+v", plan)
	}
	if plan.queries[0][1].Key != "owner" || plan.queries[0][1].Value != "me@debian.org" ||
		plan.queries[1][1].Key != "maint" {
		t.Errorf("queries: %v", plan.queries)
	}
}

func TestBuildPlanUnfiltered(t *testing.T) {
	b := testBackend(nil, "")
	plan, err := b.buildPlan(core.Query{State: core.StateOpen})
	if err != nil {
		t.Fatal(err)
	}
	if !plan.newest || len(plan.queries) != 0 || plan.udd {
		t.Fatalf("plan: %+v", plan)
	}
}

func TestBuildPlanSelectiveBase(t *testing.T) {
	b := testBackend(nil, "")
	plan, err := b.buildPlan(core.Query{State: core.StateOpen, Reporter: "sub@example.org", Labels: []string{"patch"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.queries) != 1 || plan.newest {
		t.Fatalf("plan: %+v", plan)
	}
	q := plan.queries[0]
	if q[1].Key != "submitter" || q[2].Key != "tag" || q[2].Values[0] != "patch" {
		t.Errorf("query: %v", q)
	}

	// With a configured user (no UDD), -l alone preserves the user's
	// owner/maint default scope instead of searching the whole BTS.
	b = testBackend(nil, "me@debian.org")
	plan, err = b.buildPlan(core.Query{State: core.StateOpen, Labels: []string{"patch"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.queries) != 2 || plan.queries[0][1].Key != "tag" || plan.queries[0][2].Key != "owner" || plan.queries[1][2].Key != "maint" {
		t.Errorf("label with user scope: %v", plan.queries)
	}

	// With UDD enabled (and no package scope), -l combines with both UDD and
	// owner/maint so owned bugs outside maintained packages remain visible.
	b.udd = true
	plan, err = b.buildPlan(core.Query{State: core.StateOpen, Labels: []string{"patch"}})
	if err != nil {
		t.Fatal(err)
	}
	if !plan.udd || len(plan.queries) != 2 || plan.queries[0][2].Key != "owner" || plan.queries[1][2].Key != "maint" {
		t.Errorf("label with UDD scope: %+v", plan)
	}
}

func TestBuildPlanUDD(t *testing.T) {
	b := testBackend(nil, "me@debian.org")
	b.udd = true
	plan, err := b.buildPlan(core.Query{State: core.StateOpen})
	if err != nil {
		t.Fatal(err)
	}
	if !plan.udd || plan.newest || len(plan.queries) != 2 ||
		plan.queries[0][1].Key != "owner" || plan.queries[1][1].Key != "maint" {
		t.Fatalf("plan: %+v", plan)
	}

	// An explicit -p overrides UDD scope.
	plan, err = b.buildPlan(core.Query{State: core.StateOpen, Project: "apt"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.udd || len(plan.queries) != 3 {
		t.Fatalf("plan with -p: %+v", plan)
	}

	// An explicit -r or -s closed disables UDD (UDD only returns the
	// configured user's open maintained/uploaded bugs).
	plan, err = b.buildPlan(core.Query{State: core.StateOpen, Reporter: "other@debian.org"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.udd || len(plan.queries) != 1 {
		t.Fatalf("plan with -r: %+v", plan)
	}
	plan, err = b.buildPlan(core.Query{State: core.StateClosed})
	if err != nil {
		t.Fatal(err)
	}
	if plan.udd || len(plan.queries) != 2 {
		t.Fatalf("plan with -s closed: %+v", plan)
	}

	// Configured packages restrict the tracker's scope, so UDD must not run
	// outside them.
	b.packages = []string{"apt"}
	plan, err = b.buildPlan(core.Query{State: core.StateOpen})
	if err != nil {
		t.Fatal(err)
	}
	if plan.udd || len(plan.queries) != 3 {
		t.Fatalf("plan with configured packages: %+v", plan)
	}
}

func TestRawPairs(t *testing.T) {
	pairs, err := rawPairs("Package=apt&SEVERITY=serious&severity=grave&BUGS=123&bugs=456&archive=both")
	if err != nil {
		t.Fatal(err)
	}
	// keys are lowercased and sorted: archive, bugs, package, severity
	if len(pairs) != 4 {
		t.Fatalf("pairs: %v", pairs)
	}
	if pairs[1].Key != "bugs" || len(pairs[1].Ints) != 2 || pairs[1].Ints[0] != 123 || pairs[1].Ints[1] != 456 {
		t.Errorf("bugs pair: %+v", pairs[1])
	}
	if pairs[2].Key != "package" || pairs[2].Value != "apt" {
		t.Errorf("package pair: %+v", pairs[2])
	}
	if pairs[3].Key != "severity" || len(pairs[3].Values) != 2 {
		t.Errorf("severity pair: %+v", pairs[3])
	}
}

func TestRawPairsInvalid(t *testing.T) {
	if _, err := rawPairs(""); err == nil {
		t.Error("expected error for empty raw query")
	}
	if _, err := rawPairs("bugs=abc"); err == nil {
		t.Error("expected error for non-numeric bugs value")
	}
}

func TestEnforceRawScope(t *testing.T) {
	b := testBackend([]string{"apt", "src:linux"}, "")

	// No scope key in the raw query: binary packages use "package",
	// "src:"-prefixed packages use "src".
	queries, err := b.enforceRawScope([]soapKV{{Key: "severity", Value: "serious"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 2 ||
		queries[0][1].Key != "package" || queries[0][1].Value != "apt" ||
		queries[1][1].Key != "src" || queries[1][1].Value != "linux" {
		t.Errorf("queries: %v", queries)
	}

	// In-scope values pass, matching -p's binary/source coverage.
	queries, err = b.enforceRawScope([]soapKV{{Key: "src", Value: "linux"}}, "")
	if err != nil || len(queries) != 1 {
		t.Errorf("in-scope src: %v %v", queries, err)
	}
	queries, err = b.enforceRawScope([]soapKV{{Key: "package", Value: "linux"}}, "")
	if err != nil || len(queries) != 1 {
		t.Errorf("in-scope bare under src: %v %v", queries, err)
	}
	queries, err = b.enforceRawScope([]soapKV{{Key: "src", Value: "apt"}}, "")
	if err != nil || len(queries) != 1 {
		t.Errorf("in-scope src under bare: %v %v", queries, err)
	}

	// Narrowing via -p linux under configured src:linux preserves src=linux.
	queries, err = b.enforceRawScope([]soapKV{{Key: "severity", Value: "serious"}}, "linux")
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 || queries[0][1].Key != "src" || queries[0][1].Value != "linux" {
		t.Errorf("narrowed queries: %v", queries)
	}

	// Out-of-scope, empty, or conflicting (-p + raw scope key) values are rejected.
	if _, err := b.enforceRawScope([]soapKV{{Key: "package", Value: "nope"}}, ""); err == nil {
		t.Error("expected error for out-of-scope package")
	}
	if _, err := b.enforceRawScope([]soapKV{{Key: "package", Value: ""}}, ""); err == nil {
		t.Error("expected error for empty raw package value")
	}
	if _, err := b.enforceRawScope([]soapKV{{Key: "src", Value: "src:"}}, ""); err == nil {
		t.Error("expected error for empty src: prefix")
	}
	if _, err := b.enforceRawScope([]soapKV{{Key: "package", Value: "linux"}}, "apt"); err == nil {
		t.Error("expected error when combining -p with --raw package=...")
	}
	if _, err := b.enforceRawScope([]soapKV{{Key: "severity", Value: "serious"}}, "nope"); err == nil {
		t.Error("expected error for out-of-scope project")
	}

	// Without configured packages, -p src:apt becomes src=apt (not package=apt),
	// and combining -p with a raw scope key is still rejected instead of emitting
	// duplicate ORed keys.
	b = testBackend(nil, "")
	queries, err = b.enforceRawScope([]soapKV{{Key: "severity", Value: "serious"}}, "src:apt")
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 || len(queries[0]) != 2 || queries[0][1].Key != "src" || queries[0][1].Value != "apt" {
		t.Errorf("queries: %v", queries)
	}
	if _, err := b.enforceRawScope([]soapKV{{Key: "package", Value: "foo"}}, "bar"); err == nil {
		t.Error("expected error when combining -p with --raw package=... without configured scope")
	}
}

func TestKeepState(t *testing.T) {
	open := bugReport{Pending: "pending"}
	fixed := bugReport{Pending: "pending-fixed", Tags: "pending"}
	done := bugReport{Pending: "done", Done: "closer@example.org"}

	b := &Backend{}
	if !b.keep(open, core.Query{State: core.StateOpen}) {
		t.Error("open bug not kept by open query")
	}
	if b.keep(done, core.Query{State: core.StateOpen}) {
		t.Error("done bug kept by open query")
	}
	if !b.keep(done, core.Query{State: core.StateClosed}) {
		t.Error("done bug not kept by closed query")
	}
	if !b.keep(open, core.Query{State: core.StateAll}) || !b.keep(done, core.Query{State: core.StateAll}) {
		t.Error("state all should keep both")
	}
	if !b.keep(fixed, core.Query{State: core.StateOpen}) {
		t.Error("pending-fixed kept by open query by default")
	}

	b.ignorePending = true
	if b.keep(fixed, core.Query{State: core.StateOpen}) {
		t.Error("pending-fixed kept despite ignore_pending")
	}
	// ignore_pending only applies to open searches.
	if !b.keep(fixed, core.Query{State: core.StateAll}) {
		t.Error("ignore_pending filtered a state=all search")
	}
	// --raw queries are not filtered by the default StateOpen.
	if !b.keep(done, core.Query{State: core.StateOpen, Raw: "bugs=123"}) {
		t.Error("done bug dropped from --raw query by default state=open")
	}
}

func TestKeepLabels(t *testing.T) {
	r := bugReport{Tags: "patch security"}
	q := core.Query{State: core.StateAll, Labels: []string{"Patch", "security"}}
	if !(&Backend{}).keep(r, q) {
		t.Error("all-labels match failed")
	}
	q.Labels = []string{"patch", "confirmed"}
	if (&Backend{}).keep(r, q) {
		t.Error("partial label match kept")
	}
}

func TestKeepText(t *testing.T) {
	r := bugReport{Subject: "kernel panic on boot", Package: "linux-image", Source: "linux", Summary: "boot fails"}
	b := &Backend{}
	if !b.keep(r, core.Query{State: core.StateAll, Text: "PANIC boot"}) {
		t.Error("multi-word text match failed")
	}
	if b.keep(r, core.Query{State: core.StateAll, Text: "panic disk"}) {
		t.Error("non-matching text kept")
	}
	if !b.keep(r, core.Query{State: core.StateAll, Text: "linux"}) {
		t.Error("package/source text match failed")
	}
}

func TestKeepTimestamps(t *testing.T) {
	now := time.Now()
	r := bugReport{
		Date:         now.Add(-48 * time.Hour).Unix(),
		LastModified: now.Add(-24 * time.Hour).Unix(),
	}
	b := &Backend{}
	if b.keep(r, core.Query{State: core.StateAll, CreatedSince: now.Add(-24 * time.Hour)}) {
		t.Error("old bug kept by CreatedSince")
	}
	if !b.keep(r, core.Query{State: core.StateAll, CreatedSince: now.Add(-72 * time.Hour)}) {
		t.Error("recent bug dropped by CreatedSince")
	}
	if b.keep(r, core.Query{State: core.StateAll, UpdatedSince: now.Add(-12 * time.Hour)}) {
		t.Error("stale bug kept by UpdatedSince")
	}
	if !b.keep(r, core.Query{State: core.StateAll, UpdatedSince: now.Add(-48 * time.Hour)}) {
		t.Error("fresh bug dropped by UpdatedSince")
	}

	// Missing timestamps stay zero and are not dropped by --since/--created-since.
	zero := bugReport{}
	if !createdAt(zero).IsZero() || !updatedAt(zero).IsZero() {
		t.Errorf("expected zero timestamps for unset epochs, got %v / %v", createdAt(zero), updatedAt(zero))
	}
	if !b.keep(zero, core.Query{State: core.StateAll, CreatedSince: now, UpdatedSince: now}) {
		t.Error("record without timestamps dropped by since filters")
	}
}

func TestIssueState(t *testing.T) {
	for pending, want := range map[string]core.State{
		"pending":       core.StateOpen,
		"pending-fixed": core.StateOpen,
		"forwarded":     core.StateOpen,
		"fixed":         core.StateClosed,
		"done":          core.StateClosed,
	} {
		if got := issueState(bugReport{Pending: pending}); got != want {
			t.Errorf("pending %q: got %s, want %s", pending, got, want)
		}
	}
	if got := issueState(bugReport{Pending: "pending", Done: "someone@example.org"}); got != core.StateClosed {
		t.Errorf("done field set: got %s", got)
	}
}
