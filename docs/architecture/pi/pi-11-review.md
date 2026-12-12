# PI-11 event delivery acceptance review

The PI-11/T test checkpoint covers internal event delivery through real SQLite,
the Event Hub, and the HTTP SSE handler. The original checkpoint was test-only;
the separately authorized follow-up below adds inert-by-default internal evidence
instrumentation. The final sections record separately authorized writer and
hub callback cleanup repairs. Workflows are unchanged; full F1 remains open.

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


## Direct timing and ownership follow-up

This separately authorized evidence-only follow-up starts from
`3310afb2ade45d7c0c05ec891ae6f8e566772626` on `work/pi11-t-public`.
It changes only the allowed review, Event Hub, SQLite event seams and SSE test
or handler files. No schema, workflow, hardware, non-event behavior, public
endpoint, commit, push or live CI change is included. The published socket and
post-frame process evidence above was neither changed nor rerun.

The exact implementation/test manifest is:

| Paths (relative to `next/backend/internal`) | Change |
| --- | --- |
| `application/eventhub/evidence.go` (new) | Fixed-capacity timestamp recorder, resource counters, opt-in context and cancellation/hook observation helpers. |
| `application/eventhub/service.go`, `subscription.go`, `capability.go`, `reconcile.go` | Successful enqueue timestamp and observations at the existing scope acquisition/release points. |
| `application/eventhub/lifecycle_test.go` | Recorder bounds/default/allocations, lifecycle and reconciliation balances, stopped/running hook accounting and deterministic outstanding-revoke characterization. |
| `adapters/sqlite/content_repository.go`, `event_lifecycle.go`, `event_observation.go` | Successful Commit marker and existing event, connection cleanup, readback and owner-shutdown deadline scopes. |
| `adapters/sqlite/event_benchmark_test.go` | SQLite success/rollback/replay/close resource-accounting test; existing benchmark behavior unchanged. |
| `adapters/sse/handler.go` | Successful event Write/Flush marker and write-scope/hook counters. |
| `adapters/sse/benchmark_test.go` | Three same-event direct-timing profiles, shared by regression tests and benchmarks. |
| `adapters/sse/lifecycle_test.go` | Opt-in owner/drain fixtures and writer deadline-exit characterization. |
| `adapters/sse/slow_consumer_test.go` | Only the existing finite writer cleanup test gains accounting; socket code unchanged. |

The only documentation change is this `docs/architecture/pi/pi-11-review.md`.

### Direct observations and fixture boundaries

`eventhub/evidence.go` adds an internal, context-opt-in recorder. Ordinary
composition supplies no recorder. Each of three stages has 1,024 preallocated
slots; an overflow increments its count without allocating or overwriting.
Only monotonic `time.Time` values and fixed resource-class counters are retained.
There are no event/box identifiers, cursors, payloads, global mutable switches,
external observer callbacks, telemetry, I/O or observer locks. Timestamp/counter
operations allocate zero bytes in the recorder test. Optional context/callback
wrappers have operation-bounded lifetimes. That evidence-only checkpoint changed no transport or cancellation policy. The new exported names are confined to the Go `internal` application
package for adapter/test composition; they are not public product APIs.

The actual observation sites are:

- SQLite `withinSQLTransaction`: immediately after `sql.Tx.Commit()` succeeds,
  before collector completion, notification and deferred connection cleanup.
  A rollback/error is not recorded as a successful commit.
- Hub dispatch: immediately after the checked, charged record is appended to
  the subscription queue, before waking a reader and while the existing hub
  lock still excludes dequeue. The observation only stores a timestamp.
- SSE event-frame closure: immediately after full `Write` and successful
  `Flush` return. Admission-header flushes, heartbeats, resets, short writes
  and failed flushes are not event write observations.

`TestEventEvidenceCommitStages` and
`BenchmarkEventAcceptanceCommitStages` use the real SQLite owner, hub and SSE
handler with a cooperative finite memory writer. There is exactly one synthetic
playback report outstanding globally, one subscriber per box and no competing
fixture producer. After each flush marker, journal replay, committed envelope
and the entire canonical SSE frame must agree. Fixture ordering correlates the
three stage slots without storing identifiers in the recorder. Every sample
must satisfy strictly ordered commit < enqueue < write/flush; extra or missing
observations fail. Initialization commits are explicitly excluded by their
baseline count. The writer notification is only a wake-up mechanism, never the
timestamp oracle. Tests use four reports per profile; the benchmark uses 100.
Recorder overflow is separately tested; benchmark runs above 1,000 are rejected.

