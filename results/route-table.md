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
