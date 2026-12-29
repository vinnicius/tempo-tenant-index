"""Uso: python3 consultar.py <trace_id>"""
import sys
from lab import fetch

tenants, spans = fetch(sys.argv[1])
if not tenants:
    sys.exit("trace nao esta no indice")
print("tenants no indice:", "|".join(tenants))
print("spans:", len(spans))


def show(parent, depth):
    for sid, s in spans.items():
        if s["parent"] == parent:
            print("  " * depth + f"- {s['name']} [{s['attrs'].get('lab.tenant')}]")
            show(sid, depth + 1)


show("", 0)
