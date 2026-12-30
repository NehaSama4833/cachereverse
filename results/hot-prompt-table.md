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