Profiles are warm after setup: empty starts with zero playback observations;
bounded starts with 128 in one box; mixed starts with 16 in each of two boxes
and measures a 3:1 report mix. Setup invalidations are additional journal rows,
not measured playback samples. Bounded means retained fixture rows, not a
saturated queue. No same-event cold-reopen or stalled-socket latency distribution
is claimed. Separate existing benchmarks below measure application-cold schema
startup/reopen and exact finite queue occupancy. The kernel-backed evidence
above remains the stalled-socket result.

Runner: WSL2 Linux `6.18.58.1-microsoft-standard-WSL2`, amd64,
AMD Ryzen 5 3600 (12 logical CPUs), Go 1.27.1, GCC 15.2.0; private ext4 temporary
storage under the WSL home directory. Tests and benchmarks ran sequentially,
without deliberately imposed external load; host load was not controlled.
OS caches were not cleared. Instrumentation overhead is included, not subtracted.
Flush is transport progress in this fixture, not network/device acknowledgement
or an SLA.

All 300 measured events passed ordering and full-frame correspondence checks.
Each cell below is p50 / p95 / p99 in milliseconds (100 samples per row).

| Profile | Commit to enqueue | Commit to successful write/flush | Enqueue to successful write/flush |
| --- | --- | --- | --- |
| Empty | 0.417 / 0.625 / 0.812 | 0.448 / 0.681 / 0.850 | 0.027 / 0.063 / 0.118 |
| Bounded, 128 retained observations | 0.441 / 0.539 / 0.566 | 0.467 / 0.582 / 0.645 | 0.026 / 0.053 / 0.074 |
| Mixed, 16 observations per box | 0.662 / 0.820 / 1.366 | 0.698 / 0.853 / 1.430 | 0.029 / 0.125 / 0.159 |

Measured full-frame totals were 88,074 / 88,500 / 88,100 bytes respectively.
The instrumented fixture reported 84,667 / 84,572 / 107,596 B/op and
1,312 / 1,333 / 1,860 allocations/op. These include the fixture's validation
reads and waits, not just production delivery or the recorder.

| Companion benchmark, 100 samples each | p50 / p95 / p99, ms | Fixture / resources |
| --- | --- | --- |
| Fresh schema/validation | 152.568 / 160.763 / 195.669 | Application-cold; 177,219 B/op, 3,410 allocs/op. |
| Reopen empty | 15.456 / 16.501 / 18.871 | 1 journal row / 651 envelope B; 141,628 B/op, 2,117 allocs/op. |
| Reopen bounded | 19.223 / 21.964 / 24.052 | 130 rows / 91,903 envelope B; 1,131,139 B/op, 9,816 allocs/op. |
| Reopen mixed | 17.415 / 18.540 / 21.082 | 35 rows / 24,549 envelope B; 461,887 B/op, 5,327 allocs/op. |
| Append, existing sequential fixture | 4.828 / 5.511 / 5.667 | 187.8 events/s; 100 events / 70,674 envelope B; 46,037 B/op, 830 allocs/op. |
| Finite queue occupancy, empty | 0.399 / 0.539 / 0.709 | Zero queued events/bytes; 30,980 B/op, 645 allocs/op. |
| Finite queue occupancy, boundary | 5.628 / 6.772 / 7.049 | 128 events / 112,854 B peak; 1,389,701 B/op, 12,190 allocs/op. |
| Finite queue occupancy, mixed | 2.157 / 2.976 / 3.262 | 32 events / 28,126 B peak; 413,780 B/op, 4,545 allocs/op. |

Queue-occupancy durations use the existing terminal replay checkpoint, not the
new exact commit clock. The existing Append-return/dequeue proxy was
0.371 / 0.502 / 0.687 ms and is not substituted for the direct measurements.
Process goroutine samples were 4 active / 3 hub-closed in the append fixture;
reopen maxima were 31 / 21 / 19, and queue-fixture maxima 27 / 11 / 14.
Those process-wide samples are descriptive only, never ownership or leak proof.
The benchmark packages completed in 40.565 s (SQLite) and 4.385 s (SSE).

