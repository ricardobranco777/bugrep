// SPDX-License-Identifier: BSD-2-Clause

package bugzilla

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ricardobranco777/bugrep/internal/core"
)

func newTestBackend(t *testing.T, handler http.HandlerFunc) *Backend {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Backend{
		name:   "bz-test",
		client: &client{http: srv.Client(), baseURL: srv.URL, apiKey: "test-key"},
	}
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Fatal(err)
	}
}

// writeBugs serves bugs like a Bugzilla with no page-size cap: it honors
// offset and returns an empty page past the end. The backend only stops on an
// empty page (or total_matches), so handlers that ignore offset would be paged
// forever.
func writeBugs(t *testing.T, w http.ResponseWriter, r *http.Request, bugs []any) {
	t.Helper()
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	offset = min(offset, len(bugs))
	writeJSON(t, w, map[string]any{"bugs": bugs[offset:]})
}

func rawBug(id int, summary string) map[string]any {
	return map[string]any{
		"id": id, "summary": summary, "status": "NEW", "resolution": "",
		"priority": "high", "severity": "normal",
		"assigned_to": "bob@example.com", "creator": "alice@example.com",
		"keywords": []string{"regression"}, "product": "Fedora", "component": "kernel",
		"creation_time": "2026-01-01T00:00:00Z", "last_change_time": "2026-02-01T00:00:00Z",
	}
}

func TestSearchSinglePage(t *testing.T) {
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/bug" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if r.Header.Get("X-BUGZILLA-API-KEY") != "test-key" {
			t.Errorf("missing api key header")
		}
		writeBugs(t, w, r, []any{rawBug(2234567, "Something broke")})
	})

	issues, err := b.Search(t.Context(), core.Query{State: core.StateOpen})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 {
		t.Fatalf("expected 1 issue, got %d", len(issues))
	}
	got := issues[0]
	if got.Key != "2234567" || got.Ref() != "bz-test#2234567" {
		t.Errorf("unexpected key/ref: %+v", got)
	}
	if got.State != core.StateOpen {
		t.Errorf("expected open state for empty resolution, got %q", got.State)
	}
	if got.Assignee != "bob@example.com" || got.Reporter != "alice@example.com" {
		t.Errorf("unexpected assignee/reporter: %+v", got)
	}
	if got.URL != b.client.baseURL+"/show_bug.cgi?id=2234567" {
		t.Errorf("unexpected URL: %s", got.URL)
	}
}

func TestSearchComponentAsArray(t *testing.T) {
	// Red Hat's Bugzilla fork (bugzilla.redhat.com) returns "component" as
	// a JSON array (multi-component support), unlike stock Bugzilla, which
	// returns a plain string.
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		bug := rawBug(1, "Kernel oops")
		bug["component"] = []string{"kernel", "GFS-kernel"}
		writeBugs(t, w, r, []any{bug})
	})
	issues, err := b.Search(t.Context(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	components, _ := issues[0].Extra["components"].([]string)
	if len(components) != 2 || components[0] != "kernel" || components[1] != "GFS-kernel" {
		t.Errorf("expected both components preserved, got %v", components)
	}
}

func TestSearchComponentAsPlainString(t *testing.T) {
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		writeBugs(t, w, r, []any{rawBug(1, "Something broke")})
	})
	issues, err := b.Search(t.Context(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	components, _ := issues[0].Extra["components"].([]string)
	if len(components) != 1 || components[0] != "kernel" {
		t.Errorf("expected the plain string component wrapped in a slice, got %v", components)
	}
}

func TestSearchClosedResolution(t *testing.T) {
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		bug := rawBug(1, "Fixed thing")
		bug["resolution"] = "FIXED"
		bug["status"] = "CLOSED"
		writeBugs(t, w, r, []any{bug})
	})
	issues, err := b.Search(t.Context(), core.Query{State: core.StateClosed})
	if err != nil {
		t.Fatal(err)
	}
	if issues[0].State != core.StateClosed {
		t.Errorf("expected closed state, got %q", issues[0].State)
	}
	if issues[0].Status != "CLOSED (FIXED)" {
		t.Errorf("expected status to include resolution, got %q", issues[0].Status)
	}
}

