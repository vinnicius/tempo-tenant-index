// Package tenantindexconnector gera um span mínimo por par (trace, tenant),
// com o mesmo trace ID do original, para ser gravado na tenant de índice.
package tenantindexconnector

import (
	"context"
	"crypto/sha256"

	lru "github.com/hashicorp/golang-lru/v2"
	"go.opentelemetry.io/collector/client"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/connector"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"
)

const (
	serviceName = "trace-index"
	tenantAttr  = "index.tenant"
)

func NewFactory() connector.Factory {
	return connector.NewFactory(
		component.MustNewType("tenantindex"),
		func() component.Config {
			return &Config{IndexTenant: "index", CacheSize: 100_000}
		},
		connector.WithTracesToTraces(newConnector, component.StabilityLevelDevelopment),
	)
}

type pair struct {
	trace  pcommon.TraceID
	tenant string
}

type indexer struct {
	component.StartFunc
	component.ShutdownFunc
	cfg  *Config
	log  *zap.Logger
	next consumer.Traces
	seen *lru.Cache[pair, struct{}]
}

func newConnector(_ context.Context, set connector.Settings, cfg component.Config, next consumer.Traces) (connector.Traces, error) {
	c := cfg.(*Config)
	seen, err := lru.New[pair, struct{}](c.CacheSize)
	if err != nil {
		return nil, err
	}
	return &indexer{cfg: c, log: set.Logger, next: next, seen: seen}, nil
}

func (*indexer) Capabilities() consumer.Capabilities {
	return consumer.Capabilities{MutatesData: false}
}

// ConsumeTraces nunca devolve erro: uma falha no índice não pode fazer o cliente
// reenviar os spans originais, que seguem por outro caminho.
func (i *indexer) ConsumeTraces(ctx context.Context, td ptrace.Traces) error {
	// Menor início de cada par (trace, tenant) neste lote.
	starts := map[pair]pcommon.Timestamp{}
	missing := 0
	for _, rs := range td.ResourceSpans().All() {
		tenant := i.tenantOf(ctx, rs.Resource())
		if tenant == i.cfg.IndexTenant {
			continue
		}
		for _, ss := range rs.ScopeSpans().All() {
			if tenant == "" {
				missing += ss.Spans().Len()
				continue
			}
			for _, s := range ss.Spans().All() {
				p := pair{s.TraceID(), tenant}
				if start, ok := starts[p]; !ok || s.StartTimestamp() < start {
					starts[p] = s.StartTimestamp()
				}
			}
		}
	}
	if missing > 0 {
		i.log.Warn("spans fora do índice: tenant ausente ou ambígua", zap.Int("spans", missing))
	}

	out := ptrace.NewTraces()
	rs := out.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", serviceName)
	spans := rs.ScopeSpans().AppendEmpty().Spans()
	var added []pair
	for p, start := range starts {
		if known, _ := i.seen.ContainsOrAdd(p, struct{}{}); known {
			continue
		}
		added = append(added, p)
		s := spans.AppendEmpty()
		s.SetTraceID(p.trace)
		s.SetSpanID(spanID(p.trace, p.tenant))
		s.SetName("index")
		s.SetKind(ptrace.SpanKindInternal)
		s.SetStartTimestamp(start)
		s.SetEndTimestamp(start + 1000)
		s.Attributes().PutStr(tenantAttr, p.tenant)
	}
	if len(added) == 0 {
		return nil
	}
	if err := i.next.ConsumeTraces(ctx, out); err != nil {
		// Esquece os pares para tentar de novo quando chegarem mais spans deles.
		for _, p := range added {
			i.seen.Remove(p)
		}
		i.log.Error("falha ao gravar o índice", zap.Int("pares", len(added)), zap.Error(err))
	}
	return nil
}

// tenantOf lê a tenant do atributo ou do header, conforme a configuração.
// Devolve "" quando ela falta ou, no header, quando há mais de um valor.
func (i *indexer) tenantOf(ctx context.Context, res pcommon.Resource) string {
	if i.cfg.TenantAttribute != "" {
		if v, ok := res.Attributes().Get(i.cfg.TenantAttribute); ok {
			return v.AsString()
		}
		return ""
	}
	if values := client.FromContext(ctx).Metadata.Get(i.cfg.TenantHeader); len(values) == 1 {
		return values[0]
	}
	return ""
}

// spanID é sempre o mesmo para o mesmo par.
func spanID(id pcommon.TraceID, tenant string) pcommon.SpanID {
	sum := sha256.Sum256([]byte(id.String() + "/" + tenant))
	return pcommon.SpanID(sum[:8])
}
