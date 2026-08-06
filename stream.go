package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// traceIDKeyRegex finds inline trace IDs like "trace_id=..." or "trace-id:...".
	traceIDKeyRegex = regexp.MustCompile(`(?i)\btrace[_-]?id\s*[:=]\s*([0-9a-fA-F]{16,64})\b`)
	// traceIDJSONRegex finds JSON fields like "trace_id" or "traceId".
	traceIDJSONRegex = regexp.MustCompile(`(?i)"(?:trace_id|traceId)"\s*:\s*"([0-9a-fA-F]{16,64})"`)
)

// streamConfig holds the shared, read-only parameters for every log stream.
type streamConfig struct {
	follow        bool
	since         string
	namespace     string
	grepPattern   string
	outFile       *os.File
	mu            *sync.Mutex
	streamTimeout time.Duration // 0 = unlimited; only applied in collect mode
	previous      bool          // also collect logs from the previous container instance
	// traceFilter is the user-provided trace ID string for --trace/-t.
	traceFilter string
	// findPattern is the user-provided search string for --find/-f.
	findPattern string
	// tracePrefix controls whether each output line is prefixed with the detected trace ID.
	tracePrefix bool
	// traceRegex is precompiled from traceFilter for efficient matching.
	traceRegex *regexp.Regexp
}

// ─── Stream state ─────────────────────────────────────────────────────────────

// streamState tracks live stats for one pod/container log stream.
type streamState struct {
	app, pod, container string
	isPrev              bool      // true = this stream targets the previous container instance
	skipped             bool      // true = previous container not found (not an error)
	count               int64     // updated atomically
	done                int32     // 1 when kubectl exits, set atomically
	timedOut            int32     // 1 if stream was cut by per-stream timeout
	errMsg              string    // written once before markDone; safe to read after isDone
	launchedAt          time.Time // wall time when goroutine started
	startedAt           time.Time // wall time when first log line received; zero if no lines
	lastAt              time.Time // wall time when last log line received
	// traceIDs accumulates unique trace IDs seen in this stream.
	traceIDs map[string]struct{}
	// findHitCount counts lines that matched --find criteria.
	findHitCount int64
}

func (s *streamState) addLines(n int64)    { atomic.AddInt64(&s.count, n) }
func (s *streamState) markDone()           { atomic.StoreInt32(&s.done, 1) }
func (s *streamState) isDone() bool        { return atomic.LoadInt32(&s.done) == 1 }
func (s *streamState) lineCount() int64    { return atomic.LoadInt64(&s.count) }
func (s *streamState) setError(msg string) { s.errMsg = msg }
func (s *streamState) isFailed() bool      { return s.errMsg != "" }
func (s *streamState) markTimedOut()       { atomic.StoreInt32(&s.timedOut, 1) }
func (s *streamState) isTimedOut() bool    { return atomic.LoadInt32(&s.timedOut) == 1 }
func (s *streamState) isSkipped() bool     { return s.skipped }

// statusLabel returns a short human-readable status for a pending stream.
func (s *streamState) statusLabel() string {
	elapsed := time.Since(s.launchedAt).Round(time.Second)
	if !s.startedAt.IsZero() {
		return fmt.Sprintf("streaming · %d lines · %s", s.lineCount(), elapsed)
	}
	return fmt.Sprintf("waiting for logs… (%s)", elapsed)
}

// ─── Log streaming ────────────────────────────────────────────────────────────

func streamLogs(st *streamState, cfg streamConfig) {
	defer st.markDone()
	st.launchedAt = time.Now()

	ctx := context.Background()
	var cancel context.CancelFunc = func() {}
	// Apply timeout in collect mode, and always for previous-instance streams
	// (kubectl logs --previous never follows, so it always completes).
	if (!cfg.follow || st.isPrev) && cfg.streamTimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, cfg.streamTimeout)
	}
	defer cancel()

	args := kubectlArgs(cfg.namespace, "logs")
	if cfg.follow && !st.isPrev {
		args = append(args, "-f")
	}
	args = append(args, "--timestamps") // prefix each line with an RFC3339 timestamp
	if cfg.since != "" {
		args = append(args, "--since="+cfg.since)
	}
	if st.isPrev {
		args = append(args, "--previous")
	}
	args = append(args, st.pod, "-c", st.container)

	var stderrBuf bytes.Buffer
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		st.setError(fmt.Sprintf("stdout pipe: %v", err))
		return
	}
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		st.setError(fmt.Sprintf("start: %v", err))
		return
	}

	prefix := fmt.Sprintf("[%s:%s] ", st.pod, st.container)
	if st.isPrev {
		prefix = fmt.Sprintf("[%s:%s:prev] ", st.pod, st.container)
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)

	var batch int64
	firstLine := true
	for scanner.Scan() {
		line := scanner.Text()
		// Parse the kubectl-injected RFC3339 timestamp and strip it so the
		// output file contains clean log lines. The parsed time is used to
		// accurately track the log's own time range in the summary.
		logTime, cleanLine := parseLogTimestamp(line)
		if cfg.grepPattern != "" && !matchesPattern(cleanLine, cfg.grepPattern) {
			continue
		}

		// OpenTelemetry trace ID support:
		// - --trace filters on trace IDs.
	// - --find collects trace IDs from query matches.
		lineTraceIDs := extractTraceIDs(cleanLine)
		if cfg.traceFilter != "" && !matchesTraceFilter(cfg, lineTraceIDs) {
			continue
		}

		if matchesFindQuery(cleanLine, cfg.findPattern) {
			for _, traceID := range lineTraceIDs {
				st.traceIDs[traceID] = struct{}{}
			}
			atomic.AddInt64(&st.findHitCount, 1)
		}

		if len(lineTraceIDs) > 0 {
			for _, traceID := range lineTraceIDs {
				st.traceIDs[traceID] = struct{}{}
			}
		}

		outPrefix := prefix
		if cfg.tracePrefix && len(lineTraceIDs) > 0 {
			outPrefix = fmt.Sprintf("[trace=%s] ", lineTraceIDs[0]) + prefix
		}

		if logTime.IsZero() {
			logTime = time.Now()
		}
		if firstLine {
			st.startedAt = logTime
			firstLine = false
		}
		st.lastAt = logTime
		out := outPrefix + cleanLine + "\n"
		cfg.mu.Lock()
		cfg.outFile.WriteString(out) //nolint:errcheck
		cfg.mu.Unlock()
		batch++
		if batch >= 50 {
			st.addLines(batch)
			batch = 0
		}
	}
	if batch > 0 {
		st.addLines(batch)
	}

	if err := cmd.Wait(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			// Timeout fired — keep whatever was collected, not an error.
			st.markTimedOut()
			return
		}
		msg := strings.TrimSpace(stderrBuf.String())
		if msg == "" {
			msg = err.Error()
		}
		// Gracefully handle "previous terminated container not found" — the pod
		// simply hasn't been restarted yet, which is not an error.
		if st.isPrev && strings.Contains(strings.ToLower(msg), "previous terminated container") {
			st.skipped = true
			return
		}
		st.setError(truncate(msg, 120))
	}
}

