# Shared ingestion batches

External OTLP traces, logs and metrics share one bounded ingestion coordinator. It
collects exports for at most one second from the oldest queued export, then
processes them through the existing DuckDB columnar appenders and flushes the
group. Continuous arrivals do not reset the deadline. The collection window
does not include processing time or time waiting behind an executing batch.

Groups flush early at 4,096 signal records, 4 MiB of protobuf payload, or the
request limit. An export larger than a group target runs alone; exports are
not split at admission. The existing 4,096-row per-table appender threshold
and 200 ms storage backstop still bound writes during large exports.
Authenticated self-telemetry exports use a separate bounded coordinator and
trigger an immediate group flush, so sequential local trace exports cannot
accumulate a one-second delay apiece or wait behind external post-commit
diagnostics. Both coordinators use the same synchronized storage appenders and
failure barriers. External exports retain their order relative to each other.

There is a Go loop calling `AppendRow`, but no SQL INSERT per telemetry record.
Spans, events, links, logs and metric points use the five pinned appenders.
Lower-volume metadata operations, such as metric-series registration, still
use typed GORM Gen operations.

## Admission and acknowledgments

Queued and executing exports together are limited to 256 requests and 64 MiB
of protobuf payload. This is a payload accounting limit, not an exact heap
limit: decoded pdata, HTTP bodies and deferred notifications have overhead.
The internal self-telemetry coordinator has its own 256-request, 64 MiB bound.
The existing HTTP body and gRPC message limits also apply before admission.
During a physical retention swap the coordinator waits up to five minutes
for the write gate while keeping requests charged against both limits.
Cancellation releases unstarted work. Shutdown and prolonged maintenance
retain retryable responses. Hard storage caps still apply.

Metric ingestion registers fresh identities in chunks of up to 256 points
before appending them. After a successful flush, a single background worker
evaluates cardinality history. Its 4,096 queued diagnostics carry stream
identities only. Overflow skips a diagnostic until a later evaluation and
does not discard metric points. Shutdown cancels the active cardinality
query and skips pending diagnostics while draining accepted telemetry writes.

