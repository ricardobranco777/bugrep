// SPDX-License-Identifier: BSD-2-Clause

package gitea

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ricardobranco777/bugrep/internal/core"
)

func newTestBackend(t *testing.T, sc scope, handler http.HandlerFunc) *Backend {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Backend{
		name:   "gt-test",
		typ:    "forgejo",
		client: &client{http: srv.Client(), baseURL: srv.URL, token: "test-token"},
		scope:  sc,
	}
}

// writeJSON encodes v. For a list it also sets X-Total-Count to the list
// length unless the handler already set one, because the backend no longer
// treats a short page as the last page: fixed-list handlers that ignore the
// page parameter would otherwise be paged forever.
func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Slice && w.Header().Get("X-Total-Count") == "" {
		w.Header().Set("X-Total-Count", strconv.Itoa(rv.Len()))
	}
	writeJSONNoTotal(t, w, v)
}

// writeJSONNoTotal encodes v without adding an X-Total-Count header.
func writeJSONNoTotal(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Fatal(err)
	}
}

func sampleItem(number int, repoFullName string) issueItem {
	return issueItem{
		Number:     number,
		Title:      "Something broke",
		State:      "open",
		HTMLURL:    "https://example.org/" + repoFullName + "/issues/1",
		User:       giteaUserRef{Login: "alice"},
		Assignees:  []giteaUserRef{{Login: "bob"}},
		Labels:     []giteaLabel{{Name: "bug"}},
		Repository: &giteaRepoRef{FullName: repoFullName},
		CreatedAt:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		UpdatedAt:  time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}
}

func TestSearchRepoTarget(t *testing.T) {
	b := newTestBackend(t, scope{Repos: []string{"owner/repo"}}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/owner/repo/issues" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if r.URL.Query().Get("type") != "issues" {
			t.Errorf("expected type=issues, got %q", r.URL.Query().Get("type"))
		}
		writeJSON(t, w, []issueItem{
			sampleItem(1, "owner/repo"),
			{Number: 2, Repository: &giteaRepoRef{FullName: "owner/repo"}, PullRequest: &struct{}{}},
		})
	})

	issues, err := b.Search(context.Background(), core.Query{State: core.StateOpen})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 {
		t.Fatalf("expected 1 issue (PR filtered out), got %d: %+v", len(issues), issues)
	}
	got := issues[0]
	if got.Key != "owner/repo#1" || got.Ref() != "gt-test#owner/repo#1" {
		t.Errorf("unexpected key/ref: %+v", got)
	}
	if got.Type != "forgejo" {
		t.Errorf("expected Type to reflect the configured tracker type, got %q", got.Type)
	}
	if got.Assignee != "bob" || got.Reporter != "alice" {
		t.Errorf("unexpected assignee/reporter: %+v", got)
	}
}

func TestSearchOrgTarget(t *testing.T) {
	b := newTestBackend(t, scope{Orgs: []string{"myorg"}}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/issues/search" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if r.URL.Query().Get("owner") != "myorg" {
			t.Errorf("expected owner=myorg, got %q", r.URL.Query().Get("owner"))
		}
		writeJSON(t, w, []issueItem{sampleItem(1, "myorg/somerepo")})
	})

	issues, err := b.Search(context.Background(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 {
		t.Fatalf("expected 1 issue, got %d", len(issues))
	}
}

func TestSearchOrgTargetSkipsLiteralAssignee(t *testing.T) {
	b := newTestBackend(t, scope{Orgs: []string{"myorg"}}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("assigned_by") != "" || r.URL.Query().Get("assigned") != "" {
			t.Errorf("expected no assignee filter applied to an org-wide search, got %v", r.URL.Query())
		}
		writeJSON(t, w, []issueItem{})
	})
	// Should succeed (with a warning printed, not an error) rather than fail outright.
	if _, err := b.Search(context.Background(), core.Query{Assignee: "alice"}); err != nil {
		t.Fatal(err)
	}
}

