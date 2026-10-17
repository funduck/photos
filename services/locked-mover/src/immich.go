package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Library struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	ImportPaths []string `json:"importPaths"`
}

type Queue struct {
	Name       string `json:"name"`
	IsPaused   bool   `json:"isPaused"`
	Statistics struct {
		Active  int `json:"active"`
		Waiting int `json:"waiting"`
		Delayed int `json:"delayed"`
	} `json:"statistics"`
}

// Pending is the number of jobs not yet finished.
func (q Queue) Pending() int {
	return q.Statistics.Active + q.Statistics.Waiting + q.Statistics.Delayed
}

// Immich is a minimal client for the handful of endpoints used here. The admin
// key needs library.read, library.update and queue.read; an account key
// needs user.read and asset.update.
type Immich struct {
	base string
	key  string
	http *http.Client
}

func NewImmich(base, key string, hc *http.Client) *Immich {
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute}
	}
	return &Immich{base: strings.TrimRight(base, "/"), key: key, http: hc}
}

// Libraries lists every external library. Admin only.
func (c *Immich) Libraries(ctx context.Context) ([]Library, error) {
	var out []Library
	err := c.getJSON(ctx, "/api/libraries", &out)
	return out, err
}

// ScanLibrary queues a scan; it returns before the scan has run. Admin only.
func (c *Immich) ScanLibrary(ctx context.Context, id string) error {
	return c.sendJSON(ctx, http.MethodPost, "/api/libraries/"+url.PathEscape(id)+"/scan", nil, nil)
}

// Queues reads the job queues. Admin only.
func (c *Immich) Queues(ctx context.Context) ([]Queue, error) {
	var out []Queue
	err := c.getJSON(ctx, "/api/queues", &out)
	return out, err
}

// Me returns the ID of the key's user.
func (c *Immich) Me(ctx context.Context) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	if err := c.getJSON(ctx, "/api/users/me", &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// Lock moves assets to the Locked folder. The key can't see them afterwards.
func (c *Immich) Lock(ctx context.Context, ids []string) error {
	return c.sendJSON(ctx, http.MethodPut, "/api/assets",
		map[string]any{"ids": ids, "visibility": "locked"}, nil)
}

func (c *Immich) getJSON(ctx context.Context, path string, out any) error {
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("GET %s: decode: %w", path, err)
	}
	return nil
}

// sendJSON sends in as the body, unless it is nil, and decodes the answer into
// out, unless it is nil.
func (c *Immich) sendJSON(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	resp, err := c.do(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s: decode: %w", method, path, err)
	}
	return nil
}

// do sends a request and turns any non-2xx answer into an error carrying the
// start of the response body, which is where Immich explains itself.
func (c *Immich) do(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-api-key", c.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(msg)))
	}
	return resp, nil
}
