package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jedib0t/go-pretty/v6/progress"
	"github.com/jedib0t/go-pretty/v6/text"
)

var braille = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// truncate shortens s to at most n bytes, appending "..." if cut.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// ansiStripper wraps an io.Writer and strips ANSI escape sequences before
// writing, so log files contain clean plain text without color codes.
type ansiStripper struct{ w io.Writer }

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

func (a ansiStripper) Write(p []byte) (int, error) {
	clean := ansiRe.ReplaceAll(p, nil)
	_, err := a.w.Write(clean)
	return len(p), err // report original len to satisfy io.Writer contract
}

// ─── Main ─────────────────────────────────────────────────────────────────────

func main() {
	// Pre-process bare "-o" (no following value) before flag.Parse so we only
	// parse once. The flag package would otherwise error on the next token.
	for i, arg := range os.Args[1:] {
		if arg == "-o" {
			os.Args[i+1] = "-o=" + defaultOutputFile
			break
		}
	}

	var (
		namespace     = flag.String("n", "", "Kubernetes namespace")
		since         = flag.String("s", "", "Show logs since (e.g. 10m, 1h)")
		grepPattern   = flag.String("g", "", "Filter log lines (case-insensitive, supports | for multiple patterns)")
		traceFilter   = flag.String("t", "", "Filter logs by OpenTelemetry trace ID (supports substring)")
		findPattern   = flag.String("f", "", "Find lines containing text and extract OpenTelemetry trace IDs")
		tracePrefix   = flag.Bool("trace-prefix", false, "Prefix each output line with [trace=<id>] when trace ID is found")
		errorsOnly    = flag.Bool("e", false, "Filter for ERROR/WARN/Exception/failed/error")
		previous      = flag.Bool("p", false, "Also collect logs from previous container instances (before last restart)")
		outputFile    = flag.String("o", defaultOutputFile, "Output file name (-o alone uses the default)")
		streamTimeout = flag.Duration("T", defaultStreamTimeout, "Per-stream timeout in collect mode (-s); 0 = no limit")
		verbose       = flag.Bool("verbose", false, "Show per-item detail during progress (pod names, containers, stream results)")
	)
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [-n namespace] [-s since] [-T timeout] [-g pattern] [-t trace] [-f find] [--trace-prefix] [-e] [-p] [-o [output_file]] <app1> <app2> ...\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()

	apps := flag.Args()
	if len(apps) == 0 {
		flag.Usage()
		os.Exit(1)
	}

	pattern := buildPattern(*grepPattern, *errorsOnly)

	var traceRegex *regexp.Regexp
	if *traceFilter != "" {
		// Build case-insensitive trace filter regex that matches substring of trace IDs.
		escaped := regexp.QuoteMeta(strings.TrimSpace(*traceFilter))
		traceRegex = regexp.MustCompile("(?i)" + escaped)
	}

	scriptDir, _ := filepath.Abs(filepath.Dir(os.Args[0]))
	outPath := filepath.Join(scriptDir, *outputFile)

	// ── Command log (CLI output mirror for debugging) ────────────────────────
	var cliOut io.Writer = os.Stdout
	cmdLogPath := filepath.Join(scriptDir, defaultCommandLogFile)
	if cmdLogF, err := os.OpenFile(cmdLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: cannot open command log file %s: %v\n", cmdLogPath, err)
	} else {
		defer cmdLogF.Close()
		cliOut = io.MultiWriter(os.Stdout, ansiStripper{cmdLogF})
	}

	verbCap := "Collecting"
	if *since == "" {
		verbCap = "Following"
	}

	// ── Phase 1 & 2 ─────────────────────────────────────────────────────────
	var appPods []appPod
	var allPodContainers []podContainers
	var cleanPW progress.Writer
	var cleanT3 *progress.Tracker

	if !*verbose {
		// Print one-line header before the bars appear.
		if *since != "" {
			fmt.Fprintf(cliOut, "%s  ·  saving to %s\n",
				text.Bold.Sprintf("Collecting from last %s", *since),
				text.FgHiBlack.Sprint(outPath))
		} else {
			fmt.Fprintf(cliOut, "%s  ·  saving to %s\n",
				text.Bold.Sprint("Following live logs"),
				text.FgHiBlack.Sprint(outPath))
		}

		pw := newPW()
		t1 := &progress.Tracker{Message: cleanLabel("Finding pods..."), Total: int64(len(apps))}
		t2 := &progress.Tracker{Message: cleanLabel("Fetching containers..."), Total: 0}
		t3 := &progress.Tracker{Message: cleanLabel(verbCap + " logs..."), Total: 0}
		pw.AppendTracker(t1)
		pw.AppendTracker(t2)
		pw.AppendTracker(t3)
		activePWMu.Lock()
		activeStop = pw.Stop
		activePWMu.Unlock()
		go pw.Render()
		cleanPW = pw
		cleanT3 = t3

		appPods = runPhase1Clean(apps, *namespace, t1)
		if len(appPods) == 0 {
			pw.Stop()
			fmt.Fprintln(os.Stderr, "No pods found for the specified apps. Exiting.")
			os.Exit(1)
		}
		allPodContainers = runPhase2Clean(appPods, *namespace, t2)

		// Update t3 label with the total stream count now that it's known.
		totalStreams := 0
		for _, pc := range allPodContainers {
			n := len(pc.containers)
			if *previous {
				n *= 2 // current + previous instance per container
			}
			totalStreams += n
		}
		t3.UpdateMessage(cleanLabel(fmt.Sprintf("%s logs...  (%d streams)", verbCap, totalStreams)))
	} else {
		appPods = runPhase1(apps, *namespace)
		if len(appPods) == 0 {
			fmt.Fprintln(os.Stderr, "No pods found for the specified apps. Exiting.")
			os.Exit(1)
		}
		allPodContainers = runPhase2(appPods, *namespace)
	}

	// ── Open output file ────────────────────────────────────────────────────
	outFile, err := os.Create(outPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Cannot open output file %s: %v\n", outPath, err)
		os.Exit(1)
	}
	defer outFile.Close()

	var fileMu sync.Mutex
	cfg := streamConfig{
		follow:        *since == "",
		since:         *since,
		namespace:     *namespace,
		grepPattern:   pattern,
		outFile:       outFile,
		mu:            &fileMu,
		streamTimeout: *streamTimeout,
		previous:      *previous,
		traceFilter:   *traceFilter,
		findPattern:   *findPattern,
		tracePrefix:   *tracePrefix,
		traceRegex:    traceRegex,
	}

	if *verbose {
		if cfg.since != "" {
			fmt.Fprintf(cliOut, "Showing historical logs from %s to now for %d pods and their containers.\n", cfg.since, len(appPods))
		} else {
			fmt.Fprintf(cliOut, "Starting log tailing for %d pods and their containers.\n", len(appPods))
		}
		fmt.Fprintf(cliOut, "Logs are being saved to: %s\n", outPath)
		fmt.Fprintln(cliOut, "Press Ctrl+C to stop all log streams")
		fmt.Fprintln(cliOut, "----------------------------------------")
	}

	// ── Signal handler ──────────────────────────────────────────────────────
	var streamsStore atomic.Value
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		// Stop any live progress writer so its render loop doesn't race
		// with the Ctrl+C banner we're about to print.
		activePWMu.Lock()
		stop := activeStop
		activePWMu.Unlock()
		if stop != nil {
			stop()
		}
		clearLine()
		fmt.Fprintf(cliOut, "\n%s\n", text.FgYellow.Sprint("Ctrl+C received — stopping all log streams..."))
		outFile.Close()
		if v := streamsStore.Load(); v != nil {
			printSummary(v.([]*streamState), cliOut)
		}
		os.Exit(0)
	}()

	// ── Phase 3: Stream logs ────────────────────────────────────────────────
	streams, wg := launchStreams(allPodContainers, cfg)
	streamsStore.Store(streams)

	start := time.Now()
	if !*verbose {
		displayMonitorClean(streams, verbCap, cleanT3)
		cleanPW.Stop()
		activePWMu.Lock()
		activeStop = nil
		activePWMu.Unlock()
	} else {
		displayMonitor(streams, cfg.since)
	}
	wg.Wait()
	elapsed := time.Since(start).Round(time.Second)

	// All N kubectl processes have exited; no hidden work remains.
	// If one stream ran much longer than the others it is simply the slowest
	// pod — the -T flag (default 2m) caps any runaway stream.
	fmt.Fprintf(cliOut, "%s  %s\n",
		text.FgGreen.Sprint("✔ All streams finished"),
		text.FgHiBlack.Sprintf("total elapsed: %s", elapsed),
	)

	printSummary(streams, cliOut)
	if cfg.since != "" {
		fmt.Fprintf(cliOut, "Historical logs collection completed. Logs saved to: %s\n", outPath)
	}
}

// buildPattern merges the user grep pattern with the errors-only terms.
func buildPattern(grepPattern string, errorsOnly bool) string {
	if !errorsOnly {
		return grepPattern
	}
	if grepPattern != "" {
		return grepPattern + "|" + defaultErrorTerms
	}
	return defaultErrorTerms
}
