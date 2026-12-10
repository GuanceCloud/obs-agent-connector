# Receiver resource validation

These development measurements use synthetic local OTLP data on one macOS
ARM64 host. They are observations, not cross-platform latency or RSS guarantees.
No model requests, real user services, or external upload endpoints were used.

## Decoder optimization

JSON complexity and hexadecimal ID checks share one bounded token traversal,
followed by official Protobuf JSON validation. Original forwarding bytes and
integer precision are preserved. Unknown fields use the same complexity budget.

For 512 spans with 20 attributes each, three benchmark samples with the same
parameters produced these medians:

| Measure | Before | After |
| --- | ---: | ---: |
| JSON validation time | 50.94 ms/op | 32.52 ms/op |
| Cumulative allocated bytes | 19,353,136 B/op | 11,607,141 B/op |
| Allocations | 947,487/op | 548,526/op |

This reduced validation time by about 36% and cumulative allocation by about
40%. Allocated bytes are not peak RSS. The Protobuf validation path was not
changed; its allocation remained approximately 2.57 MB/op.

## Process observations

CPU was sampled with `proc_pid_rusage`, converting Mach ticks to nanoseconds
using `mach_timebase_info`. CPU percentages refer to one CPU core. RSS is sampled,
so short unsampled peaks may be missed. Disk writes are process disk-I/O counters
after startup, excluding configuration and executable installation.

| Optimized receiver scenario | CPU | Sampled RSS | Disk bytes written |
| --- | ---: | ---: | ---: |
| Idle for 8 seconds | 0.001% | 12.78 MiB | 0 |
| 2 requests/s, 16 spans/request, 8 attributes/span | 0.588% | peak 21.23 MiB | 0 |
| 64-request burst, 16 clients, delayed destination | 2.837% | peak 22.14 MiB | 0 |

The burst accepted 30 requests and rejected 34 with HTTP 503. All accepted
requests reached the local destination and the queue returned to zero. The
receiver now rejects immediately when parsing slots are occupied, instead of
retaining waiting request handlers behind slow uploads. Producers may retry
503 responses; these measurements do not include producer-side retry overhead.

## Limits and acceptance boundaries

- Idle workers block on channels; the receiver does not scan source files.
- Input connections, parsers, forwarding workers, requests, queue bytes, and
  retry attempts are bounded. A slow request cannot create an unbounded wait list.
- The 32 MiB default queue budget covers accounted request payloads, not the
  entire process. Decoded objects, slice capacity, TLS buffers, and the Go runtime
  consume additional memory. Product processors have separate explicit budgets.
- No telemetry bodies or long-lived retry queues are written to disk.
- Overload, exhausted retries, crash, or forced shutdown may lose telemetry.
- Correctness tests include malformed payloads, large/deep unknown fields,
  slow request bodies, all three signals, partial success, bounded retry,
  concurrent close, and fixed-port conflicts.

The implementation does not promise zero host impact. A production performance
budget still needs representative customer traffic and platform-specific
validation. This checkout's tests and observations establish bounded behavior
and a reproducible local baseline.
