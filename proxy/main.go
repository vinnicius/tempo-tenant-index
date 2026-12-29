// tempo-index-proxy sits between Grafana and Tempo. For a trace ID lookup, it
// reads the index tenant, finds the trace's tenants and forwards the query with all
// of them. Everything else goes straight through, with the request's X-Scope-OrgID.
// Without that header, the index's own list of active tenants is the fallback.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	orgHeader    = "X-Scope-OrgID"
	sourceHeader = "X-Trace-Index" // see the source* constants
	sourceHit    = "hit"           // the index had the trace's tenants
	sourceOrg    = "header"        // fallback: tenants in the request header
	sourceList   = "list"          // fallback: active tenants according to the index
	tenantAttr   = "index.tenant"
	maxIndexBody = 8 << 20
)

var (
	tracePath   = regexp.MustCompile(`^/api/(?:v2/)?traces/([0-9a-fA-F]{1,32})/?$`)
	validTenant = regexp.MustCompile(`^[A-Za-z0-9!\-_.*'()]{1,150}$`)
)

type proxy struct {
	tempo       *url.URL
	indexTenant string
	window      time.Duration // how far back a tenant counts as active
	searchAll   bool          // without a header, use the list for searches (TraceQL) too
	auth        string        // Authorization used to list the tenants
	active      *tenantList
	client      *http.Client
	forward     *httputil.ReverseProxy
	traces      *httputil.ReverseProxy // like forward, but warns about incomplete traces
}

type options struct {
	indexTenant, auth string
	window, ttl       time.Duration
	searchAll         bool
}

func newProxy(tempo *url.URL, o options) *proxy {
	rewrite := func(r *httputil.ProxyRequest) { r.SetURL(tempo) }
	p := &proxy{
		tempo:       tempo,
		indexTenant: o.indexTenant,
		window:      o.window,
		searchAll:   o.searchAll,
		auth:        o.auth,
		client:      &http.Client{Timeout: 10 * time.Second},
		forward:     &httputil.ReverseProxy{Rewrite: rewrite},
		traces:      &httputil.ReverseProxy{Rewrite: rewrite, ModifyResponse: warnIfIncomplete},
	}
	p.active = &tenantList{fetch: p.activeTenants, ttl: o.ttl}
	return p
}

// usable reports whether the name can go in the header along with others.
func (p *proxy) usable(tenant string) bool {
	return tenant != p.indexTenant && validTenant.MatchString(tenant)
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m := tracePath.FindStringSubmatch(r.URL.Path)
	if m == nil || r.Method != http.MethodGet {
		if p.searchAll && r.Header.Get(orgHeader) == "" && strings.HasPrefix(r.URL.Path, "/api/") {
			if tenants := p.active.get(r.Context()); len(tenants) > 0 {
				r.Header.Set(orgHeader, strings.Join(tenants, "|"))
			}
		}
		p.forward.ServeHTTP(w, r)
		return
	}
	id, source := m[1], sourceHit
	tenants, err := p.lookup(r.Context(), id, r.Header)
	if err != nil {
		slog.Error("failed to read the index", "trace", id, "error", err)
	}
	// Old trace, not indexed, or index down: use the header or, without one, the list.
	if len(tenants) == 0 {
		source = sourceOrg
		// A data source that searches the index sends its tenant, which has no trace data.
		if org := r.Header.Get(orgHeader); org == "" || org == p.indexTenant {
			source, tenants = sourceList, p.active.get(r.Context())
			if len(tenants) == 0 {
				msg, status := "trace not in the index", http.StatusNotFound
				if err != nil {
					msg, status = "index unavailable", http.StatusBadGateway
				}
				http.Error(w, msg+", and there is no tenant list to search", status)
				return
			}
		}
	}
	if len(tenants) > 0 {
		r.Header.Set(orgHeader, strings.Join(tenants, "|"))
	}
	slog.Info("trace", "id", id, "source", source, "tenants", strings.Count(r.Header.Get(orgHeader), "|")+1)
	w.Header().Set(sourceHeader, source)
	// v1 answers have no status field, and a filter (q) leaves parents out on purpose.
	if strings.HasPrefix(r.URL.Path, "/api/v2/") && r.URL.Query().Get("q") == "" {
		r.Header.Del("Accept-Encoding") // the check needs the answer uncompressed
		p.traces.ServeHTTP(w, r)
		return
	}
	p.forward.ServeHTTP(w, r)
}

type traceResponse struct {
	Trace struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []struct {
					Attributes []struct {
						Key   string `json:"key"`
						Value struct {
							StringValue string `json:"stringValue"`
						} `json:"value"`
					} `json:"attributes"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	} `json:"trace"`
}

// lookup returns the trace's tenants, sorted and without duplicates.
func (p *proxy) lookup(ctx context.Context, id string, in http.Header) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.tempo.JoinPath("api/v2/traces", id).String(), nil)
	if err != nil {
		return nil, err
	}
	if auth := in.Get("Authorization"); auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set(orgHeader, p.indexTenant)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Tempo answered %s", resp.Status)
	}
	var body traceResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxIndexBody)).Decode(&body); err != nil {
		return nil, err
	}
	var tenants []string
	for _, rs := range body.Trace.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, s := range ss.Spans {
				for _, a := range s.Attributes {
					t := a.Value.StringValue
					if a.Key == tenantAttr && p.usable(t) {
						tenants = append(tenants, t)
					}
				}
			}
		}
	}
	slices.Sort(tenants)
	return slices.Compact(tenants), nil
}

// duration reads a positive duration from the environment, such as 24h or 1m.
func duration(name, def string) time.Duration {
	d, err := time.ParseDuration(cmp.Or(os.Getenv(name), def))
	if err != nil || d <= 0 {
		slog.Error("invalid duration", "variable", name)
		os.Exit(1)
	}
	return d
}

func main() {
	tempo, err := url.Parse(os.Getenv("TEMPO_URL"))
	if err != nil || tempo.Host == "" {
		slog.Error("set TEMPO_URL, for example http://tempo:3200")
		os.Exit(1)
	}
	o := options{
		indexTenant: cmp.Or(os.Getenv("INDEX_TENANT"), "index"),
		auth:        os.Getenv("TEMPO_AUTHORIZATION"),
		window:      duration("TENANT_WINDOW", "24h"),
		ttl:         duration("TENANT_LIST_TTL", "1m"),
		searchAll:   os.Getenv("SEARCH_ALL_TENANTS") == "true",
	}
	srv := &http.Server{
		Addr:              cmp.Or(os.Getenv("LISTEN_ADDR"), ":3201"),
		Handler:           newProxy(tempo, o),
		ReadHeaderTimeout: 10 * time.Second,
	}
	slog.Info("ready", "addr", srv.Addr, "tempo", tempo.Redacted(), "search_all", o.searchAll)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}
