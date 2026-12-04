// SPDX-License-Identifier: BSD-2-Clause
// SPDX-FileCopyrightText: 2026 Rafael Passos <rafael@rcpassos.me>
// SPDX-FileCopyrightText: 2026 Ricardo Branco

package debbugs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ricardobranco777/bugrep/internal/backend"
	"github.com/ricardobranco777/bugrep/internal/config"
	"github.com/ricardobranco777/bugrep/internal/core"
	"github.com/ricardobranco777/bugrep/internal/httpx"
)

// soapResponse wraps a payload in a SOAP envelope for method.
func soapResponse(method, payload string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>` +
		`<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:soapenc="http://schemas.xmlsoap.org/soap/encoding/" xmlns:xsi="http://www.w3.org/1999/XMLSchema-instance" xmlns:xsd="http://www.w3.org/2001/XMLSchema">` +
		`<soap:Body><` + method + `Response xmlns="Debbugs/SOAP">` + payload +
		`</` + method + `Response></soap:Body></soap:Envelope>`
}

// intArrayPayload serializes bug IDs as a soapenc:Array.
func intArrayPayload(ids []int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, `<soapenc:Array soapenc:arrayType="xsd:int[%d]" xsi:type="soapenc:Array">`, len(ids))
	for _, id := range ids {
		fmt.Fprintf(&sb, `<item xsi:type="xsd:int">%d</item>`, id)
	}
	sb.WriteString(`</soapenc:Array>`)
	return sb.String()
}

// statusPayload serializes status records as a gensym-wrapped key/value hash.
func statusPayload(reports map[int]string) string {
	var sb strings.Builder
	sb.WriteString(`<s-gensym3>`)
	for id, value := range reports {
		fmt.Fprintf(&sb, `<item><key>%d</key><value><bug_num>%d</bug_num>%s</value></item>`, id, id, value)
	}
	sb.WriteString(`</s-gensym3>`)
	return sb.String()
}

// newTestServer starts an httptest.Server dispatching SOAP calls by method
// name to handler.
func newTestServer(t *testing.T, handler func(method, body string, w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		body := string(data)
		var method string
		for _, m := range []string{"get_bugs", "newest_bugs", "get_status", "get_bug_log"} {
			if strings.Contains(body, "<"+m+" ") {
				method = m
				break
			}
		}
		handler(method, body, w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// writeResponse writes body to an httptest ResponseWriter and fails the
// test if the write errors.
func writeResponse(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := io.WriteString(w, body); err != nil {
		t.Error(err)
	}
}

func newTestBackend(srv *httptest.Server) *Backend {
	return &Backend{
		name:    "bts-test",
		typ:     "debbugs",
		client:  &client{http: srv.Client(), soapURL: srv.URL + "/cgi-bin/soap.cgi", uddURL: srv.URL + "/bugs/"},
		webURL:  srv.URL,
		workers: 4,
	}
}

func TestSearchStructured(t *testing.T) {
	srv := newTestServer(t, func(method, body string, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		if got := r.Header.Get("SOAPAction"); got != `"Debbugs/SOAP#`+method+`"` {
			t.Errorf("SOAPAction: got %q, want quoted Debbugs/SOAP#%s", got, method)
		}
		switch method {
		case "get_bugs":
			if !strings.Contains(body, `<arg0 xsi:type="xsd:string">archive</arg0>`) {
				t.Errorf("get_bugs request missing archive:\n%s", body)
			}
			if strings.Contains(body, ">status<") {
				t.Errorf("get_bugs request should not send status (forces flatfile scan):\n%s", body)
			}
			if strings.Contains(body, ">package</arg2>") {
				writeResponse(t, w, soapResponse("get_bugs", intArrayPayload([]int{101, 102})))
				return
			}
			writeResponse(t, w, soapResponse("get_bugs", intArrayPayload(nil)))
		case "get_status":
			writeResponse(t, w, soapResponse("get_status", statusPayload(map[int]string{
				101: `<subject>apt eats memory</subject><severity>serious</severity><package>apt</package>` +
					`<pending>pending</pending><originator>user@example.org</originator><tags>patch</tags>` +
					`<date>1700000000</date><last_modified>1700000100</last_modified>`,
				102: `<subject>apt: wishlist item</subject><severity>wishlist</severity><package>apt</package>` +
					`<pending>done</pending><done>closer@example.org</done>` +
					`<date>1700000000</date><last_modified>1700000100</last_modified>`,
			})))
		default:
			t.Errorf("unexpected SOAP method %q", method)
		}
	})

	b := newTestBackend(srv)
	b.packages = []string{"apt"}
	issues, err := b.Search(context.Background(), core.Query{State: core.StateOpen})
	if err != nil {
		t.Fatal(err)
	}
	// Bug 102 is done and must be filtered out of an open search.
	if len(issues) != 1 {
		t.Fatalf("expected 1 issue, got %d: %+v", len(issues), issues)
	}
	got := issues[0]
	if got.Key != "101" || got.Title != "apt eats memory" || got.State != core.StateOpen {
		t.Errorf("issue: %+v", got)
	}
	if got.Type != "debbugs" || got.Tracker != "bts-test" || got.Ref() != "bts-test#101" {
		t.Errorf("issue identity: %+v", got)
	}
	if got.Severity != "serious" || got.Priority != "" {
		t.Errorf("severity/priority: %+v", got)
	}
	if got.Reporter != "user@example.org" || got.Project != "apt" {
		t.Errorf("reporter/project: %+v", got)
	}
	if len(got.Labels) != 1 || got.Labels[0] != "patch" {
		t.Errorf("labels: %v", got.Labels)
	}
	wantURL := srv.URL + "/cgi-bin/bugreport.cgi?bug=101"
	if got.URL != wantURL {
		t.Errorf("url: %q, want %q", got.URL, wantURL)
	}
	if got.Created.Unix() != 1700000000 || got.Updated.Unix() != 1700000100 {
		t.Errorf("timestamps: %v %v", got.Created, got.Updated)
	}
}

func TestSearchUnfilteredFallback(t *testing.T) {
	now := time.Now()
	srv := newTestServer(t, func(method, body string, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		switch method {
		case "newest_bugs":
			if !strings.Contains(body, `<amount xsi:type="xsd:int">500</amount>`) {
				t.Errorf("newest_bugs amount:\n%s", body)
			}
			writeResponse(t, w, soapResponse("newest_bugs", intArrayPayload([]int{201, 202})))
		case "get_status":
			writeResponse(t, w, soapResponse("get_status", statusPayload(map[int]string{
				201: fmt.Sprintf(`<subject>fresh bug</subject><pending>pending</pending><package>apt</package><date>%d</date><last_modified>%d</last_modified>`, now.Unix(), now.Unix()),
				202: fmt.Sprintf(`<subject>stale bug</subject><pending>pending</pending><package>apt</package><date>%d</date><last_modified>%d</last_modified>`, now.Add(-90*24*time.Hour).Unix(), now.Add(-60*24*time.Hour).Unix()),
			})))
		default:
			t.Errorf("unexpected SOAP method %q", method)
		}
	})

	b := newTestBackend(srv)
	issues, err := b.Search(context.Background(), core.Query{State: core.StateOpen})
	if err != nil {
		t.Fatal(err)
	}
	// The implicit 30-day cutoff drops the stale bug.
	if len(issues) != 1 || issues[0].Key != "201" {
		t.Fatalf("issues: %+v", issues)
	}
}

func TestSearchUnfilteredRespectsSince(t *testing.T) {
	old := time.Now().Add(-60 * 24 * time.Hour)
	srv := newTestServer(t, func(method, _ string, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		switch method {
		case "newest_bugs":
			writeResponse(t, w, soapResponse("newest_bugs", intArrayPayload([]int{201})))
		case "get_status":
			writeResponse(t, w, soapResponse("get_status", statusPayload(map[int]string{
				201: fmt.Sprintf(`<subject>old but wanted</subject><pending>pending</pending><package>apt</package><date>%d</date><last_modified>%d</last_modified>`, old.Unix(), old.Unix()),
			})))
		}
	})

	b := newTestBackend(srv)
	// An explicit --since replaces the implicit 30-day window.
	issues, err := b.Search(context.Background(), core.Query{State: core.StateOpen, UpdatedSince: time.Now().Add(-90 * 24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 {
		t.Fatalf("issues: %+v", issues)
	}
}

func TestSearchUDD(t *testing.T) {
	var sponsorChecked atomic.Bool
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/bugs/", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("format") != "json" || q.Get("dmd") != "1" || q.Get("email1") != "me@debian.org" {
			t.Errorf("UDD query: %s", r.URL.RawQuery)
		}
		if q.Get("nosponsor1") == "on" {
			sponsorChecked.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		writeResponse(t, w, `[{"id": 301}]`)
	})
	mux.HandleFunc("/cgi-bin/soap.cgi", func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		body := string(data)
		w.Header().Set("Content-Type", "text/xml")
		switch {
		case strings.Contains(body, "<get_bugs"):
			if strings.Contains(body, ">owner<") {
				writeResponse(t, w, soapResponse("get_bugs", intArrayPayload([]int{302})))
			} else {
				writeResponse(t, w, soapResponse("get_bugs", intArrayPayload(nil)))
			}
		case strings.Contains(body, "<get_status"):
			writeResponse(t, w, soapResponse("get_status", statusPayload(map[int]string{
				301: `<subject>udd-found bug</subject><pending>pending</pending><package>mypkg</package><date>1700000000</date><last_modified>1700000200</last_modified>`,
				302: `<subject>owned bug outside udd</subject><pending>pending</pending><package>otherpkg</package><owner>me@debian.org</owner><date>1700000000</date><last_modified>1700000100</last_modified>`,
			})))
		default:
			t.Errorf("unexpected SOAP call: %s", body)
		}
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	b := newTestBackend(srv)
	b.user = "me@debian.org"
	b.udd = true
	b.uddIgnoreSponsor = true

	issues, err := b.Search(context.Background(), core.Query{State: core.StateAll})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 2 || issues[0].Key != "302" || issues[1].Key != "301" {
		t.Fatalf("issues: %+v", issues)
	}
	if !sponsorChecked.Load() {
		t.Error("nosponsor1=on not sent with udd_ignore_sponsor = true")
	}

	// With sponsorship allowed, the parameter is omitted.
	sponsorChecked.Store(false)
	b.uddIgnoreSponsor = false
	if _, err := b.Search(context.Background(), core.Query{State: core.StateAll}); err != nil {
		t.Fatal(err)
	}
	if sponsorChecked.Load() {
		t.Error("nosponsor1 sent despite udd_ignore_sponsor = false")
	}
}

func TestSearchMeResolution(t *testing.T) {
	b := newTestBackend(newTestServer(t, func(method, body string, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		if method == "get_bugs" {
			if !strings.Contains(body, ">owner</arg2>") && !strings.Contains(body, ">maint</arg2>") {
				t.Errorf("expected owner/maint fan-out:\n%s", body)
			}
			if !strings.Contains(body, ">me@debian.org</") {
				t.Errorf(`"me" not resolved to configured user:\n%s`, body)
			}
			writeResponse(t, w, soapResponse("get_bugs", intArrayPayload(nil)))
		}
	}))
	b.user = "me@debian.org"
	if _, err := b.Search(context.Background(), core.Query{State: core.StateOpen, Assignee: "me"}); err != nil {
		t.Fatal(err)
	}

	b.user = ""
	if _, err := b.Search(context.Background(), core.Query{State: core.StateOpen, Assignee: "me"}); err == nil ||
		!strings.Contains(err.Error(), `no anonymous "me"`) {
		t.Fatalf("expected anonymous-me error, got %v", err)
	}
}

func TestSearchBatching(t *testing.T) {
	const total = statusBatchSize + 50
	ids := make([]int, 0, total)
	for i := 1; i <= total; i++ {
		ids = append(ids, i)
	}
	itemRE := regexp.MustCompile(`<item xsi:type="xsd:int">(\d+)</item>`)

	var statusCalls atomic.Int32
	srv := newTestServer(t, func(method, body string, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		switch method {
		case "get_bugs":
			writeResponse(t, w, soapResponse("get_bugs", intArrayPayload(ids)))
		case "get_status":
			statusCalls.Add(1)
			reports := map[int]string{}
			for _, m := range itemRE.FindAllStringSubmatch(body, -1) {
				var id int
				if _, err := fmt.Sscanf(m[1], "%d", &id); err != nil {
					t.Fatal(err)
				}
				reports[id] = fmt.Sprintf(`<subject>bug %d</subject><pending>pending</pending><package>apt</package>`, id)
			}
			writeResponse(t, w, soapResponse("get_status", statusPayload(reports)))
		}
	})

	b := newTestBackend(srv)
	issues, err := b.Search(context.Background(), core.Query{State: core.StateOpen, Reporter: "sub@example.org"})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != total {
		t.Fatalf("expected %d issues, got %d", total, len(issues))
	}
	if statusCalls.Load() != 2 {
		t.Errorf("expected 2 get_status batches, got %d", statusCalls.Load())
	}
	// Newest (highest) IDs come first.
	if issues[0].Key != fmt.Sprint(total) {
		t.Errorf("first issue: %s, want %d", issues[0].Key, total)
	}
}

func TestSearchTimeoutPartial(t *testing.T) {
	ids := make([]int, 0, statusBatchSize+1)
	for i := 1; i <= statusBatchSize+1; i++ {
		ids = append(ids, i)
	}
	var calls atomic.Int32
	srv := newTestServer(t, func(method, _ string, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		switch method {
		case "get_bugs":
			writeResponse(t, w, soapResponse("get_bugs", intArrayPayload(ids)))
		case "get_status":
			if calls.Add(1) > 1 {
				<-r.Context().Done() // block until the request is canceled
				return
			}
			writeResponse(t, w, soapResponse("get_status", statusPayload(map[int]string{
				statusBatchSize + 1: `<subject>kept</subject><pending>pending</pending><package>apt</package>`,
			})))
		}
	})

	// One worker: the first batch (the newest 200 bugs) succeeds, the
	// second stalls until the context deadline.
	b := newTestBackend(srv)
	b.workers = 1
	b.client.http = srv.Client()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	issues, err := b.Search(ctx, core.Query{State: core.StateOpen, Reporter: "sub@example.org"})
	if err == nil {
		t.Fatal("expected an incomplete error")
	}
	var inc *core.IncompleteError
	if !errors.As(err, &inc) {
		t.Fatalf("expected *core.IncompleteError, got %v", err)
	}
	if len(issues) == 0 || issues[0].Title != "kept" {
		t.Errorf("partial issues: %+v", issues)
	}
}

func TestSearchTimeoutNoGap(t *testing.T) {
	ids := make([]int, 0, statusBatchSize+1)
	for i := 1; i <= statusBatchSize+1; i++ {
		ids = append(ids, i)
	}
	var calls atomic.Int32
	srv := newTestServer(t, func(method, _ string, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		switch method {
		case "get_bugs":
			writeResponse(t, w, soapResponse("get_bugs", intArrayPayload(ids)))
		case "get_status":
			// First batch (newest 200) stalls; second batch finishes fast.
			if calls.Add(1) == 1 {
				<-r.Context().Done()
				return
			}
			writeResponse(t, w, soapResponse("get_status", statusPayload(map[int]string{
				1: `<subject>older batch</subject><pending>pending</pending><package>apt</package>`,
			})))
		}
	})

	b := newTestBackend(srv)
	b.workers = 2
	b.client.http = srv.Client()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	issues, err := b.Search(ctx, core.Query{State: core.StateOpen, Reporter: "sub@example.org"})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	// Batch 0 timed out, so batch 1 must not be returned with a gap at the top.
	if len(issues) != 0 {
		t.Errorf("expected no gap-skipping issues, got %+v", issues)
	}
}

func TestSearchDiscoveryTimeoutIncomplete(t *testing.T) {
	srv := newTestServer(t, func(method, body string, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		switch method {
		case "get_bugs":
			if strings.Contains(body, ">owner<") {
				writeResponse(t, w, soapResponse("get_bugs", intArrayPayload([]int{101})))
				return
			}
			// maint stalls until deadline
			<-r.Context().Done()
		case "get_status":
			<-r.Context().Done()
		}
	})

	b := newTestBackend(srv)
	b.user = "me@debian.org"
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := b.Search(ctx, core.Query{State: core.StateOpen})
	var inc *core.IncompleteError
	if !errors.As(err, &inc) {
		t.Fatalf("expected *core.IncompleteError on partial discovery timeout, got %v", err)
	}
}

func TestSearchPartialDiscoveryNonTimeoutWarnsOnce(t *testing.T) {
	srv := newTestServer(t, func(method, body string, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		switch method {
		case "get_bugs":
			if strings.Contains(body, ">owner<") {
				writeResponse(t, w, soapResponse("get_bugs", intArrayPayload([]int{101})))
				return
			}
			// Non-timeout failure on maint query (400 avoids retry backoff).
			w.WriteHeader(http.StatusBadRequest)
			writeResponse(t, w, `bad request`)
		case "get_status":
			writeResponse(t, w, soapResponse("get_status", statusPayload(map[int]string{
				101: `<subject>owned bug</subject><pending>pending</pending><package>apt</package>`,
			})))
		}
	})

	b := newTestBackend(srv)
	b.user = "me@debian.org"
	// Non-timeout partial discovery warns once to stderr and returns
	// surviving results without wrapping in IncompleteError (which would
	// print a second warning and exit 2 without a deadline hit).
	issues, err := b.Search(context.Background(), core.Query{State: core.StateOpen})
	if err != nil {
		t.Fatalf("expected nil error for non-timeout partial discovery, got %v", err)
	}
	if len(issues) != 1 || issues[0].Key != "101" {
		t.Fatalf("expected surviving discovery results, got %+v", issues)
	}
}

func TestCollectIDsRespectsConcurrency(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	srv := newTestServer(t, func(method, _ string, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		switch method {
		case "get_bugs":
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			inFlight.Add(-1)
			writeResponse(t, w, soapResponse("get_bugs", intArrayPayload([]int{1})))
		case "get_status":
			writeResponse(t, w, soapResponse("get_status", statusPayload(map[int]string{
				1: `<subject>s</subject><pending>pending</pending><package>apt</package>`,
			})))
		}
	})

	b := newTestBackend(srv)
	b.workers = 1
	// Project + Assignee fans out to 6 discovery queries; workers=1 must serialize them.
	if _, err := b.Search(context.Background(), core.Query{State: core.StateOpen, Project: "apt", Assignee: "dev@debian.org"}); err != nil {
		t.Fatal(err)
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("expected max 1 in-flight discovery call with concurrency=1, got %d", got)
	}
}

func TestHydratePreservesRealErrorOverCanceled(t *testing.T) {
	ids := make([]int, 0, statusBatchSize+1)
	for i := 1; i <= statusBatchSize+1; i++ {
		ids = append(ids, i)
	}
	startedBatch0 := make(chan struct{})
	srv := newTestServer(t, func(method, body string, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		switch method {
		case "get_bugs":
			writeResponse(t, w, soapResponse("get_bugs", intArrayPayload(ids)))
		case "get_status":
			// Batch 0 contains the highest ID (statusBatchSize+1); block it
			// until batch 1 triggers a real SOAP fault and cancels hctx.
			if strings.Contains(body, fmt.Sprintf(">%d</item>", statusBatchSize+1)) {
				close(startedBatch0)
				<-r.Context().Done()
				return
			}
			<-startedBatch0
			w.WriteHeader(http.StatusBadRequest)
			writeResponse(t, w, `<?xml version="1.0"?><soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/"><soap:Body><soap:Fault><faultcode>Server</faultcode><faultstring>boom</faultstring></soap:Fault></soap:Body></soap:Envelope>`)
		}
	})

	b := newTestBackend(srv)
	b.workers = 2
	_, err := b.Search(context.Background(), core.Query{State: core.StateOpen, Reporter: "sub@example.org"})
	if err == nil || !strings.Contains(err.Error(), "boom") || errors.Is(err, context.Canceled) {
		t.Fatalf("expected real SOAP fault 'boom', got %v", err)
	}
}

