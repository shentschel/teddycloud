# PI-11 event delivery acceptance review

The PI-11/T test checkpoint covers internal event delivery through real SQLite,
the Event Hub, and the HTTP SSE handler. Production code and workflows are
outside this checkpoint. The full F1 disposition remains open.

| Evidence | Observed result |
| --- | --- |
| Queue and subscriber admission | Exact and +1 assertions cover 128 events, 128 KiB per queue, 2 MiB global, and stream/global subscriber limits of 8/64. A separate reader continues to make progress after rejection. |
| Lifecycle and SSE | Concurrent publication, cancellation, unsubscribe, revocation and shutdown join dispatch and release recorded queue charges. Finite writer fixtures cover cancel, revoke, close, restore, error and panic. A bounded SQLite fixture verifies ordered SSE reconnect replay. |
| Private socket backpressure | A single kernel-backed Unix stream connection per case reaches an observable partial prefill timeout. The actual SSE handler then encounters a socket deadline under natural expiry, request cancellation and owner close; an independent box commits and delivers before that write returns. Handler/reader joins and zero remaining subscriber/queue/shutdown counters are asserted. |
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

## Private socket backpressure evidence

`TestEventSlowConsumerSocket` in
`next/backend/internal/adapters/sse/slow_consumer_test.go` adds the missing
kernel-backed transport evidence for D6 and the F1 slow-consumer/lifecycle
families. It reuses the real SQLite owner, synthetic leases/reports, scoped
barriers, exact frame encoder, finite acceptance sink and handler-join helper.
Only that test file and this review changed; no lifecycle test, runtime,
workflow or dependency changes were needed.

Each of the three serial cases (`deadline`, `cancel`, `close`) uses one private
Unix stream connection under a temporary directory. Its listener closes after
accept; no network interface or external service is involved. The fixture asks
for 1 KiB send/receive buffers, but does not assume the kernel honors those sizes
exactly. A reader acknowledges readiness and waits on a channel gate. One fixed
32 KiB synthetic seed write with a 100 ms deadline must return a partial write
and `os.ErrDeadlineExceeded`. All observed runs accepted 4,480 bytes. There is no
prefill retry loop, event padding, traffic generator or resource exhaustion test.

Two ordinary SQLite observations leave one frame in flight and exactly the second
frame's canonical byte charge queued. With the socket reader still gated, another
box commits one observation and the actual handler delivers its byte-identical
frame to the existing finite in-memory sink. The socket write must still be
outstanding after that progress. Its eventual result must be one zero-byte write
with `os.ErrDeadlineExceeded` and `net.Error.Timeout()`, with no subsequent reset
write. Natural expiry uses the handler's unchanged five-second deadline;
cancellation and owner close exercise its deadline-interruption callback. Owner
close must succeed within a one-second context, so waiting for normal frame
expiry cannot satisfy that case. The twelve-second request watchdog cannot
account for the deadline/close outcomes.

Before opening the read gate, the handler must join and diagnostics must report
zero active subscribers, queued bytes and unfinished shutdown tasks, with no
queue-overflow disconnect. Hub close also joins writer ownership and checks the
zero counters again. Only then does the reader drain and compare the accepted
seed bytes and join. Cleanup closes both endpoints and releases the gate on
failure. Socket errors and channel handshakes are the oracles, not sleep-based
assumptions about a stalled writer.

Local verification used WSL2/Linux amd64, Go 1.27.1, GCC 15.2.0 and private tmpfs
temporary storage. Ten uncached repetitions passed all 30 cases in 53.731 seconds;
the separate race run passed all three cases in 7.996 seconds (Go package times).
From `next/backend`, use the Go/GCC and offline environment exports in the
preceding section, with this temporary-directory setup and these exact commands:

```sh
fixture_tmp=$(mktemp -d /tmp/pi11-socket.XXXXXX)
trap 'rmdir "$fixture_tmp"' EXIT
export TMPDIR="$fixture_tmp"
gofmt -w internal/adapters/sse/slow_consumer_test.go
go test ./internal/adapters/sse -run '^TestEventSlowConsumerSocket$' -count=10 -timeout=180s
go test ./internal/adapters/sse -run '^TestEventSlowConsumerSocket$' -race -count=1 -timeout=180s
```

Repository-root checks passed: `PYTHONDONTWRITEBYTECODE=1 python3
scripts/check_architecture_docs.py` checked 114 documents; `git diff --check`
reported no whitespace errors. The changed Go file is gofmt-clean.

The fixture runs on Linux and explicitly skips other operating systems. Body
writes and deadlines go directly to the real socket; HTTP headers and flush are
inert in this test adapter. It therefore establishes local kernel backpressure
and handler ownership cleanup, not TCP window behavior, net/http server buffering,
proxy behavior or a production transport SLA. Queue-limit and reconnect evidence
remain supplied by the existing controlled fixtures. No broad test matrix,
benchmark, fuzz run, commit, push or live CI is part of this follow-up.

## Open acceptance evidence

Exact internal commit-to-enqueue and commit-to-write timestamps and a complete
timer ownership inventory need direct instrumentation and remain explicitly open.
The private socket test closes only the bounded local kernel-backpressure gap;
it does not replace queue-limit evidence or prove complete timer release. The
post-frame process test closes only its named recovery gap. All other open F1
evidence remains open, and full F1 acceptance is not claimed. Physical behavior
and power-loss durability are outside the software milestone.
