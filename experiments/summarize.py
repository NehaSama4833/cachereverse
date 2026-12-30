#!/usr/bin/env python3
"""Turn the per request records of route.py into the README's table.

For each policy and rate: the median over seeds of each run's numbers, with the
spread of p99. The mean is shown next to the median because time to first token
has two clumps, cached and not, and the median jumps between them. Requests that arrived in the first WARMUP seconds are left out
of latencies and hit rate, since every policy starts with empty caches.
"""
import json
import statistics
import sys

WARMUP = 10


def percentile(values, p):
    s = sorted(values)
    return s[min(len(s) - 1, int(len(s) * p))]


def main():
    runs = {}
    for line in open(sys.argv[1]):
        r = json.loads(line)
        key = r["rate"], r["policy"], r.get("load_factor", 0)
        runs.setdefault(key, {}).setdefault(r["seed"], []).append(r)
    order = ["round-robin", "least-inflight", "prefix-greedy", "prefix-load-aware", "prefix-bounded"]
    print("| rate (req/s) | policy | TTFT p50 | TTFT mean | TTFT p99 (min to max over seeds) "
          "| prompt tokens from cache | busiest backend | errors |")
    print("|---:|---|---:|---:|---:|---:|---:|---:|")
    for rate, policy, factor in sorted(runs, key=lambda k: (k[0], order.index(k[1]), k[2])):
        per = []
        for records in runs[rate, policy, factor].values():
            good = [r for r in records if not r.get("error") and r["at_s"] >= WARMUP]
            hit, read = sum(r["cache_n"] for r in good), sum(r["prompt_n"] for r in good)
            backends = [r["backend"] for r in records if r["backend"] != ""]
            per.append({
                "p50": percentile([r["ttft_ms"] for r in good], 0.50) / 1000,
                "mean": statistics.mean(r["ttft_ms"] for r in good) / 1000,
                "p99": percentile([r["ttft_ms"] for r in good], 0.99) / 1000,
                "hit": hit / max(1, hit + read),
                "share": max(backends.count(b) for b in set(backends)) / len(backends),
                "errors": sum(1 for r in records if r.get("error")),
            })
        med = {k: statistics.median(p[k] for p in per) for k in per[0]}
        spread = f"{min(p['p99'] for p in per):.2f} to {max(p['p99'] for p in per):.2f}"
        name = f"{policy}, factor {factor:g}" if factor else policy
        print(f"| {rate:g} | {name} | {med['p50']:.2f} s | {med['mean']:.2f} s | {med['p99']:.2f} s ({spread}) | {med['hit']:.0%} "
              f"| {med['share']:.0%} | {sum(p['errors'] for p in per)} |")


if __name__ == "__main__":
    main()
