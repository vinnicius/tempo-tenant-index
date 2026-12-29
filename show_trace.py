"""Usage: python3 show_trace.py <trace_id>"""
import sys
from lab import fetch

tenants, spans = fetch(sys.argv[1])
if not tenants:
    sys.exit("trace is not in the index")
print("tenants in the index:", "|".join(tenants))
print("spans:", len(spans))


def show(parent, depth):
    for sid, s in spans.items():
        if s["parent"] == parent:
            print("  " * depth + f"- {s['name']} [{s['attrs'].get('lab.tenant')}]")
            show(sid, depth + 1)


show("", 0)