### Timer, hook and task inventory

Counters record owned scopes and explicit stop/cancel/return points, not a
runtime timer-heap or process-wide goroutine census. An inherited earlier
deadline can mean that a deadline scope creates no independent runtime timer.
Each resource class is checked individually, so a summed zero cannot hide a
positive class behind a negative one.

| Owner / resource | Release or join and evidence | Disposition |
| --- | --- | --- |
| Hub lifetime context, dispatcher task and one-second ticker | Context cancellation or parent termination; ticker `Stop` precedes `h.done`; dispatch and admitted writers are joined by `Close`. `TestEventEvidenceLifecycleBalance` exercises normal, idle, cancellation, revoke, expiry, shutdown and replay error. | Balanced in bounded fixtures. |
| Subscription `NextFrame` idle timer | Deferred `Stop` on record, heartbeat, cancellation, expiry and error returns. | Balanced in lifecycle fixtures; callers must finish their reads. |
| Capability cancellation/expiry contexts | Existing cancel functions are counted exactly once; authority watcher removal or callback completion releases its hook. SQLite replay and reconciliation bindings are included. | Hub-owned transferred hooks are now joined by the combined repair below; independent caller bindings retain their own scope. |
| Subscription context `AfterFunc` | `stopWatch` prevents execution or the callback eventually returns. | Stop remains nonblocking; the hub finalizer now joins the separately retained callback ownership. |
| Dispatch replay one-second deadline and service-cancellation hook | Existing `cancel` after Replay stops the deadline. The hook remains owned until stop succeeds or callback returns. | Dispatch and nested capability-binding hooks now join before successful hub Close. |
| Reconciliation five-second deadline and capability binding | Deferred cancel/unbind on synchronous success, cancellation, revoke and reader error. | Balanced in `TestEventEvidenceReconcileBalance`; concurrent reconciliation versus shutdown remains unverified. |
| SQLite event-operation deadline, transaction connection-cleanup deadline and observation-error readback deadline | Existing deferred cancels, including `WithoutCancel` readback. `TestEventEvidenceOperationBalance` covers success, stale-report rollback, invalid/canceled/revoked replay and owner close. | Balanced; rollback emits no commit marker. |
| Hub and SQLite owner shutdown deadlines | Existing five-second scopes are canceled on return; owner-close instrumentation follows its recorder even though its context starts from Background. | Balanced in owner-close and finite writer fixtures. |
| SSE admitted writer task, per-write scope and cancellation hook | Existing release and writer wait group; callback completion is observed before its existing join channel closes, including errors and panic. | Balanced at write return; logical scope balance does not prove a transport deadline was cleared. |
| SSE response-controller deadline | Installed before each write; cleanup now attempts clearing on every exit after stopping/joining the interrupt hook. | Writer-only repair below closes the missed-cleanup finding; clear failures remain explicit failures, not proof of physical release. |
| Lifecycle gate / caller and fixture scopes | Gate uses context/channel waits, not an additional timer. Caller-owned admission/reconciliation, DB-internal tasks and test watchdogs are not hub writer ownership. Test contexts, poll tickers, channels and handler workers have explicit cancellation/stops/joins. | Not a claim that arbitrary concurrent caller operations or runtime-internal timers are joined by `Service.Close`. |

`TestEventLifecycleFiniteWriterCleanup` reuses its finite writer for cancel,
revoke, close, restore, error and panic, now with opt-in resource balances.
Its separate bounded fixture drain waits for pending callbacks after hub/handler
completion and then asserts every acquired/released count, plus existing zero
queue/subscriber/shutdown diagnostics. The restored owner remains a separate
fixture; the recorded balance belongs to the original owner. This establishes
eventual fixture cleanup, not zero ownership at the instant `Close` returns.
The socket fixture in the same file is unchanged. The combined repair below adds
a direct post-Close oracle without a fixture drain.

### Evidence checkpoint and current acceptance mapping

At base 5042ea5f, the former
`TestEventEvidenceShutdownOutstandingRevoke` proved that successful Close could
precede a transferred callback. The combined repair below replaces it with
`TestEventEvidenceShutdownRevokeJoin`: the same held callback now requires
incomplete shutdown until its actual completion. The earlier failed writer-clear
characterization is likewise replaced by positive cleanup/error assertions.

