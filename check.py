"""Generate spread-out traces and check the index written by the Collector, and the proxy."""
import itertools, os, secrets, time
from lab import COLLECTOR, DIRECT, INDEX, PROXY, fetch, get_raw, get_trace, lookup, missing_parents, received, search_service, send, wait_ready

TENANTS = ["tenant-a", "tenant-b", "tenant-c"]
combos = [c for n in (1, 2, 3) for c in itertools.combinations(TENANTS, n)]
wait_ready(COLLECTOR, PROXY)
before = received()

expected = {}
for combo in combos * 3:                       # 7 combinations x 3 = 21 traces
    tid, now, parent, ids = secrets.token_hex(16), time.time_ns(), "", {}
    for i in range(6):                         # chain of 6 spans, alternating tenants
        tenant, sid = combo[i % len(combo)], secrets.token_hex(8)
        send(tenant, tid, f"svc-{tenant}", [(sid, parent, f"op-{i}", {"lab.tenant": tenant},
                                             now + i * 10**6, now + (12 - i) * 10**6)])
        ids[sid], parent = tenant, sid
    expected[tid] = (sorted(combo), ids)

outside, now = secrets.token_hex(16), time.time_ns()  # trace that bypassed the Collector: not in the index
for tenant in TENANTS:
    send(tenant, outside, "svc", [(secrets.token_hex(8), "", "op", {"lab.tenant": tenant}, now, now + 10**6)], DIRECT)
partial, chain = secrets.token_hex(16), [secrets.token_hex(8) for _ in TENANTS]  # a -> b -> c, with b not in the index
for i, tenant in enumerate(TENANTS):
    send(tenant, partial, f"svc-{tenant}", [(chain[i], chain[i - 1] if i else "", f"op-{i}", {"lab.tenant": tenant},
                                             now + i * 10**6, now + (6 - i) * 10**6)], DIRECT if tenant == "tenant-b" else COLLECTOR)
missing = secrets.token_hex(16)
deadline = time.time() + 60
while time.time() < deadline:                  # wait until the data can be queried
    if all(len(fetch(t)[1]) == 6 for t in expected) and len(get_trace(outside, TENANTS)) == 3 \
            and len(fetch(partial)[1]) == 2:
        break
    time.sleep(2)

fails = 0


def check(name, ok):
    global fails
    fails += not ok
    print("OK  " if ok else "FAIL", name)


res = {t: fetch(t) for t in expected}
check("index returns exactly the tenants of each trace", all(res[t][0] == e[0] for t, e in expected.items()))
check("full trace: same spans as sent, each in its own tenant",
      all({s: v["attrs"]["lab.tenant"] for s, v in res[t][1].items()} == e[1] for t, e in expected.items()))
check("every span has its parent (no gaps in the trace)",
      all(v["parent"] in ("", *res[t][1]) for t in expected for v in res[t][1].values()))
check("data spans come back without duplicates", all(len(get_raw(t, e[0])) == 6 for t, e in expected.items()))
check("control: a single tenant returns only part of a spread-out trace",
      all(0 < len(get_trace(t, [e[0][0]])) < 6 for t, e in expected.items() if len(e[0]) > 1))
check("unknown trace is not in the index", lookup(missing) == [])
check("proxy: trace ID alone, no header, returns every span",
      all(get_trace(t, [], PROXY) == res[t][1] for t in expected))
check("proxy: trace not in the index is found through the header's tenants",
      lookup(outside) == [] and len(get_trace(outside, TENANTS, PROXY)) == 3)
deadline = time.time() + 60                    # the tenant list takes a few seconds to show up
while not (found := get_trace(outside, [], PROXY)) and time.time() < deadline:
    time.sleep(2)
check("proxy: trace not in the index, no header, is found through the index's own tenant list", len(found) == 3)
check("proxy: unknown trace, no header, returns 404", get_trace(missing, [], PROXY) == {})
check("proxy: unknown trace returns 404", get_trace(missing, TENANTS, PROXY) == {})
check("proxy: full traces come back without a warning", all(missing_parents(t) == (0, False, False) for t in expected))
check("proxy: warns and adds a placeholder when a span's parent did not come back", missing_parents(partial) == (1, True, True))
if os.getenv("INDEX_SERVICES") == "true":
    want = {t for t, e in expected.items() if "tenant-c" in e[0]} | {partial}
    deadline = time.time() + 60
    while (found := search_service("svc-tenant-c")) != want and time.time() < deadline:
        time.sleep(2)
    check(f"index: search by service finds its {len(want)} traces", found == want)
    check("proxy: a trace found that way opens in full, with the index tenant in the header",
          all(get_trace(t, [INDEX], PROXY) == res[t][1] for t in expected))
pairs, raw = sum(len(e[0]) for e in expected.values()), sum(len(get_raw(t, [INDEX])) for t in expected)
check(f"index has no duplicates: {pairs} pairs, {raw} records", raw == pairs)


def delta(kind):
    after = received()
    d = {t: v[kind] - before.get(t, {}).get(kind, 0) for t, v in after.items()}
    return d.get(INDEX, 0), sum(n for t, n in d.items() if t != INDEX)


for kind in ("spans", "bytes"):
    index, data = delta(kind)
    print(f"volume in {kind}: data={data} index={index} (+{100 * index / data:.1f}%)")
print()
print(f"{len(expected)} traces tested, {fails} failure(s)")
print("example in 3 tenants:", next(t for t, e in expected.items() if len(e[0]) == 3))
print("example with a missing part:", partial)
raise SystemExit(bool(fails))
