"""Lab helpers (standard library only)."""
import base64, json, os, re, time, urllib.error, urllib.parse, urllib.request

COLLECTOR = os.getenv("COLLECTOR_URL", "http://127.0.0.1:4318")
TEMPO = os.getenv("TEMPO_URL", "http://127.0.0.1:3200")
PROXY = os.getenv("PROXY_URL", "http://127.0.0.1:3201")
DIRECT = os.getenv("TEMPO_OTLP_URL", "http://127.0.0.1:14318")  # bypasses the Collector
INDEX = "index"
VIA = os.getenv("TENANT_VIA", "attribute")  # attribute or header, matching the Collector config
_http = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def _attr(k, v):
    return {"key": k, "value": {"stringValue": v}}


def send(tenant, trace_id, service, spans, url=COLLECTOR):
    """Send spans through the Collector. spans: [(span_id, parent_id, name, attrs, start_ns, end_ns)]"""
    # Tempo only understands the header; the Collector gets the tenant only through the chosen mode.
    by_header = VIA == "header" or url != COLLECTOR
    body = {"resourceSpans": [{
        "resource": {"attributes": [_attr("service.name", service)] + ([] if by_header else [_attr("tenant.id", tenant)])},
        "scopeSpans": [{"spans": [{
            "traceId": trace_id, "spanId": s, "parentSpanId": p, "name": n, "kind": 1,
            "startTimeUnixNano": str(a), "endTimeUnixNano": str(b),
            "attributes": [_attr(k, v) for k, v in at.items()]} for s, p, n, at, a, b in spans]}]}]}
    req = urllib.request.Request(url + "/v1/traces", json.dumps(body).encode(),
                                 {"Content-Type": "application/json"} | ({"X-Scope-OrgID": tenant} if by_header else {}))
    with _http.open(req, timeout=10) as r:
        partial = json.loads(r.read() or b"{}").get("partialSuccess")
    if partial:
        raise RuntimeError(f"partial write: {partial}")


def received():
    """Tempo counters per tenant: {tenant: {"spans": n, "bytes": n}}"""
    with _http.open(TEMPO + "/metrics", timeout=10) as r:
        text = r.read().decode()
    out = {}
    for kind in ("spans", "bytes"):
        for t, v in re.findall(rf'^tempo_distributor_{kind}_received_total{{.*?tenant="([^"]+)".*?}} (\S+)', text, re.M):
            out.setdefault(t, {"spans": 0, "bytes": 0})[kind] += int(float(v))
    return out


def _hex(v):
    return v if len(v) == 16 else base64.b64decode(v).hex()


def get_raw(trace_id, tenants, url=TEMPO):
    """Look up by ID. Returns [(span_id, {name, parent, attrs})] as Tempo answered, duplicates included."""
    req = urllib.request.Request(f"{url}/api/v2/traces/{trace_id}",
                                 headers={"Accept": "application/json"} | ({"X-Scope-OrgID": "|".join(tenants)} if tenants else {}))
    try:
        with _http.open(req, timeout=20) as r:
            trace = json.load(r).get("trace") or {}
    except urllib.error.HTTPError as e:
        if e.code == 404:
            return []
        raise
    out = []
    for rs in trace.get("resourceSpans", []):
        for ss in rs.get("scopeSpans", []):
            for s in ss.get("spans", []):
                out.append((_hex(s["spanId"]), {
                    "name": s["name"], "parent": _hex(s["parentSpanId"]) if s.get("parentSpanId") else "",
                    "attrs": {a["key"]: a["value"].get("stringValue") for a in s.get("attributes", [])}}))
    return out


def get_trace(trace_id, tenants, url=TEMPO):
    """Like get_raw, but one item per span ID: Tempo can return the same span more than once."""
    return dict(get_raw(trace_id, tenants, url))


def missing_parents(trace_id):
    """Ask the proxy the way Grafana does (protobuf). Returns (count in the header, whether the body has
    the message, whether it has the placeholder span)."""
    req = urllib.request.Request(f"{PROXY}/api/v2/traces/{trace_id}", headers={"Accept": "application/protobuf"})
    with _http.open(req, timeout=20) as r:
        body = r.read()
        return int(r.headers.get("X-Trace-Missing-Parents", 0)), b"may be incomplete" in body, b"(not found)" in body


def search_service(service):
    """Search the index for a service through the proxy, as Grafana does. Returns the trace IDs."""
    query = urllib.parse.urlencode({"q": f'{{resource.service.name="{service}"}}', "limit": 1000,
                                    "start": int(time.time()) - 3600, "end": int(time.time()) + 60})
    req = urllib.request.Request(f"{PROXY}/api/search?{query}", headers={"X-Scope-OrgID": INDEX})
    with _http.open(req, timeout=20) as r:
        return {t["traceID"].zfill(32) for t in json.load(r).get("traces") or []}


def lookup(trace_id):
    """Read from the index the tenants the trace appears in."""
    return sorted({s["attrs"]["index.tenant"] for s in get_trace(trace_id, [INDEX]).values()})


def fetch(trace_id):
    """From the trace ID alone: index -> tenants -> full trace."""
    tenants = lookup(trace_id)
    return tenants, (get_trace(trace_id, tenants) if tenants else {})


def wait_ready(*urls, timeout=120):
    """Wait until Tempo is ready and every extra URL answers HTTP (any status)."""
    end = time.time() + timeout
    for url in (TEMPO + "/ready", *urls):
        while True:
            try:
                with _http.open(url, timeout=3):
                    break
            except urllib.error.HTTPError as e:
                if url in urls:
                    break
                error = e
            except OSError as e:
                error = e
            if time.time() > end:
                raise SystemExit(f"{url} did not become ready: {error}")
            time.sleep(1)
