// tempo-index-proxy fica entre o Grafana e o Tempo. Na busca por trace ID ele
// lê a tenant de índice, descobre as tenants do trace e repassa a busca com todas
// elas. O resto passa direto, com o X-Scope-OrgID que veio na requisição.
// Sem esse header, a lista de tenants ativas do próprio índice serve de reserva.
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
	sourceHeader = "X-Trace-Index" // ver as constantes source*
	sourceHit    = "hit"           // o índice tinha as tenants do trace
	sourceOrg    = "header"        // reserva: tenants do header da requisição
	sourceList   = "list"          // reserva: tenants ativas segundo o índice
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
	window      time.Duration // período em que uma tenant conta como ativa
	searchAll   bool          // sem header, usa a lista também nas buscas (TraceQL)
	auth        string        // Authorization usado para listar as tenants
	active      *tenantList
	client      *http.Client
	forward     *httputil.ReverseProxy
}

type options struct {
	indexTenant, auth string
	window, ttl       time.Duration
	searchAll         bool
}

func newProxy(tempo *url.URL, o options) *proxy {
	p := &proxy{
		tempo:       tempo,
		indexTenant: o.indexTenant,
		window:      o.window,
		searchAll:   o.searchAll,
		auth:        o.auth,
		client:      &http.Client{Timeout: 10 * time.Second},
		forward:     &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(tempo) }},
	}
	p.active = &tenantList{fetch: p.activeTenants, ttl: o.ttl}
	return p
}

// usable diz se o nome pode ir para o header junto com outros.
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
		slog.Error("falha ao ler o índice", "trace", id, "erro", err)
	}
	// Trace antigo, não indexado ou índice fora do ar: usa o header ou, sem ele, a lista.
	if len(tenants) == 0 {
		source = sourceOrg
		if r.Header.Get(orgHeader) == "" {
			source, tenants = sourceList, p.active.get(r.Context())
			if len(tenants) == 0 {
				msg, status := "trace fora do índice", http.StatusNotFound
				if err != nil {
					msg, status = "índice indisponível", http.StatusBadGateway
				}
				http.Error(w, msg+", e não há lista de tenants para procurar", status)
				return
			}
		}
	}
	if len(tenants) > 0 {
		r.Header.Set(orgHeader, strings.Join(tenants, "|"))
	}
	slog.Info("trace", "id", id, "origem", source, "tenants", strings.Count(r.Header.Get(orgHeader), "|")+1)
	w.Header().Set(sourceHeader, source)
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

// lookup devolve as tenants do trace, ordenadas e sem repetição.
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
		return nil, fmt.Errorf("Tempo respondeu %s", resp.Status)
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

// duration lê uma duração positiva do ambiente, como 24h ou 1m.
func duration(name, def string) time.Duration {
	d, err := time.ParseDuration(cmp.Or(os.Getenv(name), def))
	if err != nil || d <= 0 {
		slog.Error("duração inválida", "variavel", name)
		os.Exit(1)
	}
	return d
}

func main() {
	tempo, err := url.Parse(os.Getenv("TEMPO_URL"))
	if err != nil || tempo.Host == "" {
		slog.Error("defina TEMPO_URL, por exemplo http://tempo:3200")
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
	slog.Info("pronto", "addr", srv.Addr, "tempo", tempo.Redacted(), "busca_em_todas", o.searchAll)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("servidor parou", "erro", err)
		os.Exit(1)
	}
}
