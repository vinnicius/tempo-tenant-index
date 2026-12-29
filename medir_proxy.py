"""Compara a busca por trace ID pelo proxy (com indice) com a busca em N tenants de uma vez.

Uso, com o laboratorio no ar e vazio: python3 medir_proxy.py
Os dados e o indice sao gravados direto no Tempo, sem passar pelo Collector.
"""
import concurrent.futures as cf, http.client, json, random, re, secrets, statistics as st, time, urllib.parse
from lab import DIRECT, INDEX, PROXY, TEMPO, _attr, _http, get_trace, wait_ready
import urllib.request

TOTAL = 500                              # tenants com dados
SIZES = [5, 10, 25, 50, 100, 250, 500]   # quantas tenants a busca direta lista
FILL, SPANS = 100, 5                     # traces por tenant, spans por trace
ROUNDS, PER_ROUND = 4, 10                # 40 buscas por ponto, cada uma com um trace diferente
tenants = [f"t{i:04d}" for i in range(TOTAL)]
random.seed(1)


def post(tenant, items):
    """items: [(trace_id, span_id, attrs)]"""
    now = time.time_ns()
    body = {"resourceSpans": [{"resource": {"attributes": [_attr("service.name", "bench")]}, "scopeSpans": [{"spans": [
        {"traceId": t, "spanId": s, "name": "op", "kind": 1, "startTimeUnixNano": str(now), "endTimeUnixNano": str(now + 10**6),
         "attributes": [_attr(k, v) for k, v in a.items()]} for t, s, a in items]}]}]}
    req = urllib.request.Request(DIRECT + "/v1/traces", json.dumps(body).encode(),
                                 {"Content-Type": "application/json", "X-Scope-OrgID": tenant})
    with _http.open(req, timeout=30) as r:
        if json.loads(r.read() or b"{}").get("partialSuccess"):
            raise RuntimeError("Tempo recusou parte dos spans")


def spans(tid, extra):
    return [(tid, secrets.token_hex(8), extra) for _ in range(SPANS)]


def cpu():
    with _http.open(TEMPO + "/metrics", timeout=10) as r:
        return float(re.search(r"^process_cpu_seconds_total (\S+)", r.read().decode(), re.M).group(1))


def discarded():
    with _http.open(TEMPO + "/metrics", timeout=10) as r:
        return re.findall(r"^tempo_discarded_spans_total.*", r.read().decode(), re.M)


wait_ready()
variants = ["todas", "indice", "ideal"]  # ideal: ja sabendo as 3 tenants, sem consultar o indice
data, index, targets = {t: [] for t in tenants}, [], {}
for n in SIZES:
    for v in variants:
        targets[n, v] = []
        for _ in range(ROUNDS * PER_ROUND):
            tid, where = secrets.token_hex(16), random.sample(tenants[:n], 3)
            targets[n, v].append((tid, where))
            for t in where:
                data[t] += spans(tid, {"k": "alvo"})
                index.append((tid, secrets.token_hex(8), {"index.tenant": t}))
for t in tenants:
    for _ in range(FILL):
        tid = secrets.token_hex(16)
        data[t] += spans(tid, {"k": "x" * 50})
        index.append((tid, secrets.token_hex(8), {"index.tenant": t}))
start = time.time()
with cf.ThreadPoolExecutor(8) as ex:
    list(ex.map(lambda t: post(t, data[t]), tenants))
    list(ex.map(lambda i: post(INDEX, index[i:i + 2000]), range(0, len(index), 2000)))
print(f"{sum(map(len, data.values()))} spans em {TOTAL} tenants, {len(index)} registros no indice, {time.time() - start:.0f}s")

host = {u: urllib.parse.urlparse(u).netloc for u in (TEMPO, PROXY)}
conn = {u: http.client.HTTPConnection(h, timeout=60) for u, h in host.items()}
errors, reserve = {}, {}  # reserve: buscas em que o proxy nao achou o indice e usou as N tenants


def one(n, v, tid, where):
    url = PROXY if v == "indice" else TEMPO
    org = {"todas": tenants[:n], "indice": tenants[:n], "ideal": sorted(where)}[v]
    t0 = time.perf_counter()
    conn[url].request("GET", f"/api/v2/traces/{tid}", headers={"X-Scope-OrgID": "|".join(org), "Accept": "application/json"})
    r = conn[url].getresponse()
    body = r.read()
    ms = (time.perf_counter() - t0) * 1000
    ok = r.status == 200 and body.count(b'"spanId"') == 3 * SPANS
    if v == "indice" and r.getheader("X-Trace-Index") != "hit":
        reserve[n] = reserve.get(n, 0) + 1
    if not ok:
        got = body.count(b'"spanId"')
        print(f"  ERRADA: {n} {v} HTTP {r.status} spans={got}/{3 * SPANS} origem={r.getheader('X-Trace-Index')} "
              f"trace={tid}; repetindo direto: {len(get_trace(tid, where))}")
        errors[n, v, r.status] = errors.get((n, v, r.status), 0) + 1
    return ms


def measure(label):
    lat, used = {k: [] for k in targets}, {k: 0.0 for k in targets}
    for rnd in range(ROUNDS):
        order = list(targets)
        random.shuffle(order)
        for n, v in order:
            c0 = cpu()
            for tid, where in targets[n, v][rnd * PER_ROUND:(rnd + 1) * PER_ROUND]:
                lat[n, v].append(one(n, v, tid, where))
            used[n, v] += cpu() - c0
    q = ROUNDS * PER_ROUND
    print(f"\n{label}: mediana / p95 em ms, e CPU do Tempo por busca em ms")
    print("tenants | todas                 | proxy com indice      | ideal (3 tenants)")
    for n in SIZES:
        cells = [f"{st.median(lat[n, v]):6.1f} /{sorted(lat[n, v])[int(q * .95) - 1]:6.1f} {used[n, v] / q * 1000:6.1f}" for v in variants]
        print(f"{n:7d} | " + " | ".join(cells))


deadline = time.time() + 60
last = targets[SIZES[-1], "todas"][-1]
while len(get_trace(last[0], last[1])) != 3 * SPANS and time.time() < deadline:
    time.sleep(1)
for n in SIZES:                          # aquecimento
    for v in variants:
        one(n, v, *targets[n, v][0])
errors.clear(), reserve.clear()
measure("Dados recentes")
print("\naguardando 75 s para os dados irem para blocos completos...")
time.sleep(75)
measure("Blocos completos")
print("\nspans descartados pelo Tempo:", discarded() or "nenhum")
print("respostas erradas ou incompletas:", {f"{n} tenants, {v}, HTTP {s}": c for (n, v, s), c in errors.items()} or "nenhuma")
print("buscas pelo proxy que usaram a reserva, por numero de tenants:", reserve or "nenhuma")