| Requirement | Current scoped disposition |
| --- | --- |
| D8 / plan T direct commit-to-enqueue and commit-to-write distributions | Historical same-event measurements above are retained with their source checkpoint and profiles; no benchmark was rerun for the repair. |
| D6 / plan T ownership inventory and bounded cleanup evidence | Inventory covers server-owned versus caller-owned scopes. New tests assert immediate post-Close balances for admitted work, with no fixture drain. |
| F1 hub-owned callbacks/ticker/writers/queues/subscriptions on successful shutdown | Scoped gap repaired by callback ownership and the dispatcher completion fence; canceled/expired calls fail while work remains, and retry succeeds only after completion. |
| Writer deadline cleanup | Post-hook clearing is attempted after every successful installation. A refused clear remains an explicit failure/unconfirmed deadline, never asserted as physical release. |
| Full F1 | Not accepted beyond the stated scope; independent caller operations, unmeasured latency profiles and physical/transport limitations remain. |

### Verification and reproduction

The selected tests passed ten uncached repetitions and one race run. Go package
times were:

| Package | count=10 | race, count=1 |
| --- | --- | --- |
| Event Hub | 0.560 s | 1.101 s |
| SQLite | 5.470 s | 2.376 s |
| SSE | 29.625 s | 10.787 s |

These runs include the new instrumentation cases, existing hub lifecycle races
and the finite SSE cleanup matrix. The architecture package passed in 3.195 s.
Gofmt, the 114-document checker and Windows Git whitespace checks passed.
The subsequent recorder-test consolidation into the existing lifecycle test file
was rechecked for Event Hub with the same repetition/race settings.
No socket/process case, fuzz campaign, full inherited matrix or live CI was run.

From `next/backend`, in WSL:

```sh
export PATH="$HOME/.local/opt/go1.27.1/bin:$PATH"
export GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off CGO_ENABLED=1
compiler_root="$HOME/.local/opt/pi11-gcc-15"
export CC="$compiler_root/usr/bin/x86_64-linux-gnu-gcc-15"
export CPATH="$compiler_root/usr/include:$compiler_root/usr/include/x86_64-linux-gnu"
export LIBRARY_PATH="$compiler_root/usr/lib/x86_64-linux-gnu:/usr/lib/x86_64-linux-gnu"
export LD_LIBRARY_PATH="$compiler_root/usr/lib/x86_64-linux-gnu"
fixture_tmp=$(mktemp -d "$HOME/pi11-evidence.XXXXXX")
trap 'rmdir "$fixture_tmp"' EXIT
export TMPDIR="$fixture_tmp"

gofmt -w internal/application/eventhub/{service,subscription,capability,reconcile,evidence,lifecycle_test}.go \
  internal/adapters/sqlite/{content_repository,event_lifecycle,event_observation,event_benchmark_test}.go \
  internal/adapters/sse/{handler,benchmark_test,lifecycle_test,slow_consumer_test}.go
cases='^(TestEventEvidence.*|TestEventLifecycleFiniteWriterCleanup|TestEventLifecycle|TestEventLifecycleWriterRelease|TestEventLifecyclePublicationInFlight|TestEventLifecycleConcurrentWriterRelease|TestEventLifecycleContextBounds)$'
go test ./internal/application/eventhub ./internal/adapters/sqlite ./internal/adapters/sse \
  -run "$cases" -count=10 -timeout=180s
go test ./internal/application/eventhub ./internal/adapters/sqlite ./internal/adapters/sse \
  -run "$cases" -race -count=1 -timeout=180s
go test ./internal/adapters/sqlite ./internal/adapters/sse -run '^$' \
  -bench '^BenchmarkEventAcceptance(FreshSchema|ReopenValidation|QueueOccupancy|AppendDelivery|CommitStages)$' \
  -benchtime=100x -count=1 -benchmem -timeout=180s
go test ./internal/architecture -count=1 -timeout=90s
```

