# cachereverse

A reverse proxy for LLM servers that sends each request to the backend most likely to have its prompt cached already. It is written in Go directly on TCP sockets, with its own HTTP/1.1 parser, connection pool and streaming. The router uses no HTTP library and nothing outside the standard library.

Servers like llama.cpp keep the key/value cache of recent prompts. A request that starts with a system prompt the server has just seen is much cheaper there than anywhere else, and round-robin scatters such requests. [Routewise](https://github.com/NehaSama4833/Routewise) compared routing policies in a simulator. This one moves real requests to real servers.

It is a learning project. It has no TLS and no authentication, so do not put it on a public network.

## Try it

```sh
CGO_ENABLED=0 go build -o build/ ./cmd/...
for p in 8081 8082 8083; do llama-server -m model.gguf --port $p & done
build/cachereverse -backends 127.0.0.1:8081,127.0.0.1:8082,127.0.0.1:8083
```

```sh
curl -si http://127.0.0.1:8080/completion -d '{"prompt":"...","n_predict":16}'
```

The response headers say where it went: `X-Cachereverse-Backend`, and `X-Cachereverse-Matched: 4/5`, the blocks of the prompt the router believed that backend had. `GET /router/stats` shows requests, errors and load per backend.

## How it routes

1. Take the text out of the request: `prompt` of a completion, or the messages of a chat.
2. Cut it into 256 byte blocks and hash each one together with everything before it, so two prompts share a hash at block 7 only if they agree up to the end of block 7.
3. For each healthy backend, count the leading blocks it is believed to hold. Each has an LRU set of recently sent hashes.
4. A policy picks.

| policy | picks |
|---|---|
| `round-robin` | the next one |
| `least-inflight` | the fewest requests in flight |
| `prefix-greedy` | the longest match, ties by load |
| `prefix-load-aware` | the lowest estimate of queueing plus reading the uncached part |
| `prefix-bounded` (default) | the longest match among backends below 1.25 times the mean load (`-load-factor`) |

The index is a guess. The router never asks a backend what it kept. This is the approach of the approximate prefix cache in llm-d's router, on bytes where that one uses tokens. The load limit in `prefix-bounded` is the capacity rule from consistent hashing with bounded loads.

## The HTTP part

- A strict parser that refuses the shapes request smuggling is made of: `Content-Length` together with `Transfer-Encoding`, repeated `Content-Length`, folded headers, a space before the colon, a bare line feed, unknown transfer codings.
- Hop-by-hop headers are dropped, `Host` and `X-Forwarded-For` are set.
- Responses are passed on as they arrive, so streamed tokens are not held back.
- Backend connections are reused. If a reused one turns out to be dead before answering, the request is sent once more on a new one.
- A request moves to another backend only if the first could not be connected to. Otherwise the client gets 502, 503 or 504.
- A client that hangs up has its backend connection closed, which tells the server to stop generating.
- A backend that fails health checks is skipped and its index forgotten.
- Shutdown finishes the requests in progress and drops idle clients.

## Results

Three llama.cpp servers (build b13810), each held to one CPU with four cache slots, serving GPT-2 (124M). The router and the load generator share a fourth CPU. Each request is one of 8 system prompts of 300 words, some more popular than others, plus 16 words of its own, and asks for 16 tokens. Requests arrive at random for 60 seconds. Every policy gets the same requests at the same times on freshly started servers. The numbers are medians over 3 seeds, leaving out the first 10 seconds of each run. TTFT is time to first token.

| rate (req/s) | policy | TTFT p50 | TTFT mean | TTFT p99 (min to max over seeds) | prompt tokens from cache | busiest backend | errors |
|---:|---|---:|---:|---:|---:|---:|---:|
| 2 | round-robin | 0.88 s | 0.76 s | 1.93 s (1.43 to 5.70) | 39% | 34% | 0 |
| 2 | least-inflight | 0.86 s | 0.70 s | 2.18 s (1.43 to 6.22) | 46% | 39% | 0 |
| 2 | prefix-greedy | 0.16 s | 0.53 s | 2.57 s (2.07 to 4.68) | 77% | 39% | 0 |
| 2 | prefix-load-aware | 0.13 s | 0.42 s | 2.52 s (2.03 to 5.22) | 79% | 39% | 0 |
| 2 | prefix-bounded | 0.17 s | 0.50 s | 1.74 s (1.67 to 4.03) | 63% | 39% | 0 |
| 3 | round-robin | 2.73 s | 3.36 s | 7.79 s (4.70 to 11.73) | 21% | 34% | 0 |
| 3 | least-inflight | 1.52 s | 1.73 s | 6.01 s (2.34 to 10.10) | 27% | 34% | 0 |
| 3 | prefix-greedy | 0.21 s | 1.93 s | 7.84 s (1.61 to 8.62) | 66% | 36% | 0 |
| 3 | prefix-load-aware | 0.16 s | 0.90 s | 4.67 s (1.54 to 5.38) | 67% | 36% | 0 |
| 3 | prefix-bounded | 0.91 s | 1.09 s | 3.66 s (2.49 to 4.98) | 42% | 35% | 0 |
| 4 | round-robin | 10.17 s | 10.39 s | 17.21 s (17.18 to 22.72) | 19% | 34% | 0 |
| 4 | least-inflight | 9.66 s | 9.56 s | 15.00 s (10.57 to 21.85) | 21% | 34% | 0 |
| 4 | prefix-greedy | 1.12 s | 4.91 s | 16.36 s (3.90 to 30.01) | 65% | 38% | 0 |
| 4 | prefix-load-aware | 2.77 s | 3.03 s | 8.15 s (3.98 to 13.74) | 52% | 43% | 0 |
| 4 | prefix-bounded | 9.16 s | 9.12 s | 13.89 s (8.32 to 20.01) | 40% | 34% | 0 |

A request whose prompt is cached gets its first token in about 0.15 seconds. One that has to read the whole prompt takes about 0.85 or more. TTFT comes in those two clumps, so the median jumps from one to the other as the hit rate crosses a half. Read the mean next to it.

- **Knowing about prefixes beats not knowing.** Every prefix policy had a lower mean wait than round-robin in all 9 combinations of load and seed.
- **`prefix-load-aware` had the lowest mean at all three loads** (0.42, 0.90 and 3.03 seconds against 0.76, 3.36 and 10.39 for round-robin). At 2 and 3 requests a second its lead over the other prefix policies is smaller than the difference between seeds.
- **At 4 requests a second the servers cannot keep up** and queues grow for the whole run. There the default, `prefix-bounded`, does much worse than the other two prefix policies.
- **The p99 does not settle anything.** The ranges across seeds overlap almost everywhere.

### One prompt far more popular than the rest

The same setup with `ZIPF=3`, which gives the top prompt most of the traffic (`results/hot-prompt.jsonl`):

| rate (req/s) | policy | TTFT p50 | TTFT mean | TTFT p99 (min to max over seeds) | prompt tokens from cache | busiest backend | errors |
|---:|---|---:|---:|---:|---:|---:|---:|
| 3 | round-robin | 0.10 s | 0.19 s | 0.93 s (0.88 to 1.05) | 86% | 34% | 0 |
| 3 | prefix-greedy | 0.26 s | 0.78 s | 2.75 s (0.88 to 3.70) | 91% | 82% | 0 |
| 3 | prefix-load-aware | 0.12 s | 0.16 s | 1.07 s (0.91 to 2.55) | 91% | 49% | 0 |
| 3 | prefix-bounded | 0.10 s | 0.17 s | 0.90 s (0.88 to 1.12) | 88% | 41% | 0 |
| 4 | round-robin | 0.15 s | 0.44 s | 3.02 s (1.80 to 3.55) | 79% | 34% | 0 |
| 4 | prefix-greedy | 0.97 s | 1.23 s | 3.77 s (2.91 to 8.67) | 93% | 82% | 0 |
| 4 | prefix-load-aware | 0.14 s | 0.21 s | 0.91 s (0.90 to 1.24) | 90% | 47% | 0 |
| 4 | prefix-bounded | 0.13 s | 0.28 s | 1.94 s (1.18 to 2.29) | 82% | 40% | 0 |

This is what a load limit is for. `prefix-greedy` sends 82% of requests to one server, which queues them while the other two have room, and it ends up with a higher mean wait than round-robin. `prefix-bounded` and `prefix-load-aware` spread the popular prompt out and stay fast. Round-robin does well here too, because a prompt that popular is soon cached on every server.

### How tight should the limit be

Different `-load-factor` values at 3 requests a second, back on the first workload (`results/load-factor.jsonl`):

| rate (req/s) | policy | TTFT p50 | TTFT mean | TTFT p99 (min to max over seeds) | prompt tokens from cache | busiest backend | errors |
|---:|---|---:|---:|---:|---:|---:|---:|
| 3 | prefix-greedy | 0.16 s | 0.62 s | 3.71 s (1.87 to 5.85) | 75% | 36% | 0 |
| 3 | prefix-bounded, factor 1.25 | 0.17 s | 0.67 s | 3.11 s (1.87 to 4.69) | 59% | 36% | 0 |
| 3 | prefix-bounded, factor 1.5 | 0.89 s | 1.05 s | 4.90 s (2.86 to 6.04) | 49% | 36% | 0 |
| 3 | prefix-bounded, factor 2 | 0.19 s | 0.81 s | 3.80 s (2.83 to 5.73) | 63% | 38% | 0 |
| 3 | prefix-bounded, factor 3 | 0.16 s | 0.60 s | 3.76 s (1.87 to 7.79) | 75% | 36% | 0 |

A tighter limit costs cache hits: 75% with no limit, 49 to 63% with factors from 1.25 to 2. What it does to the wait is lost in the noise. With three servers a factor of 3 can never turn one away, so "factor 3" and `prefix-greedy` are the same policy run twice. In one seed their mean waits were 1.97 and 0.90 seconds. Two identical runs can differ that much, which is more than most of the gaps in these tables.

So why is `prefix-bounded` still the default when `prefix-load-aware` had a lower mean at every load in both workloads? `prefix-load-aware` runs on three numbers (prefill speed, slots, cost of a queued request) that I set to suit these servers, and I have not tested what happens when they are wrong. `prefix-bounded` handled the popular prompt knowing nothing about them.

### Killing a server

The second server is killed 30 seconds in, at 2 requests a second, 395 requests per policy over 3 seeds. 6 requests failed with `round-robin` and 3 with `prefix-bounded`. All 9 were answers already streaming from the server that died, which cannot be moved. No request that arrived after the kill failed.

Two servers struggle with this load under either policy: queues grow after the kill, so the waits mostly measure the queue. `prefix-bounded` came out worse than `round-robin` in two seeds of three (whole run, median over seeds of the mean wait: 2.45 seconds against 1.37). Raw records are in `results/failover.jsonl`.

### What the proxy costs

Against a backend that answers instantly, 1 KB requests, 32 connections, the proxy held to one CPU. Medians of 3 runs of `wrk` (`results/overhead.log`):

| | requests/s | p50 | p99 |
|---|---:|---:|---:|
| no proxy | 94,946 | 0.33 ms | 0.55 ms |
| nginx | 48,392 | 0.65 ms | 1.02 ms |
| cachereverse | 18,152 | 1.67 ms | 3.61 ms |

nginx gets through 2.7 times as many. It does less per request (it does not read the prompt or keep an index), but I have not profiled how much of the gap that explains. About 55 µs of CPU per request does not matter next to the hundreds of milliseconds a model takes, and would matter in front of something fast.

### Running them

```sh
export MODEL=gpt2.gguf LLAMA_SERVER=/path/to/llama-server
experiments/route.py results/route.jsonl
experiments/summarize.py results/route.jsonl
KILL_AT=30 RATES=2 POLICIES=round-robin,prefix-bounded experiments/route.py results/failover.jsonl
ZIPF=3 RATES=3,4 POLICIES=round-robin,prefix-greedy,prefix-load-aware,prefix-bounded experiments/route.py results/hot-prompt.jsonl
experiments/load_factor.sh results/load-factor.jsonl
sh experiments/overhead.sh        # needs nginx and wrk
```

## Tests

```sh
go test ./...
CGO_ENABLED=1 go test -race ./...
go test -run '^$' -fuzz FuzzAgainstNetHTTP ./internal/http1
```

The proxy tests run real servers and clients over real TCP: streaming, connection reuse, a stale connection, hang-up, failover and recovery, a backend dying mid response, timeouts, pipelining, `Expect: 100-continue`, shutdown. The fuzzer checks one property against Go's `net/http`: whatever this parser accepts, `net/http` accepts too, with the same method, target and body, ending at the same byte. Recorded runs are in `results/`; the last fuzz run tried 4.5 million inputs without a failure.

## Bugs I found

- **A broken percent escape got through.** The fuzzer sent `0 /% HTTP/1.0`. This parser took it and `net/http` refused it. Now it is refused, and the input is kept as a regression test.
- **An idle connection counted as busy**, so shutdown would have waited on clients that were not asking for anything. I found it reading the code, before the test for it ran.
- **A shutdown test that failed now and then** was wrong itself: its wait condition could be satisfied by the first request, before the second had arrived.

## Limitations

- The router only guesses what a backend has cached.
- It counts bytes, not tokens, and only looks at `prompt` or chat messages.
- Request bodies are read whole before forwarding.
- No limit on concurrent client connections.
- No TLS, no HTTP/2.
- A client that closes only its sending side is treated as gone.
- A request that was sent to a backend is not retried elsewhere, even if nothing had come back yet.
- The measurements come from one 4 CPU cloud VM, a small model and one made-up workload. The load generator shares a CPU with the router. Three seeds of 60 seconds is a small sample.
- The retry on a stale connection can send a request twice if the backend closed it after reading the request.

## Reading

- llm-d router: [approximate prefix cache](https://github.com/llm-d/llm-d-router/tree/main/pkg/epp/framework/plugins/requesthandling/dataproducer/approximateprefix), [prefix scorer](https://github.com/llm-d/llm-d-router/tree/main/pkg/epp/framework/plugins/scheduling/scorer/prefix), [affinity filter](https://github.com/llm-d/llm-d-router/tree/main/pkg/epp/framework/plugins/scheduling/filter/prefixcacheaffinity)
- Mirrokni, Thorup, Zadimoghaddam, [Consistent Hashing with Bounded Loads](https://arxiv.org/abs/1608.01350)
- [RFC 9110](https://www.rfc-editor.org/rfc/rfc9110) (HTTP semantics) and [RFC 9112](https://www.rfc-editor.org/rfc/rfc9112) (HTTP/1.1)
