// SPDX-License-Identifier: BSD-2-Clause

package jira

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

func newTestBackend(t *testing.T, flavor string, handler http.HandlerFunc) *Backend {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	apiBase := "/rest/api/2"
	if flavor == "cloud" {
		apiBase = "/rest/api/3"
	}
	return &Backend{
		name:    "jira-test",
		flavor:  flavor,
		apiBase: apiBase,
		client:  &client{http: srv.Client(), baseURL: srv.URL, authHeader: "Bearer test-token"},
	}
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Fatal(err)
	}
}

func rawIssue(key, summary string) map[string]any {
	return map[string]any{
		"key": key,
		"fields": map[string]any{
			"summary":     summary,
			"status":      map[string]any{"name": "Open", "statusCategory": map[string]any{"key": "new"}},
			"assignee":    map[string]any{"displayName": "Bob"},
			"reporter":    map[string]any{"displayName": "Alice"},
			"labels":      []string{"bug"},
			"project":     map[string]any{"key": "PROJ"},
			"created":     "2026-01-01T00:00:00.000+0000",
			"updated":     "2026-02-01T00:00:00.000+0000",
			"priority":    map[string]any{"name": "High"},
			"description": "Plain text body",
		},
	}
}

func TestSearchCloudPagination(t *testing.T) {
	var requests int
	b := newTestBackend(t, "cloud", func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/rest/api/3/search/jql" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)

		if _, hasToken := body["nextPageToken"]; !hasToken {
			writeJSON(t, w, map[string]any{
				"issues":        []any{rawIssue("PROJ-1", "First")},
				"isLast":        false,
				"nextPageToken": "page2",
			})
		} else {
			writeJSON(t, w, map[string]any{
				"issues": []any{rawIssue("PROJ-2", "Second")},
				"isLast": true,
			})
		}
	})

	issues, err := b.Search(t.Context(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if requests != 2 {
		t.Fatalf("expected 2 requests (paginated via nextPageToken), got %d", requests)
	}
	if len(issues) != 2 {
		t.Fatalf("expected 2 issues, got %d", len(issues))
	}
	if issues[0].Ref() != "jira-test#PROJ-1" {
		t.Errorf("unexpected ref: %s", issues[0].Ref())
	}
	if issues[0].URL != b.client.baseURL+"/browse/PROJ-1" {
		t.Errorf("unexpected URL: %s", issues[0].URL)
	}
}

func TestSearchServerPagination(t *testing.T) {
	var requests int
	b := newTestBackend(t, "server", func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/rest/api/2/search" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		startAt := int(body["startAt"].(float64))

		if startAt == 0 {
			writeJSON(t, w, map[string]any{
				"total":  2,
				"issues": []any{rawIssue("PROJ-1", "First")},
			})
		} else {
			writeJSON(t, w, map[string]any{
				"total":  2,
				"issues": []any{rawIssue("PROJ-2", "Second")},
			})
		}
	})

	issues, err := b.Search(t.Context(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if requests != 2 {
		t.Fatalf("expected 2 requests (paginated via startAt/total), got %d", requests)
	}
	if len(issues) != 2 {
		t.Fatalf("expected 2 issues, got %d", len(issues))
	}
}

func TestSearchConvertsFields(t *testing.T) {
	b := newTestBackend(t, "server", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{
			"total":  1,
			"issues": []any{rawIssue("PROJ-1", "Something broke")},
		})
	})
	issues, err := b.Search(t.Context(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	got := issues[0]
	if got.Title != "Something broke" || got.Assignee != "Bob" || got.Reporter != "Alice" {
		t.Errorf("unexpected conversion: %+v", got)
	}
	if got.State != core.StateOpen {
		t.Errorf("expected open state (statusCategory=new), got %q", got.State)
	}
	if got.Priority != "High" {
		t.Errorf("unexpected priority: %q", got.Priority)
	}
}

func TestSearchDoneStatusCategoryIsClosed(t *testing.T) {
	b := newTestBackend(t, "server", func(w http.ResponseWriter, r *http.Request) {
		issue := rawIssue("PROJ-1", "Fixed")
		issue["fields"].(map[string]any)["status"] = map[string]any{"name": "Closed", "statusCategory": map[string]any{"key": "done"}}
		writeJSON(t, w, map[string]any{"total": 1, "issues": []any{issue}})
	})
	issues, err := b.Search(t.Context(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if issues[0].State != core.StateClosed {
		t.Errorf("expected closed state, got %q", issues[0].State)
	}
}

func TestGetWithADFDescription(t *testing.T) {
	b := newTestBackend(t, "cloud", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/api/3/issue/PROJ-1":
			issue := rawIssue("PROJ-1", "Something broke")
			issue["fields"].(map[string]any)["description"] = map[string]any{
				"type": "doc",
				"content": []any{
					map[string]any{"type": "paragraph", "content": []any{
						map[string]any{"type": "text", "text": "It's broken."},
					}},
				},
			}
			writeJSON(t, w, issue)
		case "/rest/api/3/issue/PROJ-1/comment":
			writeJSON(t, w, map[string]any{
				"total": 1,
				"comments": []any{
					map[string]any{"author": map[string]any{"displayName": "Bob"}, "body": "Confirmed.", "created": "2026-01-02T00:00:00.000+0000"},
				},
			})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	})

	issue, err := b.Get(t.Context(), "PROJ-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if issue.Body != "It's broken." {
		t.Errorf("expected ADF description converted to text, got %q", issue.Body)
	}
	if len(issue.Comments) != 1 || issue.Comments[0].Author != "Bob" || issue.Comments[0].Body != "Confirmed." {
		t.Errorf("unexpected comments: %+v", issue.Comments)
	}
}

func TestGetInvalidAuth(t *testing.T) {
	b := newTestBackend(t, "server", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	if _, err := b.Get(t.Context(), "PROJ-1", false); err == nil {
		t.Fatal("expected error for 401 response")
	}
}

func TestJiraErrorMessageSurfaced(t *testing.T) {
	b := newTestBackend(t, "server", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(t, w, map[string]any{"errorMessages": []string{"The value 'BOGUS' does not exist for the field 'project'."}})
	})
	_, err := b.Search(t.Context(), core.Query{Project: "BOGUS"})
	if err == nil || !strings.Contains(err.Error(), "does not exist for the field 'project'") {
		t.Fatalf("expected jira error message surfaced, got %v", err)
	}
}

func TestCheckAuthenticated(t *testing.T) {
	var gotPath string
	b := newTestBackend(t, "server", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("missing/incorrect Authorization header: %q", r.Header.Get("Authorization"))
		}
		writeJSON(t, w, map[string]string{"name": "alice"})
	})
	if err := b.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/rest/api/2/myself" {
		t.Errorf("expected /rest/api/2/myself, got %s", gotPath)
	}
}

