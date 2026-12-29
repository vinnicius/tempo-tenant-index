"""Funcoes do laboratorio (so biblioteca padrao)."""
import base64, json, os, re, time, urllib.error, urllib.request

COLLECTOR = os.getenv("COLLECTOR_URL", "http://127.0.0.1:4318")
TEMPO = os.getenv("TEMPO_URL", "http://127.0.0.1:3200")
PROXY = os.getenv("PROXY_URL", "http://127.0.0.1:3201")
DIRECT = os.getenv("TEMPO_OTLP_URL", "http://127.0.0.1:14318")  # envio sem passar pelo Collector
INDEX = "index"
VIA = os.getenv("TENANT_VIA", "attribute")  # attribute ou header, conforme a config do Collector
_http = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def _attr(k, v):
    return {"key": k, "value": {"stringValue": v}}


def send(tenant, trace_id, service, spans, url=COLLECTOR):
    """Envia spans pelo Collector. spans: [(span_id, parent_id, nome, attrs, inicio_ns, fim_ns)]"""
    # O Tempo so entende o header; o Collector recebe a tenant so pelo modo escolhido.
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
        raise RuntimeError(f"envio parcial: {partial}")


def received():
    """Contadores do Tempo por tenant: {tenant: {"spans": n, "bytes": n}}"""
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
    """Busca por ID. Devolve [(span_id, {name, parent, attrs})] como o Tempo respondeu, com repeticoes."""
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
    """Como get_raw, mas um item por span ID: o Tempo pode devolver o mesmo span mais de uma vez."""
    return dict(get_raw(trace_id, tenants, url))


def lookup(trace_id):
    """Le no indice as tenants em que o trace aparece."""
    return sorted({s["attrs"]["index.tenant"] for s in get_trace(trace_id, [INDEX]).values()})


def fetch(trace_id):
    """So com o trace ID: indice -> tenants -> trace completo."""
    tenants = lookup(trace_id)
    return tenants, (get_trace(trace_id, tenants) if tenants else {})


def wait_ready(*urls, timeout=120):
    """Espera o Tempo ficar pronto e cada URL extra responder a HTTP (qualquer status)."""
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
                raise SystemExit(f"{url} nao ficou pronto: {error}")
            time.sleep(1)