func TestSearchPagination(t *testing.T) {
	var requests int
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		var bugs []any
		for id := offset + 1; id <= min(offset+limit, pageSize+1); id++ {
			bugs = append(bugs, rawBug(id, "bug"))
		}
		writeJSON(t, w, map[string]any{"bugs": bugs})
	})

	issues, err := b.Search(t.Context(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != pageSize+1 {
		t.Fatalf("expected %d issues, got %d", pageSize+1, len(issues))
	}
	if requests != 3 {
		t.Fatalf("expected 3 requests (a full page, a short page, then the empty page that ends the search), got %d", requests)
	}
}

// bugzilla.redhat.com answers every search with 20 bugs whatever limit was
// asked for. The backend must neither stop at the first (short) page nor
// skip bugs by advancing offset by pageSize.
func TestSearchServerIgnoresLimit(t *testing.T) {
	const serverPage, total = 20, 45
	for _, tc := range []struct {
		name        string
		sendTotal   bool
		wantOffsets []string
	}{
		{"with total_matches", true, []string{"0", "20", "40"}},
		{"without total_matches", false, []string{"0", "20", "40", "45"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var offsets []string
			b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
				offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
				offsets = append(offsets, strconv.Itoa(offset))
				var bugs []any
				for id := offset + 1; id <= min(offset+serverPage, total); id++ {
					bugs = append(bugs, rawBug(id, "bug"))
				}
				resp := map[string]any{"bugs": bugs, "limit": strconv.Itoa(serverPage), "offset": offset}
				if tc.sendTotal {
					resp["total_matches"] = total
				}
				writeJSON(t, w, resp)
			})

			issues, err := b.Search(t.Context(), core.Query{})
			if err != nil {
				t.Fatal(err)
			}
			if len(issues) != total {
				t.Fatalf("expected %d issues, got %d", total, len(issues))
			}
			seen := map[string]bool{}
			for _, is := range issues {
				if seen[is.Key] {
					t.Fatalf("duplicate issue %s", is.Key)
				}
				seen[is.Key] = true
			}
			if !slices.Equal(offsets, tc.wantOffsets) {
				t.Fatalf("offsets requested = %v, want %v", offsets, tc.wantOffsets)
			}
		})
	}
}

func TestSearchWithoutCriteriaGetsHint(t *testing.T) {
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{"error": true, "code": 1000,
			"message": "You may not search, or create saved searches, without any search terms."})
	})
	_, err := b.Search(t.Context(), core.Query{State: core.StateAll})
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"without any search terms", "at least one filter"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should contain %q", err, want)
		}
	}
}

func TestOtherSearchErrorsGetNoHint(t *testing.T) {
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{"error": true, "code": 306, "message": "Invalid Bugzilla_api_key."})
	})
	_, err := b.Search(t.Context(), core.Query{})
	if err == nil || strings.Contains(err.Error(), "at least one filter") {
		t.Fatalf("unrelated errors must not carry the hint, got %v", err)
	}
}

func TestSearchResolvesMe(t *testing.T) {
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/whoami":
			writeJSON(t, w, map[string]string{"name": "alice@example.com"})
		case "/rest/bug":
			if got := r.URL.Query().Get("assigned_to"); got != "alice@example.com" {
				t.Errorf(`expected assigned_to=alice@example.com (resolved from "me"), got %q`, got)
			}
			writeJSON(t, w, map[string]any{"bugs": []any{}})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	})
	if _, err := b.Search(t.Context(), core.Query{Assignee: "me"}); err != nil {
		t.Fatal(err)
	}
}

