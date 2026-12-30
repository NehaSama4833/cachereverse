#!/usr/bin/env python3
"""Compare routing policies on real llama.cpp servers.

Three llama-server processes, one CPU and four cache slots each, serve GPT-2.
The router and the load generator share a fourth CPU. Every policy gets the
same requests at the same times, and the servers are restarted for each run so
that no cache carries over.

experiments/route.py OUTPUT.jsonl
  LLAMA_SERVER  path to llama-server        (default: llama-server on PATH)
  MODEL         a GGUF file                 (required)
  RATES         requests per second         (default 2,3,4)
  SEEDS         workload seeds              (default 1,2,3)
  DURATION      seconds of arrivals         (default 60)
  POLICIES      comma separated             (default all five)
  KILL_AT       kill the second server after this many seconds (failover test)
  LOAD_FACTOR   the router's -load-factor, used by prefix-bounded (default 1.25)
  ZIPF          how much more popular the top system prompt is (default 1.0)
"""
import json
import os
import pathlib
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request

ROOT = pathlib.Path(__file__).resolve().parent.parent
BACKEND_PORTS = [18101, 18102, 18103]
ROUTER_PORT = 18100
ROUTER_CPU = "3"
ALL = "round-robin,least-inflight,prefix-greedy,prefix-load-aware,prefix-bounded"


def env(name, default):
    return os.environ.get(name, default)


def wait_for(url, proc, timeout=60):
    end = time.time() + timeout
    while time.time() < end:
        if proc.poll() is not None:
            sys.exit(f"{proc.args} exited early")
        try:
            with urllib.request.urlopen(url, timeout=1) as r:
                if r.status == 200:
                    return
        except OSError:
            time.sleep(0.2)
    sys.exit(f"{url} did not come up")


def server_command(cpu, port):
    server = env("LLAMA_SERVER", shutil.which("llama-server") or "llama-server")
    return ["taskset", "-c", str(cpu), server, "-m", os.environ["MODEL"], "--host", "127.0.0.1",
            "--port", str(port), "--threads", "1", "--threads-batch", "1",
            "--parallel", "4", "-c", "4096", "--no-kv-unified",
            "--cache-ram", "0",  # no second cache in host memory: the slots are all there is
            "--ctx-checkpoints", "0", "--no-webui"]


def run(policy, rate, seed, duration, kill_at, logs):
    procs = []

    def start(command, name):
        p = subprocess.Popen(command, stdout=subprocess.DEVNULL, stderr=open(logs / name, "w"))
        procs.append(p)
        return p

    try:
        backends = [start(server_command(i, p), f"server{i}.log") for i, p in enumerate(BACKEND_PORTS)]
        for port, proc in zip(BACKEND_PORTS, backends):
            wait_for(f"http://127.0.0.1:{port}/health", proc)
        router = start(["taskset", "-c", ROUTER_CPU, str(ROOT / "build/cachereverse"),
                        "-listen", f"127.0.0.1:{ROUTER_PORT}",
                        "-backends", ",".join(f"127.0.0.1:{p}" for p in BACKEND_PORTS),
                        "-policy", policy, "-block-bytes", "256", "-index-blocks", "32",
                        "-tokens-per-second", "400", "-request-seconds", "0.5", "-slots", "4",
                        "-health-interval", "500ms",
                        "-load-factor", env("LOAD_FACTOR", "1.25")], "router.log")
        wait_for(f"http://127.0.0.1:{ROUTER_PORT}/router/health", router)
        killer = None
        if kill_at:
            killer = threading.Timer(kill_at, backends[1].send_signal, [signal.SIGKILL])
            killer.start()
        with tempfile.NamedTemporaryFile() as out:
            subprocess.run(["taskset", "-c", ROUTER_CPU, str(ROOT / "build/loadgen"),
                            "-url", f"http://127.0.0.1:{ROUTER_PORT}", "-rate", str(rate),
                            "-duration", f"{duration}s", "-seed", str(seed), "-zipf", env("ZIPF", "1.0"),
                            "-o", out.name], check=True)
            records = [json.loads(line) for line in open(out.name)]
        if killer:
            killer.cancel()
        with urllib.request.urlopen(f"http://127.0.0.1:{ROUTER_PORT}/router/stats") as r:
            stats = json.load(r)
        return records, stats
    finally:
        for p in procs:
            p.kill()
        for p in procs:
            p.wait()


def main():
    out = pathlib.Path(sys.argv[1])
    rates = [float(r) for r in env("RATES", "2,3,4").split(",")]
    seeds = [int(s) for s in env("SEEDS", "1,2,3").split(",")]
    duration = int(env("DURATION", "60"))
    kill_at = float(env("KILL_AT", "0"))
    logs = pathlib.Path(tempfile.mkdtemp(prefix="route-logs-"))
    with out.open("w") as f:
        for seed in seeds:
            for rate in rates:
                for policy in env("POLICIES", ALL).split(","):
                    records, stats = run(policy, rate, seed, duration, kill_at, logs)
                    head = {"policy": policy, "rate": rate, "seed": seed}
                    if "LOAD_FACTOR" in os.environ:
                        head["load_factor"] = float(os.environ["LOAD_FACTOR"])
                    if "ZIPF" in os.environ:
                        head["zipf"] = float(os.environ["ZIPF"])
                    for r in sorted(records, key=lambda r: r["id"]):
                        f.write(json.dumps(head | r) + "\n")
                    f.flush()
                    good = [r for r in records if not r.get("error")]
                    ttft = sorted(r["ttft_ms"] for r in good)
                    read = sum(r["prompt_n"] for r in good)
                    hit = sum(r["cache_n"] for r in good)
                    share = max(b["requests"] for b in stats["backends"]) / max(1, len(records))
                    print(f"seed {seed} rate {rate:g} {policy:17s} n={len(records)} err={len(records) - len(good)} "
                          f"ttft p50={ttft[len(ttft) // 2]:.0f}ms p99={ttft[int(len(ttft) * 0.99)]:.0f}ms "
                          f"cached={hit / max(1, hit + read):.0%} busiest={share:.0%}", flush=True)
    shutil.rmtree(logs)


if __name__ == "__main__":
    main()
