package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"
)

const retryAfterError = 5 * time.Second

// tenantList caches the tenants that received traces in the window, read from the index.
type tenantList struct {
	fetch  func(ctx context.Context) ([]string, error)
	ttl    time.Duration
	mu     sync.Mutex
	list   []string
	expiry time.Time
}

// get returns the list, refreshing it when it expires. If the refresh fails, it keeps the old one.
func (l *tenantList) get(ctx context.Context) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Now().Before(l.expiry) {
		return l.list
	}
	list, err := l.fetch(ctx)
	switch {
	case ctx.Err() != nil: // the client gave up; the next request tries again
	case err != nil:
		slog.Error("failed to list the tenants in the index", "error", err)
		l.expiry = time.Now().Add(retryAfterError)
	case len(list) == 0: // empty or brand new index: do not cache
	default:
		l.list, l.expiry = list, time.Now().Add(l.ttl)
	}
	return l.list
}

// activeTenants asks the index for the index.tenant values in the window.
func (p *proxy) activeTenants(ctx context.Context) ([]string, error) {
	now := time.Now()
	u := p.tempo.JoinPath("api/v2/search/tag/span." + tenantAttr + "/values")
	u.RawQuery = url.Values{
		"start": {strconv.FormatInt(now.Add(-p.window).Unix(), 10)},
		"end":   {strconv.FormatInt(now.Unix(), 10)},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	if p.auth != "" {
		req.Header.Set("Authorization", p.auth)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set(orgHeader, p.indexTenant)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Tempo answered %s", resp.Status)
	}
	var body struct {
		TagValues []struct {
			Value string `json:"value"`
		} `json:"tagValues"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxIndexBody)).Decode(&body); err != nil {
		return nil, err
	}
	var tenants []string
	for _, v := range body.TagValues {
		if p.usable(v.Value) {
			tenants = append(tenants, v.Value)
		}
	}
	slices.Sort(tenants)
	return slices.Compact(tenants), nil
}
