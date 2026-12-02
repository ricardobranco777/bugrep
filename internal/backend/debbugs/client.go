// SPDX-License-Identifier: BSD-2-Clause
// SPDX-FileCopyrightText: 2026 Rafael Passos <rafael@rcpassos.me>
// SPDX-FileCopyrightText: 2026 Ricardo Branco

package debbugs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// maxSOAPBody bounds one SOAP XML response; get_status batches of
	// statusBatchSize bugs are a few hundred KB, so 8 MiB is ample while
	// keeping peak memory bounded with up to 16 concurrent workers + DOM.
	maxSOAPBody = 8 << 20
	// maxUDDBody bounds a single UDD JSON response across all maintained
	// packages.
	maxUDDBody = 64 << 20
)

// client talks to a Debbugs SOAP endpoint (cgi-bin/soap.cgi) and,
// optionally, to a Debian UDD bugs search endpoint.
type client struct {
	http    *http.Client
	soapURL string // e.g. "https://bugs.debian.org/cgi-bin/soap.cgi"
	uddURL  string // e.g. "https://udd.debian.org/bugs/"
}

// readBounded reads up to limit bytes from r and returns an explicit error
// when the stream exceeds limit, instead of silently truncating mid-XML/JSON.
func readBounded(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response body exceeds %d MiB limit", limit>>20)
	}
	return body, nil
}

// call POSTs one SOAP request and returns the response body. A non-2xx
// status is reported as a SOAP Fault when the body is one (SOAP 1.1
// delivers faults with HTTP 500), and as the HTML error page's title
// otherwise, since the CGI front-end answers gateway timeouts with HTML.
func (c *client) call(ctx context.Context, method string, args []soapArg) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.soapURL, strings.NewReader(buildEnvelope(method, args)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "text/xml; charset=utf-8")
	req.Header.Set("SOAPAction", `"Debbugs/SOAP#`+method+`"`)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := readBounded(resp.Body, maxSOAPBody)
	if err != nil {
		return nil, fmt.Errorf("SOAP %s: %w", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		if fault := faultError(body); fault != nil {
			return nil, fmt.Errorf("SOAP %s: %w", method, fault)
		}
		return nil, fmt.Errorf("SOAP %s: %s: %s", method, resp.Status, htmlErrorMessage(body))
	}
	return body, nil
}

var htmlTitle = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

// htmlErrorMessage turns an HTML error page (e.g. a 503 gateway timeout)
// into one readable line.
func htmlErrorMessage(body []byte) string {
	text := strings.TrimSpace(string(body))
	if !strings.HasPrefix(text, "<") {
		if len(text) > 200 {
			cut := 200
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
			text = text[:cut] + "..."
		}
		return text
	}
	if m := htmlTitle.FindSubmatch(body); m != nil {
		if t := strings.TrimSpace(string(m[1])); t != "" {
			return t
		}
	}
	return "HTML error page"
}

// newestBugs returns the num newest bug IDs.
func (c *client) newestBugs(ctx context.Context, num int) ([]int, error) {
	body, err := c.call(ctx, "newest_bugs", []soapArg{argInt("amount", num)})
	if err != nil {
		return nil, err
	}
	return parseIntArrayResponse(body, "newest_bugs")
}

// getBugs returns the bug IDs matching all the given key/value pairs.
func (c *client) getBugs(ctx context.Context, pairs []soapKV) ([]int, error) {
	body, err := c.call(ctx, "get_bugs", getBugsArgs(pairs))
	if err != nil {
		return nil, err
	}
	return parseIntArrayResponse(body, "get_bugs")
}

// getStatus returns the status records of the given bug IDs, keyed by ID.
// IDs the tracker doesn't know are simply missing from the map.
func (c *client) getStatus(ctx context.Context, ids []int) (map[int]bugReport, error) {
	body, err := c.call(ctx, "get_status", []soapArg{argInts("arg0", ids)})
	if err != nil {
		return nil, err
	}
	return parseStatusResponse(body)
}

// getBugLog returns the messages of one bug's log, in log order.
func (c *client) getBugLog(ctx context.Context, id int) ([]bugLogMessage, error) {
	body, err := c.call(ctx, "get_bug_log", []soapArg{argInt("bugnumber", id)})
	if err != nil {
		return nil, err
	}
	return parseBugLogResponse(body)
}

// uddBug is one entry of the UDD bugs search JSON response.
type uddBug struct {
	ID int `json:"id"`
}

// uddCheck verifies connectivity to the UDD bugs endpoint and its JSON
// schema without transferring the user's full maintained-package bug list.
func (c *client) uddCheck(ctx context.Context) error {
	_, err := c.uddBugs(ctx, "", false)
	return err
}

// uddBugs queries the Ultimate Debian Database bugs search for bugs in
// packages where email is Maintainer or Uploader (the DMD view), returning
// their bug IDs. Sponsored/NMU uploads are excluded when ignoreSponsor is
// set (bugwarrior's default).
func (c *client) uddBugs(ctx context.Context, email string, ignoreSponsor bool) ([]int, error) {
	u, err := url.Parse(c.uddURL)
	if err != nil {
		return nil, fmt.Errorf("invalid udd_url %q: %w", c.uddURL, err)
	}
	q := u.Query()
	q.Set("format", "json")
	q.Set("dmd", "1")
	q.Set("email1", email)
	if ignoreSponsor {
		q.Set("nosponsor1", "on")
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := readBounded(resp.Body, maxUDDBody)
	if err != nil {
		return nil, fmt.Errorf("UDD query: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("UDD query: %s: %s", resp.Status, htmlErrorMessage(body))
	}
	var bugs []uddBug
	if err := json.Unmarshal(body, &bugs); err != nil {
		return nil, fmt.Errorf("decoding UDD response: %w", err)
	}
	ids := make([]int, 0, len(bugs))
	for _, b := range bugs {
		ids = append(ids, b.ID)
	}
	return ids, nil
}
