| rate (req/s) | policy | TTFT p50 | TTFT mean | TTFT p99 (min to max over seeds) | prompt tokens from cache | busiest backend | errors |
|---:|---|---:|---:|---:|---:|---:|---:|
| 3 | prefix-greedy | 0.16 s | 0.62 s | 3.71 s (1.87 to 5.85) | 75% | 36% | 0 |
| 3 | prefix-bounded, factor 1.25 | 0.17 s | 0.67 s | 3.11 s (1.87 to 4.69) | 59% | 36% | 0 |
| 3 | prefix-bounded, factor 1.5 | 0.89 s | 1.05 s | 4.90 s (2.86 to 6.04) | 49% | 36% | 0 |
| 3 | prefix-bounded, factor 2 | 0.19 s | 0.81 s | 3.80 s (2.83 to 5.73) | 63% | 38% | 0 |
| 3 | prefix-bounded, factor 3 | 0.16 s | 0.60 s | 3.76 s (1.87 to 7.79) | 75% | 36% | 0 |