func TestSearchResolvesMeFromConfiguredUserWithoutWhoami(t *testing.T) {
	// When `user` is set in config, "me" resolves without ever calling
	// /rest/whoami — required on instances (bugzilla.suse.com) that don't
	// expose it at all.
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/whoami" {
			t.Fatal("should not call /rest/whoami when \"user\" is configured")
		}
		if got := r.URL.Query().Get("assigned_to"); got != "bob@example.com" {
			t.Errorf(`expected assigned_to=bob@example.com from the configured user, got %q`, got)
		}
		writeJSON(t, w, map[string]any{"bugs": []any{}})
	})
	b.login = "bob@example.com"

	if _, err := b.Search(t.Context(), core.Query{Assignee: "me"}); err != nil {
		t.Fatal(err)
	}
}

func TestGetWithComments(t *testing.T) {
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/bug/2234567":
			writeJSON(t, w, map[string]any{"bugs": []any{rawBug(2234567, "Something broke")}})
		case "/rest/bug/2234567/comment":
			writeJSON(t, w, map[string]any{
				"bugs": map[string]any{
					"2234567": map[string]any{
						"comments": []any{
							map[string]any{"creator": "bob@example.com", "creation_time": "2026-01-02T00:00:00Z", "text": "confirmed"},
						},
					},
				},
			})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	})

	issue, err := b.Get(t.Context(), "2234567", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(issue.Comments) != 1 || issue.Comments[0].Author != "bob@example.com" || issue.Comments[0].Body != "confirmed" {
		t.Errorf("unexpected comments: %+v", issue.Comments)
	}
	if !issue.Comments[0].Created.Equal(time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("unexpected comment time: %v", issue.Comments[0].Created)
	}
}

func TestGetNotFound(t *testing.T) {
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{"bugs": []any{}, "faults": []any{map[string]any{"id": 999, "faultString": "not found"}}})
	})
	if _, err := b.Get(t.Context(), "999", false); err == nil {
		t.Fatal("expected error for empty bugs array")
	}
}

func TestErrorEmbeddedIn200Response(t *testing.T) {
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		// Bugzilla often reports errors as HTTP 200 with an "error" body.
		writeJSON(t, w, map[string]any{"error": true, "message": "Invalid Bugzilla_api_key.", "code": 306})
	})
	_, err := b.Search(t.Context(), core.Query{})
	if err == nil || !strings.Contains(err.Error(), "Invalid Bugzilla_api_key") {
		t.Fatalf("expected embedded error message surfaced, got %v", err)
	}
}

func TestErrorNon2xxStatus(t *testing.T) {
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(t, w, map[string]any{"error": true, "message": "Bad request.", "code": 32000})
	})
	_, err := b.Search(t.Context(), core.Query{})
	if err == nil || !strings.Contains(err.Error(), "Bad request.") {
		t.Fatalf("expected error message surfaced, got %v", err)
	}
}

func TestCheckAuthenticated(t *testing.T) {
	var gotPath string
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		writeJSON(t, w, map[string]string{"name": "alice@example.com"})
	})
	if err := b.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/rest/whoami" {
		t.Errorf("expected /rest/whoami, got %s", gotPath)
	}
}

func TestCheckAuthenticatedFallsBackWhenWhoamiIsMissing(t *testing.T) {
	// Some real installs (bugzilla.suse.com) don't expose /rest/whoami at
	// all, even with a valid key: it 404s regardless. Check should fall
	// back to a plain connectivity check rather than reporting a false
	// authentication failure.
	var gotPaths []string
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.URL.Path)
		if r.URL.Path == "/rest/whoami" {
			w.WriteHeader(http.StatusNotFound)
			writeJSON(t, w, map[string]any{"error": true, "message": "A REST API resource was not found for 'GET /whoami'.", "code": 32614})
			return
		}
		writeJSON(t, w, map[string]string{"version": "5.0.6"})
	})
	if err := b.Check(t.Context()); err != nil {
		t.Fatalf("expected Check to fall back instead of failing, got %v", err)
	}
	if len(gotPaths) != 2 || gotPaths[0] != "/rest/whoami" || gotPaths[1] != "/rest/version" {
		t.Errorf("expected whoami then a version fallback, got %v", gotPaths)
	}
}

