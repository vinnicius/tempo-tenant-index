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
		org, source        string // o que chega ao Tempo e de onde veio
		list               string // resposta da lista de tenants
		searchAll          bool
	}{
		{"usa o índice sem header", trace, "", 200, indexBody("b", "a", "b"), 200, "a|b", "hit", "", false},
		{"índice vence o header", trace, "x", 200, indexBody("a"), 200, "a", "hit", "", false},
		{"rota antiga de trace", "/api/traces/abc123", "", 200, indexBody("a"), 200, "a", "hit", "", false},
		{"fora do índice (404) usa o header", trace, "x|y", 404, "", 200, "x|y", "header", "", false},
		{"fora do índice (vazio) usa o header", trace, "x", 200, `{"trace":{}}`, 200, "x", "header", "", false},
		{"índice com erro usa o header", trace, "x", 500, "", 200, "x", "header", "", false},
		{"fora do índice e sem header", trace, "", 404, "", 404, "", "", "", false},
		{"índice com erro e sem header", trace, "", 500, "", 502, "", "", "", false},
		{"ignora tenant inválida e a do índice", trace, "", 200, indexBody("a|z", "index", "b"), 200, "b", "hit", "", false},
		{"busca passa direto", "/api/search", "x", 200, indexBody("a"), 200, "x", "", "", false},
		{"sem header, fora do índice: usa a lista", trace, "", 404, "", 200, "a|b", "list", `{"tagValues":[{"value":"b"},{"value":"index"},{"value":"a"},{"value":"x|y"}]}`, false},
		{"sem header, índice com erro: usa a lista", trace, "", 500, "", 200, "a|b", "list", `{"tagValues":[{"value":"b"},{"value":"index"},{"value":"a"},{"value":"x|y"}]}`, false},
		{"o header vence a lista", trace, "x", 404, "", 200, "x", "header", `{"tagValues":[{"value":"b"},{"value":"index"},{"value":"a"},{"value":"x|y"}]}`, false},
		{"busca sem header, opção desligada", "/api/search", "", 200, "", 200, "", "", `{"tagValues":[{"value":"b"},{"value":"index"},{"value":"a"},{"value":"x|y"}]}`, false},
		{"busca sem header, opção ligada", "/api/search", "", 200, "", 200, "a|b", "", `{"tagValues":[{"value":"b"},{"value":"index"},{"value":"a"},{"value":"x|y"}]}`, true},
		{"busca com header, opção ligada", "/api/search", "x", 200, "", 200, "x", "", `{"tagValues":[{"value":"b"},{"value":"index"},{"value":"a"},{"value":"x|y"}]}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var org, query string
			tempo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(orgHeader) == "index" && strings.Contains(r.URL.Path, "/search/tag/") {
					if r.URL.Path != "/api/v2/search/tag/span.index.tenant/values" || r.URL.Query().Get("start") == "" {
						t.Errorf("lista pedida errado: %s", r.URL)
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
				t.Fatalf("status=%d org=%q origem=%q", rec.Code, org, rec.Header().Get(sourceHeader))
			}
			if c.status == 200 && query != "start=1&end=2" {
				t.Fatalf("query perdida: %q", query)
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
			t.Fatalf("lista=%v chamadas=%d", got, calls)
		}
	}
	reply = nil
	want(nil, 1) // lista vazia não é guardada
	reply = []string{"a"}
	want([]string{"a"}, 2)
	want([]string{"a"}, 2) // ainda válida
	l.expiry, fail = time.Time{}, errors.New("fora do ar")
	want([]string{"a"}, 3) // falhou: mantém a anterior
	want([]string{"a"}, 3) // e espera antes de tentar de novo
}
