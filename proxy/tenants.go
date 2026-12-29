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

// tenantList guarda as tenants que receberam traces no período, lidas do índice.
type tenantList struct {
	fetch  func(ctx context.Context) ([]string, error)
	ttl    time.Duration
	mu     sync.Mutex
	list   []string
	expiry time.Time
}

// get devolve a lista, renovando-a quando vence. Se a renovação falhar, mantém a anterior.
func (l *tenantList) get(ctx context.Context) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Now().Before(l.expiry) {
		return l.list
	}
	list, err := l.fetch(ctx)
	switch {
	case ctx.Err() != nil: // o cliente desistiu; a próxima requisição tenta de novo
	case err != nil:
		slog.Error("falha ao listar as tenants do índice", "erro", err)
		l.expiry = time.Now().Add(retryAfterError)
	case len(list) == 0: // índice vazio ou recém-criado: não guarda
	default:
		l.list, l.expiry = list, time.Now().Add(l.ttl)
	}
	return l.list
}

// activeTenants consulta no índice os valores de index.tenant no período.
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
		return nil, fmt.Errorf("Tempo respondeu %s", resp.Status)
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
