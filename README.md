# tempo-tenant-index

[Português](README.pt-BR.md)

Look up traces that are spread across Grafana Tempo tenants, using an index.

> Prototype: tested only in a local lab, with generated data.

The `proxy/` takes a trace ID, finds the tenants it appears in by reading an index, and repeats the
query against Tempo with all of them. In Grafana, it is a regular Tempo data source.

Only the proxy and the index format are the core of the project. `collector/` is an example of how
to write the index. Anything else works too, as long as it follows the format below.

## The proxy

- Trace ID lookup: reads the `index` tenant and forwards the query with `X-Scope-OrgID: a|b|c`.
- Trace not in the index, or index failing: searches the tenants in the `X-Scope-OrgID` header, if
  the data source sends one. Otherwise, searches the tenants that the index itself lists as active.
  A header with only the index tenant counts as no header.
- Other requests (search, TraceQL): go straight to Tempo, with the data source's header.
- The response carries `X-Trace-Index` (`hit`, `header` or `list`), which says where the tenants
  came from.
- If a span points to a parent that did not come back, the answer is marked as possibly incomplete
  (see below). The proxy only warns: it never queries Tempo again because of it.

| Variable | Default | Purpose |
|---|---|---|
| `TEMPO_URL` | required | Tempo address |
| `INDEX_TENANT` | `index` | Index tenant |
| `LISTEN_ADDR` | `:3201` | Address the proxy listens on |
| `TENANT_WINDOW` | `24h` | How far back a tenant counts as active |
| `TENANT_LIST_TTL` | `1m` | How often to refresh the tenant list |
| `SEARCH_ALL_TENANTS` | `false` | When `true`, search and TraceQL without a header use the list |
| `TEMPO_AUTHORIZATION` | empty | `Authorization` header for listing tenants, if Tempo requires one |

Example data source: `grafana/datasources.yaml`.

### Incomplete trace warning

The proxy checks in memory whether the parent of each span is in the answer. If one is missing, it:

- adds a placeholder span named `missing span`, from service `(not found)`, in the missing parent's
  place, with its known children under it
- sets `status: PARTIAL` and a `message` in Tempo's own answer
- adds the `X-Trace-Missing-Parents` header, with the number of spans affected
- logs a warning

The check adds about 0.02 ms for 100 spans and 3 ms for 10,000 in our benchmark. It covers only
`/api/v2/traces` in protobuf, which is what Grafana asks for, up to 64 MB per trace. Traces
filtered with `q` (the filter options of that query type) are not checked, because a filter leaves
parents out on purpose.

In Grafana, the message shows up under the query in the **Trace ID** query type, which the Tempo data
source plugin has since version 13.4.0 (we tested 13.5.1). The TraceQL query type, which trace links in
search results use, does not show it.

The placeholder shows up in both and points to where the gap is. It is not real data: its time range
is the one of its known children, and it counts in the number of spans and services on the screen.

A missing parent does not always mean a gap in the index: the data may still be arriving, or a
service in the path may not report its spans.

**The proxy does not handle authorization.** By itself, it lets anyone who can reach it read any
tenant in the index. A layer in front of it can only control who reaches the proxy, because the proxy
replaces the incoming `X-Scope-OrgID` with the tenants it finds.

The simplest setup is a **restricted data source**: give the proxy only to people who may already see
every tenant, such as SREs, and keep each tenant's users on their own Tempo data source. Keep Tempo
and the proxy reachable only from Grafana, the Collectors and each other: `X-Scope-OrgID` selects a
tenant, it does not authenticate anyone.

If people with access to only some tenants also need the proxy, that is not enough. Put per-tenant
access control **between the proxy and Tempo**, where `X-Scope-OrgID` has the full list of tenants,
and let nothing else reach Tempo directly. That layer:

- identifies the user by the `Authorization` header, which the proxy passes on. It is the only
  identity header sent when the proxy reads the index
- has to allow reading the `index` tenant. Whoever can read it can see which tenants a trace went
  through
- decides whether to remove the forbidden tenants from the list or to deny the whole query

The proxy lists the active tenants with `TEMPO_AUTHORIZATION`, not with the user's identity. We have
not tested this setup in the lab.

## Use case: many tenants, created all the time

