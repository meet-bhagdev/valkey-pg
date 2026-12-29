"""Helpers for run.sh: proxy status counters, CDC settling, the matrix report.

  harness.py counters URL                 print the proxy's counters as JSON
  harness.py settle URL LSN               wait until the proxy's change stream has applied LSN
  harness.py delta BEFORE AFTER           one-line summary of counter changes
  harness.py report RESULTS.tsv           markdown matrix
"""
import json
import sys
import time
import urllib.request


def status(url):
    with urllib.request.urlopen(url, timeout=5) as r:
        return json.load(r)


def lsn(s):
    hi, lo = s.split("/")
    return (int(hi, 16) << 32) | int(lo, 16)


def summarize(before, after):
    keys = set(before) | set(after)
    d = {k: after.get(k, 0) - before.get(k, 0) for k in keys}
    d = {k: v for k, v in d.items() if v}
    byp = sum(v for k, v in d.items() if k.startswith("bypass:"))
    pt = {k: v for k, v in d.items() if k.startswith("passthrough:")}
    out = {"hits": d.get("hits", 0), "misses": d.get("misses", 0), "fills": d.get("fills", 0),
           "coalesced": d.get("coalesced", 0), "bypass": byp, "ryw": d.get("ryw_writes", 0),
           "too_large": d.get("fill_too_large", 0), "valkey_errors": d.get("valkey_errors", 0),
           "fill_errors": d.get("fill_errors", 0), "passthrough": pt,
           "bypass_reasons": {k[7:]: v for k, v in sorted(d.items()) if k.startswith("bypass:")}}
    return out


def main():
    cmd = sys.argv[1]
    if cmd == "counters":
        print(json.dumps(status(sys.argv[2])["counters"], sort_keys=True))
    elif cmd == "settle":
        url, target = sys.argv[2], lsn(sys.argv[3])
        deadline = time.time() + 10
        while time.time() < deadline:
            if lsn(status(url)["applied_lsn"]) >= target:
                return
            time.sleep(0.05)
        sys.exit("proxy change stream did not reach %s within 10s" % sys.argv[3])
    elif cmd == "delta":
        a = json.load(open(sys.argv[2]))
        b = json.load(open(sys.argv[3]))
        print(json.dumps(summarize(a, b), sort_keys=True))
    elif cmd == "report":
        rows = [l.rstrip("\n").split("\t") for l in open(sys.argv[2]) if l.strip()]
        print("| driver / mode | result | run 1 hit/miss/bypass | run 2 hit/miss/bypass | notes |")
        print("|---|---|---|---|---|")
        for r in rows:
            label, verdict, d1, d2, note = (r + [""] * 5)[:5]
            c1, c2 = json.loads(d1 or "{}"), json.loads(d2 or "{}")
            fmt = lambda c: "%s/%s/%s" % (c.get("hits", "-"), c.get("misses", "-"), c.get("bypass", "-"))
            extra = []
            for c in (c1, c2):
                for k, v in c.get("passthrough", {}).items():
                    extra.append("%s=%d" % (k, v))
                if c.get("valkey_errors") or c.get("fill_errors"):
                    extra.append("valkey_errors=%d fill_errors=%d" % (c.get("valkey_errors", 0), c.get("fill_errors", 0)))
            notes = "; ".join(x for x in [note] + sorted(set(extra)) if x)
            print("| %s | %s | %s | %s | %s |" % (label, verdict, fmt(c1), fmt(c2), notes))
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main()
