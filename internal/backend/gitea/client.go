// SPDX-License-Identifier: BSD-2-Clause

package gitea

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

// client is a small wrapper around http.Client for the Gitea/Forgejo REST
// API (/api/v1, shared by both — Forgejo is a fork that keeps the same
// shape).
type client struct {
	http    *http.Client
	baseURL string // e.g. "https://codeberg.org"; /api/v1 is appended per-request
	token   string
}

func (c *client) newRequest(ctx context.Context, method, path string, query url.Values) (*http.Request, error) {
	u := c.baseURL + "/api/v1" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "token "+c.token)
	}
	return req, nil
}

func (c *client) getJSON(ctx context.Context, path string, query url.Values, out any) error {
	req, err := c.newRequest(ctx, http.MethodGet, path, query)
	if err != nil {
		return err
	}
	return c.do(req, out)
}

func (c *client) do(req *http.Request, out any) error {
	_, err := c.doHeader(req, out)
	return err
}

// getJSONPage is getJSON for list endpoints. It also returns the total
// number of matches from the X-Total-Count header, or -1 when the server
// did not send a usable one.
func (c *client) getJSONPage(ctx context.Context, path string, query url.Values, out any) (int, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path, query)
	if err != nil {
		return -1, err
	}
	h, err := c.doHeader(req, out)
	if err != nil {
		return -1, err
	}
	total, convErr := strconv.Atoi(h.Get("X-Total-Count"))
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
		return nil, fmt.Errorf("unexpected status %s: %s", resp.Status, giteaErrorMessage(body))
	}

	if out == nil {
		return resp.Header, nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	return resp.Header, nil
}

func giteaErrorMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil && e.Message != "" {
		return e.Message
	}
	return strings.TrimSpace(string(body))
}