This project is for environments with hundreds of tenants that appear all the time, go away only
when they stop receiving data, and are not listed anywhere. Tempo can query several tenants at
once, but the caller has to name them. That does not work here, for two reasons:

- **There is no list.** A hand-kept list is out of date as soon as a new tenant appears, and a trace
  that goes through that tenant comes back incomplete, with no warning.
- **Listing every tenant is expensive.** At this scale, the proxy was faster than searching all of
  them (see "When the index pays off").

The index solves both: a new tenant enters it with the first trace it receives, with no
registration. With few tenants and a stable list, the index does not pay off: list them all in the
data source.

### Without a tenant list

Leave the `X-Scope-OrgID` header out of the data source. The proxy asks the index which tenants
received traces in the last 24 hours and keeps the answer for 1 minute:

| Situation | Result |
|---|---|
| Trace in the index | Searches only its tenants |
| Trace not in the index, or index failing | Searches all active tenants |
| No tenants in the list | 404 error, or 502 if the index is down |
| TraceQL search | 401 error from Tempo; with `SEARCH_ALL_TENANTS=true`, searches all active tenants |

Keep in mind:

- A new tenant can take a few seconds, plus the refresh interval, to enter the list. This affects
  only the fallback: looking up a trace that is already in the index does not depend on it.
- Old traces that are not in the index, from tenants idle for more than 24 hours, are not found.
  Increase `TENANT_WINDOW` if you need them.
- TraceQL over hundreds of tenants puts load on Tempo with every search, so it is off by default.
  Tempo also evaluates each tenant separately: conditions met in different tenants do not add up.
- With hundreds of tenants, the header sent to Tempo gets large. If there is another proxy between
  the two, check its header size limit.

## Index format

In Tempo's own `index` tenant, one span per (trace, tenant) pair:

- `traceId`: the same as the original trace
- span attribute `index.tenant`: tenant name (string)

Optionally, one span per (trace, tenant, service), with the original service in the `service.name`
resource attribute. The proxy does not use it; it is there for searches (see "Search by service").

The proxy ignores duplicates, so writing the same pair more than once does not change the result; it
only takes up space. Tempo 3.1.2 does not remove these duplicates on read, even with the same span ID.

## Example writer: OTel Collector connector

The `tenantindex` connector receives a copy of the spans and writes each pair once. Choose where the
tenant comes from:

| Source | In the connector | Full example |
|---|---|---|
| Resource attribute (default in the lab) | `tenant_attribute: tenant.id` | `collector.yaml` |
| Request header | `tenant_header: x-scope-orgid` | `collector-header.yaml` |

In header mode, the receiver needs `include_metadata: true`. In attribute mode, the `routing`
connector sends each span to its own tenant, and each tenant needs a row in its table. That fixed
table is fine for the lab, not for tenants created all the time. The `tenantindex` connector does
not depend on it: it reads the tenant of each resource, even with several in the same batch. To split
the data without one rule per tenant, Collector contrib has the
[partitioning](https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/main/processor/partitioningprocessor/README.md)
processor (alpha), which we have not tested here.

Other options: `index_tenant` (default `index`) and `cache_size`, how many records to remember (default
100,000). An index failure only goes to the log and does not affect the original spans. Spans without
a tenant are left out of the index and log a warning.

### Search by service

Set `index_services: true` in the connector to also record each span's `service.name`. It is off by
default. Then add a Tempo data source that points to the proxy with `X-Scope-OrgID: index`:

1. Search for the service, for example `{resource.service.name="checkout"}`. Only the index is searched,
   not every tenant.
2. Click a trace ID in the results. The proxy finds its tenants and opens the full trace.

The results are index records, so only the trace ID and the service you searched for are meaningful: the
name is always `index`, and the duration is not the real one. Filters on anything else, such as errors
or duration, do not work there; open the trace for the details. The search does not find traces recorded
before you turned the option on.

The cost is one record per service in each tenant, instead of one per tenant, and `cache_size` has to
hold all of them. In the lab, use `INDEX_SERVICES=true` and the "Tempo (search the index)" data source.

## Configuring Tempo for the index