At the repository root, `PYTHONDONTWRITEBYTECODE=1 python3
scripts/check_architecture_docs.py` checks 114 architecture documents.
Run `git diff --check` with Windows Git for this Windows-created worktree,
using `git -c safe.directory="$repo" diff --check` when the execution account
differs from the owner. WSL Git cannot resolve the existing Windows-absolute
worktree metadata; that initial command failed without altering metadata.
The Windows Git check is the authoritative whitespace result.


## Writer deadline ownership repair

This separately authorized runtime repair starts from clean
`5042ea5fa2dadae69372137dfa77d3a0ed6de4b0`. It changes only
`next/backend/internal/adapters/sse/handler.go`,
`next/backend/internal/adapters/sse/lifecycle_test.go`, and this review.

After a successful deadline installation, `writeFrame` now always attempts
`SetWriteDeadline(time.Time{})` in its existing deferred cleanup, after stopping
or joining the cancellation hook. This covers successful writes, short writes,
write/flush errors, rejected or canceled checks, request cancellation and
unwinding a write/check panic. The hook cannot tighten the deadline after cleanup.
The existing five-second operation deadline and callback join are unchanged.

A primary error retains its original identity even when clearing also fails.
If no primary error exists, a clear failure is returned. A write/check panic
continues to propagate, including when clearing returns an error. Pre-canceled
calls and failed installations still return before admitting a write or owning
a successfully installed deadline. There is one cleanup attempt, no retry,
extended timeout or new background work. If the controller rejects clearing,
physical release cannot be guaranteed; the operation reports failure or
propagates its original failure/panic, rather than claiming successful cleanup.

`TestEventEvidenceWriteExit` replaces the earlier defect characterization with
22 positive, bounded cases: eleven exits, each with successful and failed clear.
It checks actual stored deadline state, exact primary-error precedence, panic
identity, no write after check rejection, scope/hook balance, and completed
cancellation-hook ownership at the instant clearing is attempted. The cancel
case uses channels to force an already-started hook; watchdogs only bound failure.

`TestEventWriterDeadlineClearFailureStopsHandler` uses real SQLite and the
actual handler with two committed events. A controller rejecting the first
event's cleanup must end the handler after exactly that complete frame, with
no second event, reset or retry, and zero remaining queue/subscriber counters.
The existing partial-write/replay and blocked-writer fixtures now additionally
assert cleared deadline state after return; their finite bounds, natural
five-second timeout, cancellation, revoke and shutdown behavior are preserved.
The existing finite writer matrix remains unchanged and is included in validation.

This writer-only checkpoint closes the missed deadline-cleanup finding for
controllers that honor clearing, with explicit failure coverage when they do not.
The combined repair below supplies the separately authorized callback join and
an additional unconfirmed-deadline counter. Neither checkpoint claims full F1
or physical transport release after a refused clear.

The preserved writer-only runs passed ten uncached repetitions in 70.075 s and one race run in 13.560 s under WSL2/Linux amd64, Go 1.27.1/GCC 15.2.0 and private ext4 temporary storage. These are the completed package results from the writer repair before resuming the combined shutdown work; the matrix is not rerun here.

Reproduce in `next/backend` with the Go 1.27.1/GCC 15.2 offline exports from
the preceding reproduction section:

```sh
fixture_tmp=$(mktemp -d "$HOME/pi11-writer-tests.XXXXXX")
trap 'rmdir "$fixture_tmp"' EXIT
export TMPDIR="$fixture_tmp"
gofmt -w internal/adapters/sse/handler.go internal/adapters/sse/lifecycle_test.go
cases='^(TestEventEvidenceWriteExit|TestEventWriterDeadlineClearFailureStopsHandler|TestEventLifecyclePartialReplay|TestEventLifecycleBlockedWriter|TestEventLifecycleFiniteWriterCleanup)$'
go test ./internal/adapters/sse -run "$cases" -count=10 -timeout=180s
go test ./internal/adapters/sse -run "$cases" -race -count=1 -timeout=180s
```

At the repository root: `PYTHONDONTWRITEBYTECODE=1 python3
scripts/check_architecture_docs.py`, followed by Windows Git
`git -c safe.directory="$repo" diff --check`. The latter uses the existing
Windows-created worktree metadata; no Git configuration is changed.


## Combined hub callback and writer ownership repair

This patch is based on `5042ea5fa2dadae69372137dfa77d3a0ed6de4b0`.
It preserves the completed writer repair above and adds only the separately
authorized hub callback repair. The exact changed paths are:

