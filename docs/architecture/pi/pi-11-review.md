# PI-11 event delivery acceptance review

The PI-11/T test checkpoint covers internal event delivery through real SQLite,
the Event Hub, and the HTTP SSE handler. Production code and workflows are
outside this checkpoint. The full F1 disposition remains open.

| Evidence | Observed result |
| --- | --- |
| Queue and subscriber admission | Exact and +1 assertions cover 128 events, 128 KiB per queue, 2 MiB global, and stream/global subscriber limits of 8/64. A separate reader continues to make progress after rejection. |
| Lifecycle and SSE | Concurrent publication, cancellation, unsubscribe, revocation and shutdown join dispatch and release recorded queue charges. Finite writer fixtures cover cancel, revoke, close, restore, error and panic. A bounded SQLite fixture verifies ordered SSE reconnect replay. |
| Real SQLite restart | Scoped replay preserves cursor and envelope bytes, box isolation and the retained import receipt. Old capabilities are revoked. |
| Audit and rollback | Synthetic metadata is absent from emitted events, diagnostics expose counters, and a rejected transaction leaves owner and journal state unchanged. |

The focused Event Hub, SQLite and SSE cases passed ten repetitions and a separate
race pass under WSL2/Linux amd64 with Go 1.27.1 and GCC 15.2. The preceding test
checkpoint also passed the named architecture check and ten seconds of envelope
fuzzing. GitHub Actions identifies published results by the exact commit.

## Resource evidence

From the repository's `next/backend` directory:

```sh
go test ./internal/adapters/sqlite ./internal/adapters/sse -run '^$' \
  -bench '^BenchmarkEventAcceptance' -benchtime=100x -count=1 -benchmem -timeout=180s
```

Measured on WSL2/Linux amd64 with ext4 temporary storage, a Ryzen 5 3600 and
Go 1.27.1. The profiles took 52.77 seconds in total, with 100 samples per
profile. Fresh schema startup is application-cold, and replay fixtures are
warm. The operating system cache was not cleared.

| Metric | p50 / p95 / p99, ms |
| --- | --- |
| Fresh schema and validation | 154.40 / 164.21 / 165.29 |
| Reopen with 130 journal rows | 18.82 / 21.93 / 27.97 |
| Append | 4.83 / 5.11 / 5.27 |
| Append return to dequeue | 0.353 / 0.447 / 0.597 |
| SSE replay of 128 frames | 6.20 / 7.58 / 8.02 |

Append/dequeue throughput was 191.8 events/s. Queue peaks measured at fixture
boundaries were 0 B for the empty fixture, 112,854 B for 128 events, and
28,126 B for 32 events across two boxes. The benchmarks report fixture bytes,
allocation metrics and sampled process task counts.

## Open acceptance evidence

Exact internal commit-to-enqueue and commit-to-write timestamps and a complete
timer inventory need direct instrumentation. The backpressure evidence uses
finite local fixtures and controlled writers. Real socket saturation and a
process crash after frame output but before checkpoint remain unverified.
Physical behavior and power-loss durability are outside the software milestone.
