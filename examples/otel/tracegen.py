"""Made-up traces for the example: web → api → redis / postgres, posted to a collector as OTLP/HTTP JSON.

Standard library only. Usage: tracegen.py http://otel-collector:4318
"""
import json
import os
import random
import sys
import time
import urllib.request

ENDPOINT = (sys.argv[1] if len(sys.argv) > 1 else "http://localhost:4318") + "/v1/traces"
CLIENT, SERVER = 3, 2  # span kinds
ERROR = 2              # status code


def span(trace, parent, name, kind, start, dur_ms, attrs=None, failed=False):
    sid = os.urandom(8).hex()
    s = {
        "traceId": trace, "spanId": sid, "name": name, "kind": kind,
        "startTimeUnixNano": str(start), "endTimeUnixNano": str(start + int(dur_ms * 1e6)),
        "attributes": [{"key": k, "value": {"stringValue": v}} for k, v in (attrs or {}).items()],
    }
    if parent:
        s["parentSpanId"] = parent
    if failed:
        s["status"] = {"code": ERROR}
    return sid, s


def request():
    """One user request: web calls api; api calls redis and sometimes postgres (neither of them sends traces)."""
    trace, now = os.urandom(16).hex(), time.time_ns()
    slow = random.random() < 0.05
    api_ms = random.uniform(8, 30) * (20 if slow else 1)
    failed = random.random() < 0.03
    web, api = [], []
    out_id, s = span(trace, None, "GET /api/cart", CLIENT, now, api_ms + 1, failed=failed)
    web.append(s)
    in_id, s = span(trace, out_id, "GET /api/cart", SERVER, now + 500_000, api_ms, failed=failed)
    api.append(s)
    _, s = span(trace, in_id, "GET cart", CLIENT, now + 1_000_000, random.uniform(0.2, 1.5) * (30 if slow else 1), {"peer.service": "redis"})
    api.append(s)
    if random.random() < 0.6:
        _, s = span(trace, in_id, "SELECT items", CLIENT, now + 3_000_000, random.uniform(2, 12), {"peer.service": "postgres"})
        api.append(s)
    return {"resourceSpans": [resource("web", web), resource("api", api)]}


def resource(service, spans):
    return {
        "resource": {"attributes": [{"key": "service.name", "value": {"stringValue": service}}]},
        "scopeSpans": [{"scope": {"name": "tracegen"}, "spans": spans}],
    }


while True:
    for _ in range(random.randint(0, 6)):
        body = json.dumps(request()).encode()
        req = urllib.request.Request(ENDPOINT, body, {"Content-Type": "application/json"})
        try:
            urllib.request.urlopen(req, timeout=2).read()
        except OSError as err:
            print("send failed:", err, flush=True)
    time.sleep(1)
