// Package tenantindexconnector emits one minimal span per (trace, tenant) pair,
// or per (trace, tenant, service) with index_services,
// with the same trace ID as the original, to be written to the index tenant.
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
	serviceKey  = "service.name"
	serviceName = "trace-index" // when services are off, or the resource has none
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

type record struct {
	trace           pcommon.TraceID
	tenant, service string
}

type indexer struct {
	component.StartFunc
	component.ShutdownFunc
	cfg  *Config
	log  *zap.Logger
	next consumer.Traces
	seen *lru.Cache[record, struct{}]
}

func newConnector(_ context.Context, set connector.Settings, cfg component.Config, next consumer.Traces) (connector.Traces, error) {
	c := cfg.(*Config)
	seen, err := lru.New[record, struct{}](c.CacheSize)
	if err != nil {
		return nil, err
	}
	return &indexer{cfg: c, log: set.Logger, next: next, seen: seen}, nil
}

func (*indexer) Capabilities() consumer.Capabilities {
	return consumer.Capabilities{MutatesData: false}
}

// ConsumeTraces never returns an error: an index failure must not make the client
// resend the original spans, which take another path.
func (i *indexer) ConsumeTraces(ctx context.Context, td ptrace.Traces) error {
	// Earliest start of each record in this batch.
	starts := map[record]pcommon.Timestamp{}
	missing := 0
	for _, rs := range td.ResourceSpans().All() {
		tenant := i.tenantOf(ctx, rs.Resource())
		if tenant == i.cfg.IndexTenant {
			continue
		}
		service := i.serviceOf(rs.Resource())
		for _, ss := range rs.ScopeSpans().All() {
			if tenant == "" {
				missing += ss.Spans().Len()
				continue
			}
			for _, s := range ss.Spans().All() {
				r := record{s.TraceID(), tenant, service}
				if start, ok := starts[r]; !ok || s.StartTimestamp() < start {
					starts[r] = s.StartTimestamp()
				}
			}
		}
	}
	if missing > 0 {
		i.log.Warn("spans left out of the index: tenant missing or ambiguous", zap.Int("spans", missing))
	}

	out := ptrace.NewTraces()
	byService := map[string]ptrace.SpanSlice{}
	var added []record
	for r, start := range starts {
		if known, _ := i.seen.ContainsOrAdd(r, struct{}{}); known {
			continue
		}
		added = append(added, r)
		spans, ok := byService[r.service]
		if !ok {
			rs := out.ResourceSpans().AppendEmpty()
			rs.Resource().Attributes().PutStr(serviceKey, r.service)
			spans = rs.ScopeSpans().AppendEmpty().Spans()
			byService[r.service] = spans
		}
		s := spans.AppendEmpty()
		s.SetTraceID(r.trace)
		s.SetSpanID(r.spanID())
		s.SetName("index")
		s.SetKind(ptrace.SpanKindInternal)
		s.SetStartTimestamp(start)
		s.SetEndTimestamp(start + 1000)
		s.Attributes().PutStr(tenantAttr, r.tenant)
	}
	if len(added) == 0 {
		return nil
	}
	if err := i.next.ConsumeTraces(ctx, out); err != nil {
		// Forget the records, to try again when more of their spans arrive.
		for _, r := range added {
			i.seen.Remove(r)
		}
		i.log.Error("failed to write the index", zap.Int("records", len(added)), zap.Error(err))
	}
	return nil
}

// tenantOf reads the tenant from the attribute or the header, as configured.
// It returns "" when it is missing or, for the header, when there is more than one value.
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

func (i *indexer) serviceOf(res pcommon.Resource) string {
	if i.cfg.IndexServices {
		if v, ok := res.Attributes().Get(serviceKey); ok && v.AsString() != "" {
			return v.AsString()
		}
	}
	return serviceName
}

// spanID is always the same for the same record.
func (r record) spanID() pcommon.SpanID {
	sum := sha256.Sum256([]byte(r.trace.String() + "/" + r.tenant + "/" + r.service))
	return pcommon.SpanID(sum[:8])
}