func TestSearchPagination(t *testing.T) {
	var requests int
	b := newTestBackend(t, scope{Repos: []string{"owner/repo"}}, func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("X-Total-Count", strconv.Itoa(pageSize+1))
		page := r.URL.Query().Get("page")
		var items []issueItem
		if page == "1" {
			for i := range pageSize {
				items = append(items, sampleItem(i+1, "owner/repo"))
			}
		} else {
			items = append(items, sampleItem(1000, "owner/repo"))
		}
		writeJSON(t, w, items)
	})

	issues, err := b.Search(context.Background(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != pageSize+1 {
		t.Fatalf("expected %d issues, got %d", pageSize+1, len(issues))
	}
	if requests != 2 {
		t.Fatalf("expected 2 requests (X-Total-Count reached after page 2), got %d", requests)
	}
}

// A server whose MAX_RESPONSE_ITEMS is below our page size returns short
// pages. Neither the short page nor a missing X-Total-Count may end the
// search early.
func TestSearchPaginationServerCapBelowPageSize(t *testing.T) {
	const serverMax, total = 30, 65
	for _, tc := range []struct {
		name        string
		sendTotal   bool
		wantRequest int
	}{
		{"with X-Total-Count", true, 3},
		{"without X-Total-Count", false, 4}, // the empty page proves the end
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests int
			b := newTestBackend(t, scope{Repos: []string{"owner/repo"}}, func(w http.ResponseWriter, r *http.Request) {
				requests++
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				var items []issueItem
				for n := (page-1)*serverMax + 1; n <= min(page*serverMax, total); n++ {
					items = append(items, sampleItem(n, "owner/repo"))
				}
				if tc.sendTotal {
					w.Header().Set("X-Total-Count", strconv.Itoa(total))
					writeJSON(t, w, items)
				} else {
					writeJSONNoTotal(t, w, items)
				}
			})
			issues, err := b.Search(context.Background(), core.Query{})
			if err != nil {
				t.Fatal(err)
			}
			if len(issues) != total {
				t.Fatalf("expected %d issues, got %d", total, len(issues))
			}
			if requests != tc.wantRequest {
				t.Fatalf("expected %d requests, got %d", tc.wantRequest, requests)
			}
		})
	}
}

func TestSearchOrgPaginationServerCapBelowPageSize(t *testing.T) {
	const serverMax, total = 20, 45
	b := newTestBackend(t, scope{Orgs: []string{"myorg"}}, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Total-Count", strconv.Itoa(total))
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		var items []issueItem
		for n := (page-1)*serverMax + 1; n <= min(page*serverMax, total); n++ {
			items = append(items, sampleItem(n, "myorg/r"))
		}
		writeJSON(t, w, items)
	})
	issues, err := b.Search(context.Background(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != total {
		t.Fatalf("expected %d issues, got %d", total, len(issues))
	}
}

func TestGetCommentsServerCapBelowPageSize(t *testing.T) {
	const serverMax, total = 2, 5
	b := newTestBackend(t, scope{Repos: []string{"owner/repo"}}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/owner/repo/issues/1":
			writeJSON(t, w, sampleItem(1, "owner/repo"))
		case "/api/v1/repos/owner/repo/issues/1/comments":
			w.Header().Set("X-Total-Count", strconv.Itoa(total))
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			var items []commentItem
			for n := (page-1)*serverMax + 1; n <= min(page*serverMax, total); n++ {
				items = append(items, commentItem{User: giteaUserRef{Login: "bob"}, Body: "c" + strconv.Itoa(n)})
			}
			writeJSON(t, w, items)
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	})
	issue, err := b.Get(context.Background(), "owner/repo#1", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(issue.Comments) != total {
		t.Fatalf("expected %d comments, got %d", total, len(issue.Comments))
	}
}

func TestSearchProjectOutsideScope(t *testing.T) {
	b := newTestBackend(t, scope{Orgs: []string{"myorg"}}, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("no HTTP request should be made for an out-of-scope project")
	})
	if _, err := b.Search(context.Background(), core.Query{Project: "other/repo"}); err == nil {
		t.Fatal("expected error for a project outside the configured scope")
	}
}

func TestGetWithComments(t *testing.T) {
	b := newTestBackend(t, scope{Repos: []string{"owner/repo"}}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/owner/repo/issues/1":
			writeJSON(t, w, sampleItem(1, "owner/repo"))
		case "/api/v1/repos/owner/repo/issues/1/comments":
			writeJSON(t, w, []commentItem{{User: giteaUserRef{Login: "bob"}, Body: "confirmed", CreatedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	})

	issue, err := b.Get(context.Background(), "owner/repo#1", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(issue.Comments) != 1 || issue.Comments[0].Author != "bob" {
		t.Errorf("unexpected comments: %+v", issue.Comments)
	}
}

func TestGetInvalidKey(t *testing.T) {
	b := newTestBackend(t, scope{Repos: []string{"owner/repo"}}, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("no HTTP request should be made for an invalid key")
	})
	if _, err := b.Get(context.Background(), "not-a-valid-key", false); err == nil {
		t.Fatal("expected error for a key without owner/repo#number")
	}
}

func TestCheckAuthenticated(t *testing.T) {
	var gotPath, gotHeader string
	b := newTestBackend(t, scope{Repos: []string{"owner/repo"}}, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeader = r.Header.Get("Authorization")
		writeJSON(t, w, map[string]string{"login": "alice"})
	})
	if err := b.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/v1/user" {
		t.Errorf("expected /api/v1/user, got %s", gotPath)
	}
	if gotHeader != "token test-token" {
		t.Errorf("expected token auth header, got %q", gotHeader)
	}
}