Admission overflow returns retryable HTTP 503 or gRPC RESOURCE_EXHAUSTED.
Shutdown rejection returns HTTP 503 or gRPC UNAVAILABLE. HTTP responses supply
a one-second Retry-After; gRPC queue exhaustion includes RetryInfo so exporters
can distinguish recoverable pressure from a permanent message-size failure,
following the [OTLP retry contract](https://opentelemetry.io/docs/specs/otlp/#failures).

Each coordinator owns its processing; exporters waiting for its flush do not
hold a separate processing semaphore.
Cancellation removes work immediately until its processing callback starts,
including work already selected into a group behind a slower export. Once a
callback starts, it retains ownership of pdata until completion so a canceled
exporter cannot reuse records while storage is reading them. Session identity
is captured at admission, so a session switch during collection does not
reassign queued telemetry.

An export receives success only after its shared flush succeeds. Background
and threshold failures remain observable at the acknowledgment barrier, even
if another explicit storage flush has already observed the error. Because
appenders can invalidate earlier buffered rows after a failure, any processing
write failure rejects the entire group conservatively. Tables and exports are
not one atomic transaction: retries can duplicate partially persisted data.
The queue is in memory; there is no early acknowledgment or durable spool.
Storage-full, admission, shutdown, and write-barrier errors use retryable HTTP
503 or gRPC statuses. Unexpected errors outside those paths can still return
HTTP 500 or a gRPC error without an explicit retry signal; exporter behavior for
those errors depends on its configuration and may require operator replay.

Trace-level sampling makes its decision over the spans for each trace present
in the shared batch. Retained spans, events and links are flushed before the
batch is acknowledged. Spans arriving in later batches are decided separately,
so a later N+1 or slow-trace finding cannot recover a previously sampled-out
fragment. A full trace buffer returns a retryable error instead of silently
discarding the overflow.
If a timer-triggered buffer flush fails, it is logged immediately and its
first error is also returned during pipeline shutdown; the in-memory buffer is
not a durable retry queue.

## Visibility and lifecycle

Foreground span/log events, linting, detector scheduling and accepted counters
are deferred until the shared flush succeeds. Derived live-state notifications
are coalesced to one per successful group. Ingestion tracing includes the shared
flush before ending request ingestion spans. Self telemetry retains its quiet
path without recursive instrumentation.

Shutdown first rejects new external exports and stops waiting for collection
windows, then stops the retention workers and flushes self telemetry while its
receiver is available. This lets sequential self-trace exports drain promptly.
The periodic drop-counter writer stops with the background workers before the
database is closed; shutdown writes its final counters afterward.
Only self exports
carrying the internal token bypass the shutdown admission check. It stops OTLP
listeners and drains their in-flight requests, closes the coordinator, drains
queued diagnostic work, runs final retention and closes storage. Storage keeps
its existing exclusive maintenance and reserved-connection rules; batching
does not bypass them. Self-export, appender, retention and database-close errors
are returned from shutdown rather than silently discarded.
Appender recreation also reports native close and reopen errors through the
active flush barrier. Concurrent batcher close callers wait for the same close
operation and receive its result.
Native regressions exercise a constraint failure while an appender is being
recreated, a missing table during reopening, and concurrent close callers;
the first two remain visible even if another flush observes the failure first.

Successful acknowledgments cover records retained by configured sampling and
rate limits after DuckDB's flush succeeds. A failed or interrupted export may
have partially persisted; retrying it can duplicate records. SIGKILL or power
loss cannot flush memory still in flight. Recovery of already committed data
depends on DuckDB and the underlying storage system.
Shutdown waits for queued work and database maintenance without a fixed upper
bound. Configure the container or service stop grace period for the workload;
an orchestrator that escalates to SIGKILL can interrupt that drain.

Physical retention rewrites exclude ingestion while the database is copied and
swapped. A group already writing completes its flush first; new groups receive
retryable overload responses until the swap finishes. The exporter must retry
unacknowledged requests. A successful acknowledgment is still issued only
after the storage flush; there is no fixed bound on the total retry period.

At most 1,024 distinct traces wait in each of the debounce and detector queues.
Two detector workers process the queue. When capacity is exhausted, ingestion
waits for analysis capacity; this can delay acknowledgments and require clients
to retry on timeout. `spaniel.detector.queue.depth` exposes queue occupancy.
The `spaniel.detector.queue.high_water` and
`spaniel.detector.debounce.high_water` gauges retain the maximum depths since
startup, including peaks between self-telemetry collection intervals.
Workers read up to 16 traces from the same session in one storage query, then
analyze each trace separately while serializing overlapping analyses. Timeout
finding reconciliation is grouped for traces whose analyses succeeded.
Trace analysis is not durable work: a database read or finding-write failure is
logged and is not retried after restart. Per-span lint work uses a bounded
queue and two workers. When the queue fills, ingestion waits for capacity;
graceful pipeline shutdown drains the queue. `spaniel.lint.queue.depth` counts
waiting tasks, including blocked admissions, and `spaniel.lint.queue.high_water`
records its peak. Lint work is not durable across a process crash, and individual
lint database writes can still fail.

The existing queue depth/capacity instruments describe the external queue;
`spaniel.ingest.self.queue.depth`, `.high_water`, and `.bytes` describe the
separate self-telemetry lane. `spaniel.ingest.queue.bytes` includes queued and
executing external protobuf
payloads. `spaniel.ingest.batch.exports` and `spaniel.ingest.batch.bytes` measure
shared group size; `spaniel.storage.flush.rows` measures actual appender flushes.
`spaniel.ingest.self.duration` distinguishes `trace_export`, `queue`, `write`,
and `flush` using the indexed `operation` dimension and bounded result labels.
These observations can locate
future self-export delays; they do not retroactively identify where the earlier
Windows requests spent their time.

## Verification

Run `make test-ingest-batching` for focused race coverage and
`make test-extensive` for the complete backend/race/frontend/browser suite.
The focused suite covers coalescing, timer/row/byte triggers, continuous traffic,
capacity limits, queued/selected cancellation, shutdown, shared failures,
background failure visibility, mixed-signal persistence across reopening, and
maintenance/reader contention.

Live qualification compares isolated baseline/candidate collectors, checks
exact spans/events/links/logs/metric counts, exercises retryable overload and
sustained traffic alongside dashboard reads, drains pending exports on shutdown,
rechecks persisted records after restart, and verifies browser updates without
a manual reload. Measurements are workload-specific, not latency guarantees.

## CPU investigation on 2026-12-10

These candidate measurements predate the bounded lint queue. A later
instrumented 15,000-span burst found that the earlier two-slot linter skipped
14,975 lint tasks, so its CPU numbers do not demonstrate equivalent diagnostic
coverage. Its detector queue high-water metrics also remained at zero because
an earlier metrics registration reported stale state after provider setup. Both
issues have focused regressions and were exercised again in the later run below.

On 2026-12-13, a Windows executable was limited to one CPU and run at
below-normal priority on the shared workstation. A warning-heavy 5,000-span
run at a nominal 100 spans/s acknowledged all 50 exports in 212 seconds before
grouping lint writes; its lint queue reached the 1,024-item bound and was still
draining over a minute after the last acknowledgment. Grouped lint writes
acknowledged the same number of exports in 50 seconds and retained all 5,000
warnings and notifications. In a later run with detector instrumentation
grouped and authenticated self exports prioritized, 5,000 spans completed in
50.42 seconds; its sampled peak was 48.44% of one core, and five consecutive
samples below 5% began about 20.5 seconds after the last response. Seven self
spans reported export errors during that phase.

The same final executable then accepted 15,000 spans at a nominal 500 spans/s
in 30 seconds, peaked at 78.12% of one core, and reached five consecutive
samples below 5% about 11.1 seconds after the last response. The detector queue
and debounce high-water marks across the two phases were 574 and 576; lint
high-water was 1,027, including tasks in worker handoff and blocked admission.
After shutdown and reopening, the database held all 20,000 fixture spans,
10,000 traces, 20,000 expected warnings, and 20,000 notifications. There were
no additional self-span export errors during the burst. These are single shared-
host observations with CPU affinity and lower scheduling priority, not a
controlled comparison with the original unrestricted Linux process.

A later fresh-database Windows repeat of the mixed 5,000-span normal workload
reproduced self-export deadlines: all 50 external exports succeeded in 121.86
seconds, and 10 self spans were dropped with exporter errors. The lint queue
reached its bound. A regression then demonstrated that an external post-flush
diagnostic callback can block the sole coordinator and time out a self export;
the separate self lane passes that regression. With the lane, another fresh
repeat accepted all 50 exports in 59.05 seconds and reached sustained idle in
1.65 seconds, but still dropped four self spans with exporter deadlines. The
remaining deadlines were not explained by that regression and are unresolved.
The shared host and lower process priority make the two timings observations,
not a controlled estimate of the lane's effect.

A third fresh repeat with queue gauges accepted all 50 exports in 50.05 seconds,
with a 56.3% one-core CPU peak, sustained idle after 3.29 seconds, no logged
self-export errors, and a self-queue high-water mark of three. A concurrent
goroutine snapshot showed a self flush waiting for the shared appender while
an external group flushed; the preceding deadline errors remain unexplained.
The earlier error run's drain profile also sampled the self flush inside
DuckDB's appender, but Windows CGO sampling includes blocking time and cannot
establish how long that individual export was blocked or prove the cause.
A controlled gRPC regression holds a self export at its storage barrier until
the client deadline expires, then releases it and verifies that the span can
still commit. Thus a timed-out export has no success acknowledgement and may
nevertheless have persisted; this test does not establish what happened to the
individual spans in the earlier Windows run. The self exporter has a bounded
queue and export timeout, so sustained storage stalls can still cause errors.
Reviewing this path also found that instrumented flushes did not check the
storage failure version if another flush had already observed the error. A
native unique-constraint regression failed before that path was corrected and
passes after it, so instrumentation cannot hide that failure at acknowledgment.
After that correction, fresh isolated Linux process tests recovered all 16
acknowledged records of each signal after SIGTERM and all eight acknowledged
records of each signal after SIGKILL. A separate 24 MiB filesystem run returned
503 on the first failed export, reported the storage error and exited nonzero;
after copying the closed database and WAL to a larger filesystem, all 2,496
previously acknowledged logs were recovered. Unanswered or rejected exports
were not counted as acknowledged.
After the appender-recreation and concurrent-close corrections, an actual
Windows terminal Ctrl-C with tail sampling enabled exited the Spaniel process
with code 0. Reopening recovered all 11 acknowledged traces, four logs, and
four metric records; later requests received retryable 503 responses.
After the timer-error and counter-worker changes, a second terminal Ctrl-C
test also exited 0 and recovered all nine acknowledged traces, four logs, and
four metric records after reopening.

With the final failure-barrier fix and self queue gauges, a fresh Linux mixed
run accepted 5,000 spans at 100 spans/s in 50.02 seconds (38.0% sampled peak
of one core, sustained idle after 2.06 seconds), followed by 15,000 spans at
500 spans/s in 33.31 seconds (91.8% peak, 312 MiB RSS, sustained idle after
27.89 seconds). The 20-second burst profile had 12.11 sampled CPU seconds,
including 3.56 seconds cumulative in detector batches. Across both phases the
self queue high-water mark was three, detector high-water was 1,024, lint
high-water was 1,025, and no self-export errors were logged. Reopening after
SIGTERM retained all 20,000 spans, 12,823 traces, warnings, and notifications.
These observations do not rule out the earlier Windows exporter deadlines.

With the self-stage timing metric enabled and its `operation` dimension
verified through the storage API, a fresh mixed normal run accepted 5,000
spans in 50.01 seconds, peaked at 43.9% of one core and reached sustained idle
after 2.07 seconds. Its subsequent 15,000-span burst finished in 30.64 seconds,
peaked at 83.9% and 310 MiB RSS, and reached sustained idle after 7.45 seconds.
The burst profile had 12.62 sampled CPU seconds over 20 seconds, including 3.61
seconds in detector batches. Across both phases the observed maxima were
375 ms queue wait, 477 ms write, 145 ms flush and 427 ms trace export; no self
export errors were logged. Reopening retained all 20,000 spans, 12,823 traces,
20,000 warnings and 20,000 notifications. These are observed histogram maxima,
not guarantees for a saturated or stalled host.

A subsequent fresh Windows normal-rate repeat with the same timings enabled
accepted all 5,000 spans in 50.02 seconds, peaked at 50.8% of one core, and
reached sustained idle after 2.03 seconds. It recorded no self-export errors;
observed maxima were 97 ms queue wait, 165 ms write, 144 ms flush, and 220 ms
trace export. The process exited 0 on terminal Ctrl-C, and reopening retained
all 5,000 spans, warnings, and notifications. The earlier four deadlines were
not reproduced, so their exact stage remains unknown.

For a matched historical comparison, revision `43d485b` was built natively and
run with the same mixed trace distribution, CPU affinity, lower priority and
fresh-database sequence. Its normal phase accepted all 5,000 spans in 50.0
seconds, peaked at 45.0% of one core and reached sustained idle after 2.08
seconds. Its burst accepted all 15,000 spans in 30.0 seconds, peaked at 100.6%
and reached sustained idle after 18.13 seconds. The burst profile contained
18.43 sampled CPU seconds in 20 seconds, including 10.81 seconds cumulative in
individual detector trace reads, compared with 12.11 total and 3.56 in all
detector batch work for the later executable. The historical run produced only
156 of 20,000 expected lint warnings and reported 44,210 dropped self spans;
the later run produced all warnings and reported no self-export errors. The
two runs therefore processed the same input but did not provide the same
diagnostic coverage. Host load and execution order also differed.

A native Linux run used the observed mixed trace-size distribution, one CPU,
and below-normal priority. At a nominal 100 spans/s, all 5,000 spans across
3,208 traces were acknowledged in 50 seconds; peak sampled CPU was 42.0% of
one core and sustained near-idle began 1.1 seconds after the final response.
The subsequent nominal 500 spans/s burst acknowledged all 15,000 spans across
9,615 traces in 35.76 seconds, peaked at 81.6% of one core and 335 MiB RSS,
and reached sustained near-idle 26.5 seconds after the final response. The
20-second burst CPU profile contained 8.34 sampled CPU seconds, with 5.02
seconds cumulative in CGO calls. Both phases included warning-producing spans;
after SIGTERM and reopening, their session held all 20,000 spans, 12,823 traces,
20,000 lint warnings, and 20,000 notifications. These measurements are not a
controlled comparison with the earlier baseline.

The Windows Go CPU profiles are retained as diagnostic artifacts, but their
CGO samples include blocking time and exceed elapsed time even with single-CPU
affinity. Use the separately sampled process CPU values above for normalized
CPU; do not interpret the Windows profile sample totals as CPU seconds.

On a shared workstation, isolated Linux containers received 15,000 SQLite-style
spans in 150 HTTP exports over 30 seconds, with two spans per trace. The historical
`43d485b` image acknowledged all exports in 30.8 seconds, reached a sampled peak
of 275.7% of one core, and first sampled near idle about 34 seconds after the last
acknowledgment. The grouped-analysis candidate acknowledged all exports in 31.7
seconds, peaked at 81.1%, and first sampled near idle after about 2.4 seconds.
Samples were not synchronized and host load varied; these are observations, not
controlled CPU or latency guarantees. A 20-second baseline profile contained
12.31 CPU seconds, including 7.01 seconds cumulative in trace reads; a candidate
profile contained 8.14 CPU seconds, including 2.64 seconds in grouped reads.

A separate final-candidate run sent 15,000 single-span SQLite traces over 30
seconds. All 150 exports succeeded in 31.9 seconds; the sampled peak was 133.7%
of one core and the first near-idle sample followed 7.7 seconds later. Its sampled
memory peak was 192 MiB after earlier workloads had populated the same database
and with self-monitoring enabled. At 100 spans per second, all 50 exports finished
within the 50-second submission period, sampled CPU peaked at 30.6%, and the
first near-idle sample came 2.6 seconds after the final response.
After the gRPC retry-detail change, a repeat singleton run on the rebuilt image
also accepted all 150 exports; concurrent builds and tests coincided with an
85.2-second completion time, 160.4% sampled CPU peak, and a first near-idle
sample about 10 seconds after the last response. The run does not isolate the
relative effects of host contention and bounded backpressure on latency.
After classifying write-barrier failures for retry, the rebuilt image accepted
all 150 two-span exports in 30.17 seconds, with a 59.2% sampled CPU peak and a
near-idle sample 2.9 seconds after the last response. A subsequent normal-rate
run had one connection close without a response; a repeat accepted all 50
exports, peaked at 62.2%, and first sampled near idle after 6.3 seconds. The
server stayed running, and the connection closure's cause was not established.

A read-only sample of 100 recent traces in the running zdirstat collector had
88 single-span traces, seven four-span traces, and five larger traces. Their root
start times covered 5.35 seconds. This sample does not establish the historical
incident's ingestion rate, and no profile was captured during that incident.
One earlier candidate run returned 38 HTTP 500 responses during heavy host
contention; its response bodies were not retained, and subsequent equivalent
runs did not reproduce the failures. Do not infer their cause from these results.

With trace-level sampling enabled, a SIGTERM test reopened all 20 acknowledged
traces, 12 acknowledged logs and four acknowledged metrics. A separate SIGINT
test reopened 16, four and four respectively. A SIGKILL test reopened 20, 20 and
eight respectively; it makes no claim about unacknowledged or in-memory records.
These are process-restart checks on a disposable database, not power-loss tests.
In a separate 24 MiB filesystem test, 14 log batches succeeded before HTTP 503;
SIGTERM then exited with status 1 and reported DuckDB's no-space error. That
test did not establish recovery from DuckDB's subsequent fatal invalidation.

On 2026-12-13, a native Linux build with tail sampling enabled was tested using
distinct record names. A SIGTERM during exports exited 0 and all 16 acknowledged
records of each signal survived reopening. A separate SIGKILL recovered the
eight acknowledged records of each signal; requests without responses were not
counted. In a private 24 MiB temporary filesystem, 2,304 uniquely identified
logs were acknowledged before the next batch received 503. SIGTERM exited 1 and
reported the no-space error. After the process stopped, the closed database and
WAL were copied together to a larger isolated filesystem; reopening recovered
all 2,304 acknowledged logs. The failed batch may have partially persisted.

## Qualification on 2026-10-21

A shared-workstation run compared the deployed retention baseline with an
isolated candidate using the same workload and exact storage readbacks:

| Workload | Baseline maximum response | Candidate maximum response |
| --- | ---: | ---: |
| 100 concurrent one-span exports | 1.925 s | 1.159 s |
| 90 concurrent mixed-signal exports | 4.699 s | 1.141 s |
| Eight concurrent 1,024-span exports | 16.917 s | 1.340 s |
| Four exports with 1.1 MB attributes | 0.723 s | 1.207 s |

Each image retained exactly 8,326 spans, events and links, 30 logs and 30 metric
points. The candidate's measured workload CPU was 4.56 seconds versus 8.47
seconds for the baseline; post-workload cgroup memory was 184.8 MiB versus
231.4 MiB. These are single-run observations on a busy workstation. Collection
adds latency to small/low-volume or large-attribute exports; size limits do not
promise that every export completes within one second.

Additional qualification exercised 500 concurrent exports with admission
rejections and successful retries, 144 exports alongside 72 dashboard reads,
and shutdown with 80 pending exports. The shutdown check exposed final self
metrics retrying against the already-closed queue. Self exporters now stop
before queue closure, and a real self-monitoring regression checks their final
metrics survive reopening. The corrected live collector acknowledged all 80
pending exports and exited normally (code 0) in 6.63 seconds. Reopening retained
8,470 spans/events/links, 690 logs and 30 fixture metric points across all phases.
Browser inspection verified a uniquely named trace appeared live without
manual reload, followed by 20 concurrent exports adding 100 spans: the open
filtered dashboard advanced from 1 trace to 101 and exact readback matched. Queue/flush tests include actual appender failure and maintenance
reopening, in addition to deterministic coordinator failure injection.

Representative database-size regression: `make test-ingest-large-db` seeds one
million historical spans and at least 500 MiB of checkpointed live storage,
then checks 100 concurrent three-span exports alongside five dashboard reads
and a guarded checkpoint against a 10-second acknowledgment budget. The test
starts maintenance after rows are appended, so it cannot finish during the
collection window and miss the write/read boundary. It reopens storage and checks both
historical and newly accepted span counts. The routine suite runs the same
regression with 10,000 spans and 16 MiB. This isolates database size and reader
contention; it does not simulate a full production retention schedule or prove
that a busy host will always meet the deadline.

Live size investigation (before the batching deployment): Ratio reported about
498 MiB of live blocks plus WAL against its 500 MiB policy, while the main file
had about 652 MiB allocated. Its owner removed the largest sessions using the
supported API; live usage fell to about 294 MiB and a fresh, persisted one-span
export acknowledged in 96 ms. This is an observation across changing workloads,
not proof that database size alone caused the previous export timeouts.

The complete Windows routine suite and generated-contract checks passed. An
initial full Windows race run encountered a native heap-pointer failure while
MCP created a session. Identical single-worker MCP controls subsequently
passed three race runs on unchanged main and three on the candidate; the
original native failure did not reproduce in those controls.

The complete Linux backend and CLI race suite passed (including ingestion,
receiver, storage, MCP and self-monitoring shutdown). Routine Windows tests
and Linux race tests together cover the backend confidence checks; the
interrupted redundant Linux routine run is not counted as a successful run.

The committed frontend production build and formatting check passed. The
clean-install lint command could not start because the existing ESLint config
imports `typescript-eslint`, which is absent from package.json and the lockfile.
This tooling issue is recorded separately; batching changes no frontend or
frontend dependency files.

Representative-size result: 1,000,000 historical spans, 530,579,456 live bytes
(506 MiB) and 1,018,179,584 allocated bytes. The 100 three-span exports, five
dashboard reads and a checkpoint synchronized after append completed in
6.8117 seconds under the race detector. Closing and reopening retained exactly
1,000,000 historical spans and all 300 new spans. Fixture setup and reopening
made the complete explicit qualification run 416 seconds.

Final native failure regressions also passed: a buffered UNIQUE violation
reported only while maintenance closes its appender remains visible at the
export barrier, and a native reopen failure cannot be acknowledged away. Once
the failure has been observed, healthy restored tables continue writing.

The complete one-worker Playwright attempt finished with 137 passed and 32
failed. All 244 frontend source/contract files matched the unchanged committed
275fd7c baseline; these mocked browser tests run without the Go ingestion
server. Existing failures include duplicate initial dashboard reads and stale
search/source/navigation expectations. They are recorded as baseline failures,
not a successful end-to-end suite. The batching commit contains no frontend
changes. Actual collector load/readback and live browser-update qualification
are described above.
