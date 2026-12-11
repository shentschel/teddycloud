# PI-11 event delivery acceptance review

The PI-11/T test checkpoint covers internal event delivery through real SQLite,
the Event Hub, and the HTTP SSE handler. Production code and workflows are
outside this checkpoint. The full F1 disposition remains open.

| Evidence | Observed result |
| --- | --- |
| Queue and subscriber admission | Exact and +1 assertions cover 128 events, 128 KiB per queue, 2 MiB global, and stream/global subscriber limits of 8/64. A separate reader continues to make progress after rejection. |
| Lifecycle and SSE | Concurrent publication, cancellation, unsubscribe, revocation and shutdown join dispatch and release recorded queue charges. Finite writer fixtures cover cancel, revoke, close, restore, error and panic. A bounded SQLite fixture verifies ordered SSE reconnect replay. |
| Real SQLite restart | Scoped replay preserves cursor and envelope bytes, box isolation and the retained import receipt. Old capabilities are revoked. |
| Post-frame process interruption | A real helper emits one committed synthetic observation through the SSE handler. After observing the complete frame, the parent kills and reaps only that child before advancing its checkpoint. Reopen preserves the frame bytes and cursor; acknowledging it advances to the restart invalidation, then an empty suffix, with no retained subscriber or queue charges. |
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

## Post-frame process-boundary evidence

`TestEventMilestonePostFrameRecovery` in
`next/backend/internal/adapters/sse/milestone_test.go` closes only the F1
post-frame/pre-checkpoint process-interruption gap. It reuses the scoped owner,
lease, barrier, report, frame-read and handler-join fixtures. SQLite's existing
process helpers are package-private; this fixture follows their test-executable,
readiness-pipe, targeted kill and reap pattern within the SSE package.

A private `t.TempDir()` SQLite database receives one synthetic committed playback
observation. The child runs the actual SSE handler against a finite pipe writer.
The parent reads the complete `id/event/data` frame including its final blank
line and a subsequent flush marker, retaining the old consumer checkpoint. The
child waits inside that flush callback after output, so orderly handler return or
owner close cannot precede the parent's kill. Only the spawned process is killed;
reaping must report signal termination before its ten-second deadline, with empty
stderr (including no child race report). A fifteen-second child test timeout and
one-second `WaitDelay` provide additional bounds; malformed output is capped at
64 KiB. No sleeps select the interruption point.

After reopening the same database, both journal replay and loopback HTTP SSE from
the old cursor reproduce the identical committed envelope, cursor and full frame.
Exactly one box-scoped restart invalidation follows, and playback is stale. Once
the consumer acknowledges the observation by using its cursor as `Last-Event-ID`,
only that restart invalidation remains. Acknowledging the invalidation exhausts
the journal suffix. Each reconnect joins its handler and releases subscribers,
queued bytes and unfinished shutdown tasks; owner close verifies those counters
again. Acknowledgement here is a consumer cursor choice, not a durable server-side
ack store or proof of device processing.

The final local runs passed under WSL2/Linux amd64, Go 1.27.1 and GCC 15.2.0,
using private ext4 temporary storage: ten uncached repetitions in 3.017 seconds
and one race run in 2.037 seconds (Go package timings). The process test is skipped
on Windows; the helper is invoked explicitly by the parent test and is otherwise
inactive. No general inherited suite, benchmark, fuzzing or live CI was rerun for
this follow-up. From `next/backend`, the exact final commands were:

```sh
export PATH="$HOME/.local/opt/go1.27.1/bin:$PATH"
export GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off CGO_ENABLED=1
compiler_root="$HOME/.local/opt/pi11-gcc-15"
export CC="$compiler_root/usr/bin/x86_64-linux-gnu-gcc-15"
export CPATH="$compiler_root/usr/include:$compiler_root/usr/include/x86_64-linux-gnu"
export LIBRARY_PATH="$compiler_root/usr/lib/x86_64-linux-gnu:/usr/lib/x86_64-linux-gnu"
export LD_LIBRARY_PATH="$compiler_root/usr/lib/x86_64-linux-gnu"
fixture_tmp=$(mktemp -d "$HOME/pi11-post-frame.XXXXXX")
trap 'rmdir "$fixture_tmp"' EXIT
export TMPDIR="$fixture_tmp"
gofmt -w internal/adapters/sse/milestone_test.go
go test ./internal/adapters/sse -run '^TestEventMilestonePostFrameRecovery$' -count=10 -timeout=180s -v
go test ./internal/adapters/sse -run '^TestEventMilestonePostFrameRecovery$' -race -count=1 -timeout=180s -v
```

Repository-root checks: `python3 scripts/check_architecture_docs.py` and
`git diff --check`. This evidence is process interruption and SQLite reopen on
local storage, not a kernel crash, power-loss durability or socket saturation.
The child pipe writer uses the process deadline rather than implementing network
write deadlines; the reopened HTTP checks use loopback only.

## Open acceptance evidence

Exact internal commit-to-enqueue and commit-to-write timestamps and a complete
timer inventory need direct instrumentation. The backpressure evidence uses
finite local fixtures and controlled writers. Real socket saturation remains
unverified. The post-frame process test above closes only that named recovery
gap; all other open F1 evidence remains open, and full F1 acceptance is not
claimed. Physical behavior and power-loss durability are outside the software
milestone.
