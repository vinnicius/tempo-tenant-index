package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

func indexBody(tenants ...string) string {
	var spans []string
	for _, t := range tenants {
		spans = append(spans, fmt.Sprintf(`{"attributes":[{"key":"index.tenant","value":{"stringValue":%q}}]}`, t))
	}
	return `{"trace":{"resourceSpans":[{"scopeSpans":[{"spans":[` + strings.Join(spans, ",") + `]}]}]}}`
}

func TestProxy(t *testing.T) {
	const trace = "/api/v2/traces/abc123"
	for _, c := range []struct {
		name, path, header string
		indexStatus        int
		index              string
		status             int
		org, source        string // what reaches Tempo and where it came from
		list               string // tenant list response
		searchAll          bool
	}{
		{"uses the index without a header", trace, "", 200, indexBody("b", "a", "b"), 200, "a|b", "hit", "", false},
		{"index wins over the header", trace, "x", 200, indexBody("a"), 200, "a", "hit", "", false},
		{"old trace route", "/api/traces/abc123", "", 200, indexBody("a"), 200, "a", "hit", "", false},
		{"not in the index (404) uses the header", trace, "x|y", 404, "", 200, "x|y", "header", "", false},
		{"not in the index (empty) uses the header", trace, "x", 200, `{"trace":{}}`, 200, "x", "header", "", false},
		{"failing index uses the header", trace, "x", 500, "", 200, "x", "header", "", false},
		{"not in the index and no header", trace, "", 404, "", 404, "", "", "", false},
		{"failing index and no header", trace, "", 500, "", 502, "", "", "", false},
		{"ignores invalid tenants and the index tenant", trace, "", 200, indexBody("a|z", "index", "b"), 200, "b", "hit", "", false},
		{"search goes straight through", "/api/search", "x", 200, indexBody("a"), 200, "x", "", "", false},
		{"no header, not in the index: uses the list", trace, "", 404, "", 200, "a|b", "list", `{"tagValues":[{"value":"b"},{"value":"index"},{"value":"a"},{"value":"x|y"}]}`, false},
		{"index tenant in the header: uses the list", trace, "index", 404, "", 200, "a|b", "list", `{"tagValues":[{"value":"b"},{"value":"index"},{"value":"a"},{"value":"x|y"}]}`, false},
		{"no header, failing index: uses the list", trace, "", 500, "", 200, "a|b", "list", `{"tagValues":[{"value":"b"},{"value":"index"},{"value":"a"},{"value":"x|y"}]}`, false},
		{"header wins over the list", trace, "x", 404, "", 200, "x", "header", `{"tagValues":[{"value":"b"},{"value":"index"},{"value":"a"},{"value":"x|y"}]}`, false},
		{"search without a header, option off", "/api/search", "", 200, "", 200, "", "", `{"tagValues":[{"value":"b"},{"value":"index"},{"value":"a"},{"value":"x|y"}]}`, false},
		{"search without a header, option on", "/api/search", "", 200, "", 200, "a|b", "", `{"tagValues":[{"value":"b"},{"value":"index"},{"value":"a"},{"value":"x|y"}]}`, true},
		{"search with a header, option on", "/api/search", "x", 200, "", 200, "x", "", `{"tagValues":[{"value":"b"},{"value":"index"},{"value":"a"},{"value":"x|y"}]}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var org, query string
			tempo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(orgHeader) == "index" && strings.Contains(r.URL.Path, "/search/tag/") {
					if r.URL.Path != "/api/v2/search/tag/span.index.tenant/values" || r.URL.Query().Get("start") == "" {
						t.Errorf("wrong list request: %s", r.URL)
					}
					fmt.Fprint(w, cmp.Or(c.list, "{}"))
					return
				}
				if r.Header.Get(orgHeader) == "index" {
					w.WriteHeader(c.indexStatus)
					fmt.Fprint(w, c.index)
					return
				}
				org, query = r.Header.Get(orgHeader), r.URL.RawQuery
			}))
			defer tempo.Close()
			u, _ := url.Parse(tempo.URL)
			req := httptest.NewRequest("GET", c.path+"?start=1&end=2", nil)
			if c.header != "" {
				req.Header.Set(orgHeader, c.header)
			}
			rec := httptest.NewRecorder()
			newProxy(u, options{indexTenant: "index", window: time.Hour, ttl: time.Minute, searchAll: c.searchAll}).ServeHTTP(rec, req)
			if rec.Code != c.status || org != c.org || rec.Header().Get(sourceHeader) != c.source {
				t.Fatalf("status=%d org=%q source=%q", rec.Code, org, rec.Header().Get(sourceHeader))
			}
			if c.status == 200 && query != "start=1&end=2" {
				t.Fatalf("query lost: %q", query)
			}
		})
	}
}

func TestTenantListCache(t *testing.T) {
	calls, reply, fail := 0, []string{"a"}, error(nil)
	l := &tenantList{ttl: time.Hour, fetch: func(context.Context) ([]string, error) { calls++; return reply, fail }}
	want := func(list []string, n int) {
		t.Helper()
		if got := l.get(context.Background()); !slices.Equal(got, list) || calls != n {
			t.Fatalf("list=%v calls=%d", got, calls)
		}
	}
	reply = nil
	want(nil, 1) // an empty list is not cached
	reply = []string{"a"}
	want([]string{"a"}, 2)
	want([]string{"a"}, 2) // still valid
	l.expiry, fail = time.Time{}, errors.New("down")
	want([]string{"a"}, 3) // failed: keeps the old one
	want([]string{"a"}, 3) // and waits before trying again
}