func TestReadBoundedRejectsOversized(t *testing.T) {
	_, err := readBounded(strings.NewReader("123456"), 5)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected size limit error, got %v", err)
	}
	got, err := readBounded(strings.NewReader("12345"), 5)
	if err != nil || string(got) != "12345" {
		t.Fatalf("got %q, err %v", got, err)
	}
}

func TestSearchRawKeepsClosedByDefault(t *testing.T) {
	srv := newTestServer(t, func(method, _ string, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		switch method {
		case "get_bugs":
			writeResponse(t, w, soapResponse("get_bugs", intArrayPayload([]int{500})))
		case "get_status":
			writeResponse(t, w, soapResponse("get_status", statusPayload(map[int]string{
				500: `<subject>archived closed bug</subject><pending>done</pending><done>dev@debian.org</done><package>apt</package>`,
			})))
		}
	})

	b := newTestBackend(srv)
	issues, err := b.Search(context.Background(), core.Query{State: core.StateOpen, Raw: "bugs=500&archive=both"})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 || issues[0].Key != "500" || issues[0].State != core.StateClosed {
		t.Fatalf("expected closed bug from --raw query, got %+v", issues)
	}
}

func TestGetWithComments(t *testing.T) {
	srv := newTestServer(t, func(method, _ string, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		switch method {
		case "get_status":
			writeResponse(t, w, soapResponse("get_status", statusPayload(map[int]string{
				42: `<subject>the bug</subject><severity>normal</severity><package>apt</package><pending>pending</pending>`,
			})))
		case "get_bug_log":
			writeResponse(t, w, soapResponse("get_bug_log",
				`<soapenc:Array soapenc:arrayType="xsd:ur-type[2]" xsi:type="soapenc:Array">`+
					`<item><header>From: reporter@example.org&#10;Date: Mon, 02 Jan 2006 15:04:05 +0000</header><body>original report</body><msg_num>1</msg_num></item>`+
					`<item><header>From: =?UTF-8?q?J=C3=BCrgen?= &lt;jm@example.org&gt;&#10;Date: Tue, 03 Jan 2006 10:00:00 +0000</header><body>a comment</body><msg_num>2</msg_num></item>`+
					`</soapenc:Array>`))
		}
	})

	b := newTestBackend(srv)

	issue, err := b.Get(context.Background(), "42", false)
	if err != nil {
		t.Fatal(err)
	}
	if issue.Body != "original report" {
		t.Errorf("body: %q", issue.Body)
	}
	if len(issue.Comments) != 0 {
		t.Errorf("comments without --comments: %+v", issue.Comments)
	}

	issue, err = b.Get(context.Background(), "42", true)
	if err != nil {
		t.Fatal(err)
	}
	if issue.Body != "original report" {
		t.Errorf("body: %q", issue.Body)
	}
	if len(issue.Comments) != 1 {
		t.Fatalf("comments: %+v", issue.Comments)
	}
	c := issue.Comments[0]
	if c.Body != "a comment" || c.Author != "Jürgen <jm@example.org>" {
		t.Errorf("comment: %+v", c)
	}
	if c.Created.Year() != 2006 || c.Created.Day() != 3 {
		t.Errorf("comment date: %v", c.Created)
	}
}

