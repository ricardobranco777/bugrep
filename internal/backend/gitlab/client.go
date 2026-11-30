// SPDX-License-Identifier: BSD-2-Clause

package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// client is a small wrapper around http.Client for the GitLab REST API
// (v4): it authenticates when a token is configured and turns non-2xx
// responses into readable errors.
type client struct {
	http    *http.Client
	baseURL string // e.g. "https://gitlab.com" or a self-hosted instance's URL
	token   string
}

func (c *client) newRequest(ctx context.Context, method, path string, query url.Values) (*http.Request, error) {
	u := c.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("PRIVATE-TOKEN", c.token)
	}
	return req, nil
}

// do executes req and decodes a successful JSON response into out (which
// may be nil to discard the body). Non-2xx responses are turned into an
// error describing what went wrong.
func (c *client) do(req *http.Request, out any) error {
	_, err := c.doHeader(req, out)
	return err
}

// doPage is do for list endpoints. It also returns the total number of
// matches from the X-Total header, or -1 when it is absent: GitLab omits it
// when more than 10,000 records match.
func (c *client) doPage(req *http.Request, out any) (int, error) {
	h, err := c.doHeader(req, out)
	if err != nil {
		return -1, err
	}
	total, convErr := strconv.Atoi(h.Get("X-Total"))
	if convErr != nil || total < 0 {
		return -1, nil
	}
	return total, nil
}

func (c *client) doHeader(req *http.Request, out any) (http.Header, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, fmt.Errorf("authentication failed (check the configured token)")
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("not found")
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("unexpected status %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	if out == nil {
		return resp.Header, nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	return resp.Header, nil
}