The `index` tenant receives a record for every trace of every tenant. With the default limit of
10,000 live traces (`max_traces_per_user`), Tempo 3.1.2 **dropped 78% of the records in our test and
still reported success to the sender**. Raise that limit for `index`, as in `tempo-overrides.yaml`,
and watch the `tempo_discarded_spans_total` metric.

Per-tenant limits replace the defaults instead of adding to them: until we set the rate there too,
Tempo rejected the writes with a 429 error.

### Retention

Keep the `index` tenant for at least as long as the tenant with the longest retention. Otherwise the
index records expire first, and the proxy no longer knows where to find traces that still exist. With
a single retention for every tenant, `index` included, there is nothing to configure.

To set it for `index` only, use `compaction.block_retention` in `tempo-overrides.yaml`. Without it,
Tempo uses the global `block_retention`.

## When the index pays off

`bench_proxy.py`, with 500 tenants, 262,000 spans and traces spread over 3 tenants. Time per lookup
with the data already in complete blocks, one lookup at a time (median / p95 in ms):

| Tenants listed | Search all | Proxy with index |
|---|---|---|
| 5 | 6 / 9 | 13 / 15 |
| 50 | 11 / 22 | 13 / 15 |
| 100 | 16 / 25 | 13 / 17 |
| 250 | 31 / 48 | 13 / 16 |
| 500 | 65 / 103 | 13 / 15 |

The proxy costs one extra lookup and stays flat, while searching all tenants grows with their number.
With 500, it used about 7 times more Tempo CPU (264 versus 36 ms per lookup). This is a single
machine with 4 CPUs, local disk and little data: rely on the trend, not on the values.

## Running the lab

Tempo 3.1.2, Collector 0.167.0 and Grafana 13.4.1. Requires Docker and Python 3, with no extra
packages.

```
docker compose up -d --build
python3 check.py                  # generates 21 traces and checks the index and the proxy
python3 show_trace.py <trace_id>  # shows the tenants and the trace tree
python3 bench_proxy.py            # benchmark, on a freshly created lab (about 2 min)
docker compose down -v            # deletes the lab and its data
```

To test header mode, start with the lab stopped and set:

```
export COLLECTOR_CONFIG=collector-header.yaml TENANT_VIA=header
```

To test search by service, also with the lab stopped, set `export INDEX_SERVICES=true`.

Grafana: http://127.0.0.1:3000, admin with no password, for local use only. In Explore, choose
"Tempo (with index)" and paste a trace ID in the Trace ID tab.

Unit tests: `go test -race ./...` in `proxy/` and in `collector/tenantindexconnector/`.

## Known limits

- If the index has only some of a trace's tenants, the lookup returns only that part. The proxy warns
  when a span's parent is missing, but a missing leaf span leaves no clue and goes unnoticed. This is
  a deliberate trade-off: the goal is a fast view of the trace, not a guarantee that it is complete.
  Searching every tenant to fill the gaps would undo that gain. If an investigation needs the missing
  spans, look for them later with a more careful query, naming the tenants directly in Tempo.
- The proxy cannot tell an expired span from a missing one: once Tempo deletes a block, the answer looks
  as if the span had never existed. If tenants have different retentions, the index can point to a
  tenant whose spans have already expired. The trace then comes back without that part, and the
  warning, if any, is the same one shown for any missing parent.
- Opening a trace that has expired from the index too, for example from an old link, triggers the
  fallback: a search across the tenants in the header or all active ones, the expensive kind, which
  usually finds nothing.
- Right after a large load, Tempo can briefly stop finding a trace it was already finding (we saw
  this for about 1 to 2 s, with 50,000 traces). For the index, the proxy uses the fallback. For the
  data, any Tempo query is subject to this.
- The index solves lookups by trace ID and, optionally, searches by service. Searches by other fields do
  not go through it.
- The proxy does not support Tempo streaming (gRPC); it is turned off in the data sources.
- In the Collector example, each instance keeps its own memory of pairs: restarts and replicas
  produce duplicates. If a write to the index fails after it is queued and runs out of retries, that
  pair stays out of the index until it leaves the memory.
- Each pair costs about 128 bytes received by Tempo, before compression. We did not measure
  retention, concurrent lookups or cloud storage.

## License

Apache 2.0. See [LICENSE](LICENSE).