func TestGetNotFound(t *testing.T) {
	srv := newTestServer(t, func(method, _ string, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		if method == "get_status" {
			writeResponse(t, w, soapResponse("get_status", `<s-gensym3/>`))
		}
	})
	b := newTestBackend(srv)
	if _, err := b.Get(context.Background(), "999", false); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not-found error, got %v", err)
	}
	if _, err := b.Get(context.Background(), "abc", false); err == nil || !strings.Contains(err.Error(), "invalid debbugs bug number") {
		t.Fatalf("expected invalid-key error, got %v", err)
	}
}

func TestCheck(t *testing.T) {
	srv := newTestServer(t, func(method, _ string, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		writeResponse(t, w, soapResponse("newest_bugs", intArrayPayload([]int{1})))
	})
	b := newTestBackend(srv)
	if err := b.Check(context.Background()); err != nil {
		t.Fatal(err)
	}

	// A SOAP fault (delivered with HTTP 500, per SOAP 1.1) is reported
	// immediately without retryTransport burning 5xx retries on it.
	var faultHits atomic.Int32
	faultSrv := newTestServer(t, func(_ string, _ string, w http.ResponseWriter, _ *http.Request) {
		faultHits.Add(1)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		writeResponse(t, w, `<?xml version="1.0"?><soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/"><soap:Body><soap:Fault><faultcode>Server</faultcode><faultstring>broken</faultstring></soap:Fault></soap:Body></soap:Envelope>`)
	})
	faultBackend := newTestBackend(faultSrv)
	faultBackend.client.http = httpx.NewClient(httpx.Options{MaxRetries: 3, Timeout: 5 * time.Second})
	if err := faultBackend.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Fatalf("expected fault error, got %v", err)
	}
	if got := faultHits.Load(); got != 1 {
		t.Errorf("SOAP 500 Fault should not be retried: got %d requests, want 1", got)
	}

	// Transient non-Fault 503 HTML errors ARE still retried by retryTransport.
	var htmlHits atomic.Int32
	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		htmlHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		writeResponse(t, w, `<html><head><title>503 Service Unavailable</title></head></html>`)
	}))
	t.Cleanup(htmlSrv.Close)
	htmlBackend := newTestBackend(htmlSrv)
	htmlBackend.client.http = httpx.NewClient(httpx.Options{MaxRetries: 1, Timeout: 5 * time.Second})
	if err := htmlBackend.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "503 Service Unavailable") {
		t.Fatalf("expected HTML error, got %v", err)
	}
	if got := htmlHits.Load(); got != 2 {
		t.Errorf("transient 503 should be retried once: got %d requests, want 2", got)
	}
}

