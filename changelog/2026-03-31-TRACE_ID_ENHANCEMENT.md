# kubectl-multi-logs OpenTelemetry trace-ID enhancement

## 1. Goal

Add built-in support for trace-ID discovery and filtering:

- `--trace <id>`: collect only log lines belonging to a given trace ID.
- `--find <text>`: search log lines for the given value, then emit associated OTel trace IDs.

## 2. Scope

Files touched:

- `main.go` (CLI flags, config)
- `stream.go` (log-line parsing/filtering and `streamState` tracking)
- `summary.go` (summary output with trace ID info)
- `README.md` (usage docs)
- tests: `stream_test.go` (parser + filtering behavior)

## 3. CLI options

Add flags:

- `--trace`, `-t`
  - Accepts exact trace ID or substring.
  - If set: collect only lines that contain matching trace ID.
- `--find`, `-f`
  - Accepts query string. No stream drop by default.
  - Output discovered trace IDs for lines matching query.
- `--trace-prefix` (optional)
  - Add `[trace=<id>]` to output lines for easier post-processing.

Example:
- `kubectl-multi-logs --trace a1b2c3d4 --trace-prefix myapp` -> prefixed output lines include `[trace=a1b2c3d4]`

Detailed example (before/after):

1) Without `--trace-prefix`:

```
[myapp-12345:api] 2026-03-31T12:34:56Z INFO user=joe trace_id=4a9e... action=checkout
[myapp-12345:api] 2026-03-31T12:34:57Z INFO user=joe trace_id=4a9e... action=payment
```

2) With `--trace-prefix`:

```
[trace=4a9e...] [myapp-12345:api] 2026-03-31T12:34:56Z INFO user=joe trace_id=4a9e... action=checkout
[trace=4a9e...] [myapp-12345:api] 2026-03-31T12:34:57Z INFO user=joe trace_id=4a9e... action=payment
```

Behavior:

- `--trace` and `--find` may be combined.
- If neither is set, current behavior remains unchanged.

## 4. Internal model updates

### in `streamConfig`

- `traceFilter string`
- `findPattern string`
- `tracePrefix bool`
- `traceRegex *regexp.Regexp` (built from `traceFilter`)

### in `streamState`

- `traceIDs map[string]struct{}`
- `traceHitCount int64`

## 5. Trace parsing core

Implement helper in `stream.go`:

- `extractTraceIDs(line string) []string`
  - regex 1: `(?i)\\btrace[_-]?id\\s*[:=]\\s*([0-9a-fA-F]{16,32})\\b`
  - regex 2: JSON style `"(trace_id|traceId)"\\s*:\\s*"(.*?)"`

- `containsTraceID(line, filter string) bool`
  - for exact or substring match.

- `findTraceIDs(line, query string) []string`
  - if line matches query then return extracted IDs.

## 6. stream loop change (`streamLogs`)

For each line:

1. parse timestamp (existing behavior)
2. check grep filter: existing `cfg.grepPattern`
3. `lineTraceIDs := extractTraceIDs(cleanLine)`
4. `--trace` filtering: if `cfg.traceFilter` and no trace IDs match -> `continue`
5. `--find` tracking: if query and line matches then record trace IDs to state
6. add trace prefix if requested
7. write out line

## 7. Summary changes (`summary.go`)

- Add per-app/pod/container trace metadata:
  - `traceIdsCount`, examples list, maybe `tracePrefix`.
- Add block for `--find` mode:
  - `Found N lines matching "<query>"; trace IDs: ...`

## 8. Output behavior

### `--trace`

- Works in follow and collect modes.
- Works with other filters (`-s`, `-p`, `-g`).

### `--find`

- Search mode, non-filtering by default; just builds trace ID list.
- Combined with `--trace`: filters and also returns hits.

## 9. Tests

- `extractTraceIDs` and `containsTraceID`:
  - includes `trace_id:"..."`, `traceId=...`, `trace-id: ...`, JSON payload.
- `--find` path: case-insensitive query with trace id discovery.
- `--trace` path: line exclusion and matching.

## 10. README updates

- Add flags to options table.
- Add examples:
  - `kubectl-multi-logs -t 4a9e... app1`
  - `kubectl-multi-logs -f "order-123" app1`
- OTel trace ID format note.

## 11. Work plan (milestones)

1. Implement CLI flags and config fields.
2. Add regex extraction helper and tests.
3. Adapt stream filtering pipeline.
4. Track discovered trace IDs in `streamState`.
5. Add summary output.
6. Document and test scenario.
7. Run local sample with synthetic logs.