| Path relative to `next/backend/internal`, except this review | Change |
| --- | --- |
| `application/eventhub/capability.go` | Private callback owner with a sealed registration gate and wait group; capability watchers retain ownership after transfer by Revoke until callback return. |
| `application/eventhub/service.go` | Bind the service and admitted subscription contexts to that owner; join after dispatch and writers, outside the hub lock; prevent a late timed-out caller from restoring a stale unfinished count. |
| `application/eventhub/subscription.go` | Document nonblocking unregister/stop under the existing lock; queue clearing and removal behavior are unchanged. |
| `application/eventhub/evidence.go` | AfterFunc registration/completion follows the callback owner; add a separate deadline counter released only after a successful controller clear. |
| `application/eventhub/lifecycle_test.go` | Replace the outstanding-revoke characterization with positive joins, bounded close errors and retry; cover owned AfterFuncs, nested replay binding, idempotent removal and sealing; require immediate balances without a post-close drain. |
| `adapters/sse/handler.go` | Preserve unconditional post-join deadline cleanup and primary-error semantics; distinguish confirmed clear from logical writer-scope completion. |
| `adapters/sse/lifecycle_test.go` | Preserve the verified writer cases; add real SQLite/hub/handler shutdown evidence for successful and rejected deadline clears. |
| `docs/architecture/pi/pi-11-review.md` | Source correlation, combined acceptance disposition, ownership boundaries and exact verification results. |

### Ownership and bounded shutdown

Callback joining is active without an Evidence recorder; only measurements are
opt-in. Only admitted subscription/service contexts carry the private owner. Their
authority watches, subscription cancellation callbacks and dispatch interruption
hooks acquire ownership before registration. Capability bindings made inside a
dispatch Replay inherit the same owner, including the binding used by SQLite.
Unregister and stop remain idempotent and nonblocking: a pending registration
releases once; a transferred/running callback releases only after its body
returns. No callback waits for itself or joins under the hub/authority lock.
Evidence release precedes owner completion, so it is visible at the join fence.

Shutdown still closes admission and subscriptions under the existing hub lock,
cancels the service, and waits with the existing caller/five-second bound.
The dispatch ticker stops on loop exit. Dispatch calls finish and cancel their
operation deadline; writer ownership joins before the callback owner seals
further registration and waits. The finalizer waits outside `h.mu`; it creates
no waiter goroutine and retains no callback list. Only then are the final
diagnostic state and `h.done` published. A canceled or expired Close while work
remains returns `ErrShutdownIncomplete`, without abandoning ownership. A final
retry can succeed after that work actually finishes. Concurrent Close callers
share this completion fence. Normal stream errors and deadlines are unchanged.

`TestEventEvidenceShutdownRevokeJoin` retains the original scheduler gate
outside every production lock. It now requires canceled, already-expired and
actively expiring Close calls to fail while the transferred callback is held.
It checks repeated unregister/stop, concurrent successful Close callers and a
final retry after releasing the gate. `TestEventEvidenceShutdownAfterFuncJoin`
applies that same ownership oracle to subscription/dispatch AfterFunc registrations.
`TestEventEvidenceShutdownReplayBindingJoin` additionally holds the revocation
callback of a real capability Bind inside dispatch Replay: finishing Replay
alone must not let shutdown succeed. The pending-callback test checks exact-once
release and rejection after sealing. Existing concurrent writer-release coverage
is included narrowly, without rerunning the complete earlier acceptance matrix.

`TestEventEvidenceLifecycleBalance` now checks all resource classes immediately
after successful Close, without the former fixture drain. Normal delivery, idle,
cancel, revoke, expiry, shutdown and replay-error paths remain bounded.
`TestEventEvidenceShutdownWriterOwnership` uses real SQLite and the actual
handler/owner Close. Header and event deadlines are both confirmed cleared in
its success case, with zero callbacks, ticker, writer, queue/subscriber counters
and deadline ownership. In its clear-failure case, the same tasks join but one
deadline remains explicitly unconfirmed; original failure behavior stops the
handler. Neither a completed writer scope nor a successful hub Close is used to
assert that an arbitrary response controller or outer server released transport
resources after refusing a clear.