func TestCheckUDD(t *testing.T) {
	var uddHit atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/bugs/", func(w http.ResponseWriter, r *http.Request) {
		uddHit.Store(true)
		// Check uses a lightweight probe (empty email1) rather than
		// downloading the user's entire maintained-package bug list.
		if got := r.URL.Query().Get("email1"); got != "" {
			t.Errorf("expected empty email1 probe in Check, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		writeResponse(t, w, `[]`)
	})
	mux.HandleFunc("/cgi-bin/soap.cgi", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		writeResponse(t, w, soapResponse("newest_bugs", intArrayPayload([]int{1})))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	b := newTestBackend(srv)
	b.udd = true
	b.user = "me@debian.org"
	if err := b.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !uddHit.Load() {
		t.Error("Check did not verify the UDD endpoint")
	}
}

func TestRegistry(t *testing.T) {
	for _, typ := range []string{"debbugs", "bts"} {
		b, err := backend.New(context.Background(), "debian", config.TrackerConfig{
			Type: typ,
			URL:  "https://bugs.debian.org",
		}, httpx.DefaultOptions())
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if b.Type() != typ {
			t.Errorf("Type(): got %q, want %q", b.Type(), typ)
		}
		if b.Name() != "debian" {
			t.Errorf("Name(): got %q", b.Name())
		}
	}
}

func TestNewURLNormalization(t *testing.T) {
	for _, tc := range []struct{ url, wantWeb, wantSOAP string }{
		{"https://bugs.debian.org", "https://bugs.debian.org", "https://bugs.debian.org/cgi-bin/soap.cgi"},
		{"https://bugs.debian.org/", "https://bugs.debian.org", "https://bugs.debian.org/cgi-bin/soap.cgi"},
		{"https://bugs.debian.org/cgi-bin/soap.cgi", "https://bugs.debian.org", "https://bugs.debian.org/cgi-bin/soap.cgi"},
		{"https://debbugs.gnu.org/soap.cgi", "https://debbugs.gnu.org", "https://debbugs.gnu.org/soap.cgi"},
	} {
		b, err := New(context.Background(), "x", config.TrackerConfig{Type: "debbugs", URL: tc.url}, httpx.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		db := b.(*Backend)
		if db.webURL != tc.wantWeb || db.client.soapURL != tc.wantSOAP {
			t.Errorf("%s: got web=%q soap=%q", tc.url, db.webURL, db.client.soapURL)
		}
	}
}