func TestCheckAuthenticatedRealAuthFailureIsNotSwallowed(t *testing.T) {
	// A genuine auth failure (401, not a missing endpoint) must still be
	// reported, not silently papered over by the 404 fallback.
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	if err := b.Check(t.Context()); err == nil {
		t.Fatal("expected a real 401 to still be reported as a failure")
	}
}

func TestCheckUnauthenticatedUsesVersion(t *testing.T) {
	var gotPath string
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		writeJSON(t, w, map[string]string{"version": "5.0.6"})
	})
	b.client.apiKey = ""
	if err := b.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/rest/version" {
		t.Errorf("expected /rest/version, got %s", gotPath)
	}
}

// With Red Hat's total_matches, the pages after the first are fetched
// concurrently, and the result keeps the server's order.
func TestSearchConcurrentPages(t *testing.T) {
	const serverPage, total = 20, 205
	var mu sync.Mutex
	var offsets []int
	var inFlight, maxInFlight atomic.Int32
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for m := maxInFlight.Load(); n > m && !maxInFlight.CompareAndSwap(m, n); m = maxInFlight.Load() {
		}
		time.Sleep(5 * time.Millisecond)

		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		mu.Lock()
		offsets = append(offsets, offset)
		mu.Unlock()
		var bugs []any
		for id := offset + 1; id <= min(offset+serverPage, total); id++ {
			bugs = append(bugs, rawBug(id, "bug"))
		}
		writeJSON(t, w, map[string]any{"bugs": bugs, "total_matches": total})
	})
	b.workers = 4

	issues, err := b.Search(t.Context(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != total {
		t.Fatalf("expected %d issues, got %d", total, len(issues))
	}
	for i, is := range issues {
		if is.Key != strconv.Itoa(i+1) {
			t.Fatalf("issue %d has key %s: the server's order was not kept", i, is.Key)
		}
	}
	slices.Sort(offsets)
	if want := []int{0, 20, 40, 60, 80, 100, 120, 140, 160, 180, 200}; !slices.Equal(offsets, want) {
		t.Errorf("offsets = %v, want %v", offsets, want)
	}
	if m := maxInFlight.Load(); m < 2 || m > 4 {
		t.Errorf("max concurrent requests = %d, want between 2 and 4", m)
	}
}

// Stock Bugzilla reports no total, so pages must be read one at a time.
func TestSearchWithoutTotalIsSequential(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for m := maxInFlight.Load(); n > m && !maxInFlight.CompareAndSwap(m, n); m = maxInFlight.Load() {
		}
		time.Sleep(2 * time.Millisecond)
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		var bugs []any
		for id := offset + 1; id <= min(offset+20, 65); id++ {
			bugs = append(bugs, rawBug(id, "bug"))
		}
		writeJSON(t, w, map[string]any{"bugs": bugs})
	})
	b.workers = 4

	issues, err := b.Search(t.Context(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 65 {
		t.Fatalf("expected 65 issues, got %d", len(issues))
	}
	if m := maxInFlight.Load(); m != 1 {
		t.Errorf("max concurrent requests = %d, want 1", m)
	}
}

// When the per-tracker timeout expires mid-search, the bugs read so far are
// returned with an IncompleteError rather than thrown away.
func TestSearchTimeoutReturnsPartialResults(t *testing.T) {
	const serverPage, total = 20, 100
	b := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		if offset >= 60 {
			<-r.Context().Done() // too slow: the client gives up
			return
		}
		var bugs []any
		for id := offset + 1; id <= offset+serverPage; id++ {
			bugs = append(bugs, rawBug(id, "bug"))
		}
		writeJSON(t, w, map[string]any{"bugs": bugs, "total_matches": total})
	})
	b.workers = 1

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	issues, err := b.Search(ctx, core.Query{})

	var inc *core.IncompleteError
	if !errors.As(err, &inc) {
		t.Fatalf("err = %v, want *core.IncompleteError", err)
	}
	if len(issues) != 60 || inc.Total != total {
		t.Fatalf("got %d issues of %d, want 60 of %d", len(issues), inc.Total, total)
	}
}