// matchesPattern reports whether line contains any of the |-separated patterns
// (case-insensitive).
func matchesPattern(line, pattern string) bool {
	lower := strings.ToLower(line)
	for _, pat := range strings.Split(pattern, "|") {
		if strings.Contains(lower, strings.ToLower(strings.TrimSpace(pat))) {
			return true
		}
	}
	return false
}

// parseLogTimestamp splits the RFC3339(Nano) timestamp that kubectl --timestamps
// prepends to every log line. Returns the parsed time and the remaining log
// content. If the line doesn't start with a recognisable timestamp, the zero
// Time and the original line are returned.
func parseLogTimestamp(line string) (time.Time, string) {
	idx := strings.IndexByte(line, ' ')
	if idx <= 0 {
		return time.Time{}, line
	}
	raw, rest := line[:idx], line[idx+1:]
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, rest
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, rest
	}
	return time.Time{}, line
}

// extractTraceIDs returns deduplicated trace IDs found in the log line.
func extractTraceIDs(line string) []string {
	ids := map[string]struct{}{}
	for _, m := range traceIDKeyRegex.FindAllStringSubmatch(line, -1) {
		if len(m) >= 2 {
			id := strings.TrimSpace(m[1])
			if id != "" {
				ids[id] = struct{}{}
			}
		}
	}
	for _, m := range traceIDJSONRegex.FindAllStringSubmatch(line, -1) {
		if len(m) >= 2 {
			id := strings.TrimSpace(m[1])
			if id != "" {
				ids[id] = struct{}{}
			}
		}
	}
	result := make([]string, 0, len(ids))
	for id := range ids {
		result = append(result, id)
	}
	return result
}

// matchesTraceFilter returns true if at least one trace ID matches the user filter.
func matchesTraceFilter(cfg streamConfig, traceIDs []string) bool {
	if cfg.traceFilter == "" {
		return true
	}
	for _, id := range traceIDs {
		if cfg.traceRegex != nil {
			if cfg.traceRegex.MatchString(id) {
				return true
			}
		}
		if strings.Contains(strings.ToLower(id), strings.ToLower(cfg.traceFilter)) {
			return true
		}
	}
	return false
}

// matchesFindQuery returns true when the line matches --find query (case-insensitive).
func matchesFindQuery(line, query string) bool {
	if query == "" {
		return false
	}
	return strings.Contains(strings.ToLower(line), strings.ToLower(query))
}

// launchStreams starts one goroutine per pod/container, preceded by a prep
// spinner. Returns the stream list and the WaitGroup for callers to Wait on.
func launchStreams(allPodContainers []podContainers, cfg streamConfig) ([]*streamState, *sync.WaitGroup) {
	var streams []*streamState
	var wg sync.WaitGroup

	prepDone := make(chan struct{})
	go func() {
		i := 0
		for {
			select {
			case <-prepDone:
				clearLine()
				return
			case <-time.After(100 * time.Millisecond):
				printSpinner(braille[i%len(braille)], "Preparing streams...")
				i++
			}
		}
	}()

	for _, pc := range allPodContainers {
		for _, container := range pc.containers {
			// Previous-instance stream (launched first so its output is written
			// to the file before the current stream catches up).
			if cfg.previous {
				pst := &streamState{app: pc.app, pod: pc.pod, container: container, isPrev: true, traceIDs: map[string]struct{}{}}
				streams = append(streams, pst)
				wg.Add(1)
				go func(st *streamState) {
					defer wg.Done()
					streamLogs(st, cfg)
				}(pst)
			}
			// Current stream.
			st := &streamState{app: pc.app, pod: pc.pod, container: container, traceIDs: map[string]struct{}{}}
			streams = append(streams, st)
			wg.Add(1)
			go func(st *streamState) {
				defer wg.Done()
				streamLogs(st, cfg)
			}(st)
		}
	}

	close(prepDone)
	return streams, &wg
}