### Scope boundary and remaining F1 limits

The join covers hub-owned callbacks and admitted transport tasks. Caller-owned
Close watchdogs, an independent initial Subscribe admission/Bind, a standalone
Reconcile call and a standalone NextFrame caller remain synchronous caller
scopes; they do not become hub-owned merely by sharing an evidence recorder.
An admitted SSE writer owns its NextFrame idle timer until return and is joined,
so that timer is covered in the transport path. The lifecycle gate itself uses
context/channel waits rather than a new timer. Arbitrary external server,
connection and Go-runtime timer internals are not counted as hub tasks.

The two scoped defects are repaired: the callback counterexample no longer
permits successful Close, and every successfully installed writer deadline is
subject to post-hook cleanup with preserved failure/panic semantics. A rejected
transport clear is explicitly a failure with unconfirmed deadline ownership,
not a fabricated zero. Full F1 is still not claimed: concurrent independent
caller scopes, unmeasured latency profiles and the previously stated physical/
transport limitations remain outside this bounded patch.

### Source correlation and verification

The timing fixture sources `adapters/sqlite/event_benchmark_test.go` and
`adapters/sse/benchmark_test.go` were last changed in base
`5042ea5fa2dadae69372137dfa77d3a0ed6de4b0` and are unchanged by this patch.
The successful Commit, enqueue and Write/Flush observation sites and the
historical profiles above are retained. Those distributions describe the
evidence checkpoint, not a new performance measurement of this runtime repair.
The preserved writer matrix passed count=10 in 70.075 s and race count=1 in
13.560 s before resumption; its original cleanup/error assertions are unchanged.
Neither that matrix nor the published socket/process or benchmark matrix was
duplicated.

The new/changed shutdown selection passed under WSL2/Linux amd64, Go 1.27.1,
GCC 15.2.0 and private ext4 temporary storage:

| Package | Uncached count=10 | Race count=1 |
| --- | --- | --- |
| Event Hub | 1.398 s | 1.178 s |
| SSE | 3.447 s | 2.307 s |

The separately adapted AfterFunc ownership unit passed count=10 in 0.007 s and race count=1 in 1.017 s. The architecture package passed in 3.216 s; the documentation checker checked 114 documents. Gofmt and Windows Git diff --check passed. Only the eight authorized paths are modified; base HEAD is unchanged.

From `next/backend`, with the same Go/GCC/offline exports shown above:

```sh
fixture_tmp=$(mktemp -d "$HOME/pi11-shutdown-tests.XXXXXX")
trap 'rmdir "$fixture_tmp"' EXIT
export TMPDIR="$fixture_tmp"
gofmt -w internal/application/eventhub/{service,subscription,capability,evidence,lifecycle_test}.go \
  internal/adapters/sse/{handler,lifecycle_test}.go
cases='^(TestEventEvidence(LifecycleBalance|Shutdown.*|PendingCallbackRelease)|TestEventLifecycleConcurrentWriterRelease)$'
go test ./internal/application/eventhub ./internal/adapters/sse -run "$cases" -count=10 -timeout=180s
go test ./internal/application/eventhub ./internal/adapters/sse -run "$cases" -race -count=1 -timeout=180s
go test ./internal/application/eventhub -run '^TestEventEvidenceAfterFuncOwnership$' -count=10 -timeout=90s
go test ./internal/application/eventhub -run '^TestEventEvidenceAfterFuncOwnership$' -race -count=1 -timeout=90s
go test ./internal/architecture -count=1 -timeout=90s
```

Repository-root checks are `PYTHONDONTWRITEBYTECODE=1 python3
scripts/check_architecture_docs.py` and Windows Git
`git -c safe.directory="$repo" diff --check`. The latter avoids the existing
Windows-absolute worktree metadata limitation in WSL Git. No schema, workflow,
hardware, unapproved file, commit, push or live CI change is included.

## Open acceptance evidence

The scoped writer-cleanup and hub-owned callback-join defects are repaired.
The historical timing profiles and published socket/process evidence retain
their original source and fixture limits. Independent caller-operation shutdown,
unmeasured cold/stalled same-event latency and arbitrary server/transport cleanup
after a failed clear are not proved by this patch. Physical behavior and
power-loss durability remain outside the software evidence. Full F1 is not claimed.
