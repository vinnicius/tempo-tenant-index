"""Gera traces espalhados e confere o indice que o Collector gravou sozinho."""
import itertools, secrets, time
from lab import COLLECTOR, DIRECT, INDEX, PROXY, fetch, get_raw, get_trace, lookup, received, send, wait_ready

TENANTS = ["tenant-a", "tenant-b", "tenant-c"]
combos = [c for n in (1, 2, 3) for c in itertools.combinations(TENANTS, n)]
wait_ready(COLLECTOR, PROXY)
before = received()

expected = {}
for combo in combos * 3:                       # 7 combinacoes x 3 = 21 traces
    tid, now, parent, ids = secrets.token_hex(16), time.time_ns(), "", {}
    for i in range(6):                         # cadeia de 6 spans alternando as tenants
        tenant, sid = combo[i % len(combo)], secrets.token_hex(8)
        send(tenant, tid, f"svc-{tenant}", [(sid, parent, f"op-{i}", {"lab.tenant": tenant},
                                             now + i * 10**6, now + (12 - i) * 10**6)])
        ids[sid], parent = tenant, sid
    expected[tid] = (sorted(combo), ids)

outside, now = secrets.token_hex(16), time.time_ns()  # trace que nao passou pelo Collector: fora do indice
for tenant in TENANTS:
    send(tenant, outside, "svc", [(secrets.token_hex(8), "", "op", {"lab.tenant": tenant}, now, now + 10**6)], DIRECT)
missing = secrets.token_hex(16)
deadline = time.time() + 60
while time.time() < deadline:                  # espera os dados ficarem consultaveis
    if all(len(fetch(t)[1]) == 6 for t in expected) and len(get_trace(outside, TENANTS)) == 3:
        break
    time.sleep(2)

fails = 0


def check(name, ok):
    global fails
    fails += not ok
    print("OK   " if ok else "FALHA", name)


res = {t: fetch(t) for t in expected}
check("indice devolve exatamente as tenants de cada trace", all(res[t][0] == e[0] for t, e in expected.items()))
check("trace completo: mesmos spans enviados, cada um na sua tenant",
      all({s: v["attrs"]["lab.tenant"] for s, v in res[t][1].items()} == e[1] for t, e in expected.items()))
check("todo span tem o pai presente (trace sem buracos)",
      all(v["parent"] in ("", *res[t][1]) for t in expected for v in res[t][1].values()))
check("spans dos dados chegam sem repeticao", all(len(get_raw(t, e[0])) == 6 for t, e in expected.items()))
check("controle: uma tenant sozinha devolve so parte do trace espalhado",
      all(0 < len(get_trace(t, [e[0][0]])) < 6 for t, e in expected.items() if len(e[0]) > 1))
check("trace inexistente nao aparece no indice", lookup(missing) == [])
check("componente: so com o trace ID, sem header, devolve todos os spans",
      all(get_trace(t, [], PROXY) == res[t][1] for t in expected))
check("componente: trace fora do indice e achado pelas tenants do header",
      lookup(outside) == [] and len(get_trace(outside, TENANTS, PROXY)) == 3)
deadline = time.time() + 60                    # a lista de tenants demora alguns segundos para sair
while not (found := get_trace(outside, [], PROXY)) and time.time() < deadline:
    time.sleep(2)
check("componente: trace fora do indice, sem header, e achado pela lista do proprio indice", len(found) == 3)
check("componente: trace inexistente, sem header, devolve 404", get_trace(missing, [], PROXY) == {})
check("componente: trace inexistente devolve 404", get_trace(missing, TENANTS, PROXY) == {})
pairs, raw = sum(len(e[0]) for e in expected.values()), sum(len(get_raw(t, [INDEX])) for t in expected)
check(f"indice sem repeticao: {pairs} pares, {raw} registros", raw == pairs)


def delta(kind):
    after = received()
    d = {t: v[kind] - before.get(t, {}).get(kind, 0) for t, v in after.items()}
    return d.get(INDEX, 0), sum(n for t, n in d.items() if t != INDEX)


for kind in ("spans", "bytes"):
    index, data = delta(kind)
    print(f"volume em {kind}: dados={data} indice={index} (+{100 * index / data:.1f}%)")
print()
print(f"{len(expected)} traces testados, {fails} falha(s)")
print("exemplo em 3 tenants:", next(t for t, e in expected.items() if len(e[0]) == 3))
raise SystemExit(bool(fails))
