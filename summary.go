package main

import (
	"fmt"
	"io"
	"sort"

	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"
)

// printSummary prints a table summary grouped by app.
// The app name appears as a bold header row in the Pod column; each container
// stream follows as a data row with pod, container, status, lines, and time range.
func printSummary(streams []*streamState, out io.Writer) {
	if len(streams) == 0 {
		return
	}

	const tsLayout = summaryTimeLayout

	type appGroup struct {
		pods       map[string]bool
		containers []*streamState
		lines      int64
		errors     int
		timedOuts  int
		traceIDs   map[string]struct{}
		findHits   int64
	}

	groups := map[string]*appGroup{}
	var appOrder []string
	for _, st := range streams {
		if _, ok := groups[st.app]; !ok {
			groups[st.app] = &appGroup{pods: map[string]bool{}, traceIDs: map[string]struct{}{}}
			appOrder = append(appOrder, st.app)
		}
		g := groups[st.app]
		g.pods[st.pod] = true
		g.containers = append(g.containers, st)
		g.lines += st.lineCount()
		if st.isFailed() {
			g.errors++
		}
		if st.isTimedOut() {
			g.timedOuts++
		}
		for traceID := range st.traceIDs {
			g.traceIDs[traceID] = struct{}{}
		}
		g.findHits += st.findHitCount
	}
	sort.Strings(appOrder)

	for _, g := range groups {
		sort.Slice(g.containers, func(i, j int) bool {
			if g.containers[i].pod != g.containers[j].pod {
				return g.containers[i].pod < g.containers[j].pod
			}
			if g.containers[i].container != g.containers[j].container {
				return g.containers[i].container < g.containers[j].container
			}
			// For the same container, show the previous instance first.
			return g.containers[i].isPrev && !g.containers[j].isPrev
		})
	}

	totalPods, totalContainers, totalLines := 0, 0, int64(0)
	for _, g := range groups {
		totalPods += len(g.pods)
		totalContainers += len(g.containers)
		totalLines += g.lines
	}

	fmt.Fprintln(out)
	fmt.Fprintln(out, text.Bold.Sprint("── Summary"))
	fmt.Fprintln(out)

	tw := table.NewWriter()
	tw.SetOutputMirror(out)
	tw.SetStyle(table.StyleRounded)
	tw.Style().Options.SeparateRows = false
	tw.AppendHeader(table.Row{"", "", "Lines", "Time range"})

	for i, app := range appOrder {
		g := groups[app]

		// App header row.
		appMeta := text.FgHiBlack.Sprintf("%d pod(s) · %d stream(s) · %d lines", len(g.pods), len(g.containers), g.lines)
		if g.errors > 0 {
			appMeta += "  " + text.FgRed.Sprintf("%d err", g.errors)
		}
		if g.timedOuts > 0 {
			appMeta += "  " + text.FgYellow.Sprintf("%d timed out", g.timedOuts)
		}
		if len(g.traceIDs) > 0 {
			appMeta += "  " + text.FgCyan.Sprintf("%d trace id(s)", len(g.traceIDs))
		}
		tw.AppendRow(table.Row{text.Bold.Sprint(app) + "  " + appMeta, "", "", ""})

		// Group containers by pod, preserving sorted order.
		var podOrder []string
		podMap := map[string][]*streamState{}
		for _, st := range g.containers {
			if _, ok := podMap[st.pod]; !ok {
				podOrder = append(podOrder, st.pod)
			}
			podMap[st.pod] = append(podMap[st.pod], st)
		}

		for _, pod := range podOrder {
			// Pod row — indented one level, no status/lines/time.
			tw.AppendRow(table.Row{"  " + text.FgHiBlack.Sprint(pod), "", "", ""})

			for _, st := range podMap[pod] {
				var icon string
				if st.isSkipped() {
					icon = text.FgHiBlack.Sprint("-")
				} else if st.isFailed() {
					icon = text.FgRed.Sprint("✗")
				} else if st.isTimedOut() {
					icon = text.FgYellow.Sprint("⏱")
				} else {
					icon = text.FgGreen.Sprint("✔")
				}

				timeRange := ""
				if st.isSkipped() {
					timeRange = text.FgHiBlack.Sprint("no previous instance")
				} else if !st.startedAt.IsZero() {
					timeRange = text.FgHiBlack.Sprintf("%s → %s", st.startedAt.Format(tsLayout), st.lastAt.Format(tsLayout))
					if st.isTimedOut() {
						timeRange += text.FgYellow.Sprint(" (cut)")
					}
				} else if st.isFailed() {
					timeRange = text.FgRed.Sprint(truncate(st.errMsg, truncSummaryErrLen))
				}

				containerLabel := text.FgCyan.Sprint(st.container)
				if st.isPrev {
					containerLabel = text.FgCyan.Sprint(st.container) + text.FgHiBlack.Sprint(":prev")
				}

				tw.AppendRow(table.Row{"    " + containerLabel, icon, text.Bold.Sprintf("%d", st.lineCount()), timeRange})
			}
		}

		if i < len(appOrder)-1 {
			tw.AppendSeparator()
		}
	}

	footerMeta := text.FgHiBlack.Sprintf("%d app(s) · %d pod(s) · %d stream(s)", len(appOrder), totalPods, totalContainers)
	tw.AppendFooter(table.Row{text.Bold.Sprint("TOTAL") + "  " + footerMeta, "", text.Bold.Sprintf("%d", totalLines), ""})
	tw.Render()
	fmt.Fprintln(out)

	// Find mode summary from --find operation across all streams.
	overallFindHits := int64(0)
	overallTraceIDs := map[string]struct{}{}
	for _, st := range streams {
		overallFindHits += st.findHitCount
		for id := range st.traceIDs {
			overallTraceIDs[id] = struct{}{}
		}
	}
	if overallFindHits > 0 {
		fmt.Fprintf(out, "\n%s\n", text.Bold.Sprint("── Trace ID Lookup Summary"))
		fmt.Fprintf(out, "Found %d lines matching query across streams.\n", overallFindHits)
		fmt.Fprintf(out, "Trace IDs found: ")
		first := true
		for id := range overallTraceIDs {
			if !first {
				fmt.Fprintf(out, ", ")
			}
			fmt.Fprintf(out, "%s", id)
			first = false
		}
		fmt.Fprintln(out)
	}
}
