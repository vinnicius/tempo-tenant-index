package tenantindexconnector

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/client"
	"go.opentelemetry.io/collector/connector/connectortest"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

func setup(t *testing.T, next consumer.Traces, size int) func(tenants []string, ids ...byte) error {
	f := NewFactory()
	cfg := f.CreateDefaultConfig().(*Config)
	cfg.CacheSize = size
	cfg.TenantHeader = "x-scope-orgid"
	require.NoError(t, cfg.Validate())
	c, err := f.CreateTracesToTraces(context.Background(), connectortest.NewNopSettings(f.Type()), cfg, next)
	require.NoError(t, err)
	return func(tenants []string, ids ...byte) error {
		// As receivers do with include_metadata: true.
		ctx := client.NewContext(context.Background(), client.Info{
			Metadata: client.NewMetadata(map[string][]string{"X-Scope-OrgID": tenants})})
		td := ptrace.NewTraces()
		spans := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
		for n, id := range ids {
			s := spans.AppendEmpty()
			s.SetTraceID(pcommon.TraceID{id})
			s.SetStartTimestamp(pcommon.Timestamp(5000 - n))
		}
		return c.ConsumeTraces(ctx, td)
	}
}

func TestOneSpanPerTraceAndTenant(t *testing.T) {
	sink := &consumertest.TracesSink{}
	send := setup(t, sink, 100)
	require.NoError(t, send([]string{"a"}, 1, 1, 2)) // 2 traces
	require.NoError(t, send([]string{"a"}, 1, 2))    // already written
	require.NoError(t, send([]string{"b"}, 1))       // another tenant
	require.Equal(t, 3, sink.SpanCount())

	s := sink.AllTraces()[1].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
	require.Equal(t, pcommon.TraceID{1}, s.TraceID())
	require.Equal(t, record{pcommon.TraceID{1}, "b", "trace-index"}.spanID(), s.SpanID())
	require.Equal(t, map[string]any{"index.tenant": "b"}, s.Attributes().AsRaw())
}

func TestUsesEarliestStart(t *testing.T) {
	sink := &consumertest.TracesSink{}
	require.NoError(t, setup(t, sink, 100)([]string{"a"}, 1, 1, 1))
	s := sink.AllTraces()[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
	require.Equal(t, pcommon.Timestamp(4998), s.StartTimestamp())
}

func TestIgnoresMissingAmbiguousAndIndexTenant(t *testing.T) {
	sink := &consumertest.TracesSink{}
	send := setup(t, sink, 100)
	for _, tenants := range [][]string{nil, {""}, {"a", "b"}, {"index"}} {
		require.NoError(t, send(tenants, 1))
	}
	require.Zero(t, sink.SpanCount())
}

func TestIndexFailureIsHiddenAndRetried(t *testing.T) {
	sink, fail := &consumertest.TracesSink{}, true
	next, err := consumer.NewTraces(func(ctx context.Context, td ptrace.Traces) error {
		if fail {
			return errors.New("down")
		}
		return sink.ConsumeTraces(ctx, td)
	})
	require.NoError(t, err)
	send := setup(t, next, 100)
	require.NoError(t, send([]string{"a"}, 1))
	fail = false
	require.NoError(t, send([]string{"a"}, 1))
	require.Equal(t, 1, sink.SpanCount())
}

func TestEvictedPairIsWrittenAgain(t *testing.T) {
	sink := &consumertest.TracesSink{}
	send := setup(t, sink, 1)
	for _, id := range []byte{1, 2, 1} {
		require.NoError(t, send([]string{"a"}, id))
	}
	require.Equal(t, 3, sink.SpanCount())
}

func TestConcurrentWritesOnce(t *testing.T) {
	sink := &consumertest.TracesSink{}
	send := setup(t, sink, 100)
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() { _ = send([]string{"a"}, 1) })
	}
	wg.Wait()
	require.Equal(t, 1, sink.SpanCount())
}

func TestTenantFromResourceAttribute(t *testing.T) {
	f, sink := NewFactory(), &consumertest.TracesSink{}
	cfg := f.CreateDefaultConfig().(*Config)
	cfg.TenantAttribute = "tenant.id"
	require.NoError(t, cfg.Validate())
	c, err := f.CreateTracesToTraces(context.Background(), connectortest.NewNopSettings(f.Type()), cfg, sink)
	require.NoError(t, err)

	// One batch with several tenants; no attribute and the index tenant itself are left out.
	td := ptrace.NewTraces()
	for _, tenant := range []string{"a", "b", "a", "", "index"} {
		rs := td.ResourceSpans().AppendEmpty()
		if tenant != "" {
			rs.Resource().Attributes().PutStr("tenant.id", tenant)
		}
		rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty().SetTraceID(pcommon.TraceID{1})
	}
	require.NoError(t, c.ConsumeTraces(context.Background(), td))
	var got []string
	for _, s := range sink.AllTraces()[0].ResourceSpans().At(0).ScopeSpans().At(0).Spans().All() {
		v, _ := s.Attributes().Get("index.tenant")
		got = append(got, v.Str())
	}
	require.ElementsMatch(t, []string{"a", "b"}, got)
}

func TestConfigNeedsExactlyOneSource(t *testing.T) {
	require.Error(t, (&Config{IndexTenant: "index", CacheSize: 1}).Validate())
	require.Error(t, (&Config{TenantAttribute: "a", TenantHeader: "b", IndexTenant: "index", CacheSize: 1}).Validate())
}

func TestIndexServices(t *testing.T) {
	for _, on := range []bool{false, true} {
		f, sink := NewFactory(), &consumertest.TracesSink{}
		cfg := f.CreateDefaultConfig().(*Config)
		require.False(t, cfg.IndexServices)
		cfg.TenantAttribute, cfg.IndexServices = "tenant.id", on
		c, err := f.CreateTracesToTraces(context.Background(), connectortest.NewNopSettings(f.Type()), cfg, sink)
		require.NoError(t, err)

		td := ptrace.NewTraces()
		for _, r := range [][2]string{{"a", "api"}, {"a", "db"}, {"a", "api"}, {"b", "api"}, {"b", ""}} {
			rs := td.ResourceSpans().AppendEmpty()
			rs.Resource().Attributes().PutStr("tenant.id", r[0])
			if r[1] != "" {
				rs.Resource().Attributes().PutStr("service.name", r[1])
			}
			rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty().SetTraceID(pcommon.TraceID{1})
		}
		require.NoError(t, c.ConsumeTraces(context.Background(), td))
		require.NoError(t, c.ConsumeTraces(context.Background(), td)) // already written

		var got []string
		ids := map[pcommon.SpanID]bool{}
		for _, out := range sink.AllTraces() {
			for _, rs := range out.ResourceSpans().All() {
				service, _ := rs.Resource().Attributes().Get("service.name")
				for _, s := range rs.ScopeSpans().At(0).Spans().All() {
					tenant, _ := s.Attributes().Get("index.tenant")
					got = append(got, tenant.Str()+"/"+service.Str())
					ids[s.SpanID()] = true
				}
			}
		}
		want := []string{"a/trace-index", "b/trace-index"}
		if on {
			want = []string{"a/api", "a/db", "b/api", "b/trace-index"}
		}
		require.ElementsMatch(t, want, got)
		require.Len(t, ids, len(want))
	}
}