func TestCheckUnauthenticated(t *testing.T) {
	var gotPath string
	b := newTestBackend(t, scope{Repos: []string{"owner/repo"}}, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		writeJSON(t, w, map[string]string{"version": "1.22.0"})
	})
	b.client.token = ""
	if err := b.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/v1/version" {
		t.Errorf("expected /api/v1/version, got %s", gotPath)
	}
}

// With X-Total-Count, pages after the first are fetched concurrently, using
// the server's capped page size, and the result keeps the server's order.
func TestSearchConcurrentPages(t *testing.T) {
	const serverMax, total = 30, 200
	var mu sync.Mutex
	var pages []int
	var inFlight, maxInFlight atomic.Int32
	b := newTestBackend(t, scope{Repos: []string{"owner/repo"}}, func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for m := maxInFlight.Load(); n > m && !maxInFlight.CompareAndSwap(m, n); m = maxInFlight.Load() {
		}
		time.Sleep(5 * time.Millisecond)

		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if got := r.URL.Query().Get("limit"); got != strconv.Itoa(pageSize) {
			t.Errorf("limit = %s, want the requested %d on every page", got, pageSize)
		}
		mu.Lock()
		pages = append(pages, page)
		mu.Unlock()
		var items []issueItem
		for n := (page-1)*serverMax + 1; n <= min(page*serverMax, total); n++ {
			items = append(items, sampleItem(n, "owner/repo"))
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(total))
		writeJSON(t, w, items)
	})
	b.workers = 4

	issues, err := b.Search(context.Background(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != total {
		t.Fatalf("expected %d issues, got %d", total, len(issues))
	}
	for i, is := range issues {
		if want := "owner/repo#" + strconv.Itoa(i+1); is.Key != want {
			t.Fatalf("issue %d is %s, want %s: the server's order was not kept", i, is.Key, want)
		}
	}
	slices.Sort(pages)
	if want := []int{1, 2, 3, 4, 5, 6, 7}; !slices.Equal(pages, want) {
		t.Errorf("pages = %v, want %v", pages, want)
	}
	if m := maxInFlight.Load(); m < 2 || m > 4 {
		t.Errorf("max concurrent requests = %d, want between 2 and 4", m)
	}
}

// A fan-out search where one repo finishes and another runs out of time
// returns both repos' issues, with the combined total.
func TestSearchTimeoutFanOutPartialResults(t *testing.T) {
	const serverMax = 30
	b := newTestBackend(t, scope{Repos: []string{"owner/small", "owner/big"}}, func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		switch r.URL.Path {
		case "/api/v1/repos/owner/small/issues":
			w.Header().Set("X-Total-Count", "10")
			var items []issueItem
			for n := 1; n <= 10; n++ {
				items = append(items, sampleItem(n, "owner/small"))
			}
			writeJSON(t, w, items)
		case "/api/v1/repos/owner/big/issues":
			if page > 2 {
				<-r.Context().Done()
				return
			}
			w.Header().Set("X-Total-Count", "100")
			var items []issueItem
			for n := (page-1)*serverMax + 1; n <= page*serverMax; n++ {
				items = append(items, sampleItem(n, "owner/big"))
			}
			writeJSON(t, w, items)
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	})
	b.workers = 1

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	issues, err := b.Search(ctx, core.Query{})

	var inc *core.IncompleteError
	if !errors.As(err, &inc) {
		t.Fatalf("err = %v, want *core.IncompleteError", err)
	}
	if len(issues) != 10+60 {
		t.Fatalf("got %d issues, want 70 (all 10 of small, the first 60 of big)", len(issues))
	}
	if inc.Total != 110 {
		t.Errorf("Total = %d, want 10+100", inc.Total)
	}
}