func TestCheckUnauthenticatedUsesServerInfo(t *testing.T) {
	var gotPath string
	b := newTestBackend(t, "server", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		writeJSON(t, w, map[string]string{})
	})
	b.client.authHeader = ""
	if err := b.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/rest/api/2/serverInfo" {
		t.Errorf("expected /rest/api/2/serverInfo, got %s", gotPath)
	}
}

func TestBuildAuthHeader(t *testing.T) {
	cases := []struct {
		name    string
		flavor  string
		user    string
		token   string
		want    string
		wantErr bool
	}{
		{name: "no token means unauthenticated", flavor: "cloud", token: "", want: ""},
		{name: "cloud requires user", flavor: "cloud", token: "tok", wantErr: true},
		{name: "cloud basic auth", flavor: "cloud", user: "me@example.com", token: "tok", want: basicAuth("me@example.com", "tok")},
		{name: "server bearer PAT without user", flavor: "server", token: "tok", want: "Bearer tok"},
		{name: "server basic auth with user", flavor: "server", user: "alice", token: "tok", want: basicAuth("alice", "tok")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := buildAuthHeader(c.flavor, c.user, c.token)
			if c.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// cloudValidationBackend answers /search/jql with an empty list and
// /jql/parse with parse (or the given status when status != 0).
func cloudValidationBackend(t *testing.T, parse any, status int, parseCalls *int) *Backend {
	t.Helper()
	return newTestBackend(t, "cloud", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/api/3/search/jql":
			writeJSON(t, w, map[string]any{"issues": []any{}, "isLast": true})
		case "/rest/api/3/jql/parse":
			*parseCalls++
			if r.URL.Query().Get("validation") != "strict" {
				t.Errorf("expected validation=strict, got %q", r.URL.RawQuery)
			}
			var body struct {
				Queries []string `json:"queries"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.Queries) != 1 || body.Queries[0] != "foo = bar" {
				t.Errorf("unexpected parse body: %+v", body)
			}
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			writeJSON(t, w, parse)
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	})
}

func TestSearchCloudEmptyResultInvalidJQLIsAnError(t *testing.T) {
	var parseCalls int
	b := cloudValidationBackend(t, map[string]any{"queries": []any{map[string]any{
		"query":  "foo = bar",
		"errors": []string{"Field 'foo' does not exist or this field cannot be viewed by anonymous users."},
	}}}, 0, &parseCalls)

	_, err := b.Search(t.Context(), core.Query{Raw: "foo = bar"})
	if err == nil {
		t.Fatal("expected an error for invalid JQL, got an empty result")
	}
	if !strings.Contains(err.Error(), "Field 'foo' does not exist") {
		t.Errorf("error should carry Jira's message, got: %v", err)
	}
	if parseCalls != 1 {
		t.Errorf("expected 1 parse call, got %d", parseCalls)
	}
}

func TestSearchCloudEmptyResultValidJQLStaysEmpty(t *testing.T) {
	var parseCalls int
	b := cloudValidationBackend(t, map[string]any{"queries": []any{map[string]any{"query": "foo = bar"}}}, 0, &parseCalls)

	issues, err := b.Search(t.Context(), core.Query{Raw: "foo = bar"})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 0 {
		t.Fatalf("expected no issues, got %d", len(issues))
	}
}

func TestSearchCloudValidationFailureIsBestEffort(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError} {
		var parseCalls int
		b := cloudValidationBackend(t, nil, status, &parseCalls)
		issues, err := b.Search(t.Context(), core.Query{Raw: "foo = bar"})
		if err != nil {
			t.Errorf("status %d: a failing parse call must not fail the search, got %v", status, err)
		}
		if len(issues) != 0 {
			t.Errorf("status %d: expected no issues, got %d", status, len(issues))
		}
	}
}

func TestSearchCloudNonEmptyResultSkipsValidation(t *testing.T) {
	b := newTestBackend(t, "cloud", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/api/3/search/jql" {
			t.Fatalf("unexpected path %s: validation should only run for empty results", r.URL.Path)
		}
		writeJSON(t, w, map[string]any{"issues": []any{rawIssue("PROJ-1", "x")}, "isLast": true})
	})
	if _, err := b.Search(t.Context(), core.Query{Raw: "project = PROJ"}); err != nil {
		t.Fatal(err)
	}
}

func TestSearchCloudEmptyJQLIsNotValidated(t *testing.T) {
	b := newTestBackend(t, "cloud", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/api/3/search/jql" {
			t.Fatalf("unexpected path %s: an empty JQL has nothing to validate", r.URL.Path)
		}
		writeJSON(t, w, map[string]any{"issues": []any{}, "isLast": true})
	})
	if _, err := b.Search(t.Context(), core.Query{State: core.StateAll}); err != nil {
		t.Fatal(err)
	}
}

func TestSearchServerEmptyResultIsNotValidated(t *testing.T) {
	b := newTestBackend(t, "server", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/api/2/search" {
			t.Fatalf("unexpected path %s: Server/DC reports invalid JQL as a 400 itself", r.URL.Path)
		}
		writeJSON(t, w, map[string]any{"total": 0, "issues": []any{}})
	})
	if _, err := b.Search(t.Context(), core.Query{Raw: "foo = bar"}); err != nil {
		t.Fatal(err)
	}
}

// Jira may omit "total"; the search must then run until an empty page rather
// than stop after the first one.
func TestSearchServerWithoutTotal(t *testing.T) {
	var starts []int
	b := newTestBackend(t, "server", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		startAt := int(body["startAt"].(float64))
		starts = append(starts, startAt)
		var issues []any
		if startAt < 3 { // the server returns one issue per page
			issues = append(issues, rawIssue("PROJ-"+strconv.Itoa(startAt+1), "issue"))
		}
		writeJSON(t, w, map[string]any{"issues": issues})
	})

	issues, err := b.Search(t.Context(), core.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 3 {
		t.Fatalf("expected 3 issues, got %d", len(issues))
	}
	if !slices.Equal(starts, []int{0, 1, 2, 3}) {
		t.Fatalf("startAt sequence = %v, want [0 1 2 3]", starts)
	}
}

func TestGetCommentsWithoutTotal(t *testing.T) {
	b := newTestBackend(t, "server", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/comment"):
			startAt, _ := strconv.Atoi(r.URL.Query().Get("startAt"))
			var comments []any
			if startAt < 2 {
				comments = append(comments, map[string]any{"author": map[string]any{"displayName": "Bob"}, "body": "c" + strconv.Itoa(startAt), "created": "2026-01-02T00:00:00.000+0000"})
			}
			writeJSON(t, w, map[string]any{"comments": comments})
		default:
			writeJSON(t, w, rawIssue("PROJ-1", "x"))
		}
	})
	issue, err := b.Get(t.Context(), "PROJ-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(issue.Comments) != 2 {
		t.Fatalf("expected 2 comments, got %d", len(issue.Comments))
	}
}

func TestPageDone(t *testing.T) {
	cases := []struct {
		read, total int
		want        bool
	}{
		{0, 0, false}, {10, 0, false}, {5, 10, false}, {10, 10, true}, {11, 10, true},
	}
	for _, c := range cases {
		if got := pageDone(c.read, c.total); got != c.want {
			t.Errorf("pageDone(%d, %d) = %v, want %v", c.read, c.total, got, c.want)
		}
	}
}

// Server/Data Center reports total, so the pages after the first are
// fetched concurrently, with the server's (possibly capped) page size.
func TestSearchServerConcurrentPages(t *testing.T) {
	const serverMax, total = 50, 230 // jira.atlassian.com-style cap below our maxResults
	var mu sync.Mutex
	var starts []int
	var inFlight, maxInFlight atomic.Int32
	b := newTestBackend(t, "server", func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for m := maxInFlight.Load(); n > m && !maxInFlight.CompareAndSwap(m, n); m = maxInFlight.Load() {
		}
		time.Sleep(5 * time.Millisecond)

		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		startAt := int(body["startAt"].(float64))
		mu.Lock()
		starts = append(starts, startAt)
		mu.Unlock()
		var issues []any
		for i := startAt + 1; i <= min(startAt+serverMax, total); i++ {
			issues = append(issues, rawIssue("PROJ-"+strconv.Itoa(i), "issue"))
		}
		writeJSON(t, w, map[string]any{"startAt": startAt, "maxResults": serverMax, "total": total, "issues": issues})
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
		if want := "PROJ-" + strconv.Itoa(i+1); is.Key != want {
			t.Fatalf("issue %d is %s, want %s: the server's order was not kept", i, is.Key, want)
		}
	}
	slices.Sort(starts)
	if want := []int{0, 50, 100, 150, 200}; !slices.Equal(starts, want) {
		t.Errorf("startAt values = %v, want %v", starts, want)
	}
	if m := maxInFlight.Load(); m < 2 || m > 4 {
		t.Errorf("max concurrent requests = %d, want between 2 and 4", m)
	}
}

// Cloud pages are a token chain with no total: a timeout keeps the pages
// read so far, with an unknown total.
func TestSearchCloudTimeoutReturnsPartialResults(t *testing.T) {
	b := newTestBackend(t, "cloud", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, hasToken := body["nextPageToken"]; hasToken {
			<-r.Context().Done()
			return
		}
		writeJSON(t, w, map[string]any{"issues": []any{rawIssue("PROJ-1", "a"), rawIssue("PROJ-2", "b")}, "nextPageToken": "p2"})
	})

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	issues, err := b.Search(ctx, core.Query{Raw: "project = PROJ"})

	var inc *core.IncompleteError
	if !errors.As(err, &inc) {
		t.Fatalf("err = %v, want *core.IncompleteError", err)
	}
	if len(issues) != 2 || inc.Total != -1 {
		t.Fatalf("got %d issues, Total %d, want 2 and unknown", len(issues), inc.Total)
	}
}

func TestSearchServerTimeoutReturnsPartialResults(t *testing.T) {
	b := newTestBackend(t, "server", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		startAt := int(body["startAt"].(float64))
		if startAt >= 4 {
			<-r.Context().Done()
			return
		}
		writeJSON(t, w, map[string]any{"total": 10, "issues": []any{
			rawIssue("PROJ-"+strconv.Itoa(startAt+1), "a"), rawIssue("PROJ-"+strconv.Itoa(startAt+2), "b"),
		}})
	})
	b.workers = 1

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	issues, err := b.Search(ctx, core.Query{})

	var inc *core.IncompleteError
	if !errors.As(err, &inc) {
		t.Fatalf("err = %v, want *core.IncompleteError", err)
	}
	if len(issues) != 4 || inc.Total != 10 {
		t.Fatalf("got %d issues of %d, want 4 of 10", len(issues), inc.Total)
	}
}
