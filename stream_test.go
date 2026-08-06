package main

import (
	"regexp"
	"testing"
)

func TestExtractTraceIDs(t *testing.T) {
	lines := []struct {
		in   string
		exp  []string
	}{
		{"trace_id=4a9e8b7c9d0f1e2d action=run", []string{"4a9e8b7c9d0f1e2d"}},
		{"TRACE-ID: abcdef1234567890", []string{"abcdef1234567890"}},
		{"{\"traceId\":\"f00ba7e1c2d3f4a5\"}", []string{"f00ba7e1c2d3f4a5"}},
	}
	for _, tc := range lines {
		got := extractTraceIDs(tc.in)
		if len(got) != len(tc.exp) {
			t.Fatalf("extractTraceIDs(%q) length %d != %d", tc.in, len(got), len(tc.exp))
		}
		for _, expected := range tc.exp {
			found := false
			for _, v := range got {
				if v == expected {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("extractTraceIDs(%q) did not contain expected ID %q, got %v", tc.in, expected, got)
			}
		}
	}
}

func TestMatchesTraceFilter(t *testing.T) {
	cfg := streamConfig{traceFilter: "4a9e"}
	traceIDs := []string{"4a9e8b7c9d0f1e2d"}
	if !matchesTraceFilter(cfg, traceIDs) {
		t.Fatal("expected matchesTraceFilter to return true for substring filter")
	}
	cfg2 := streamConfig{traceFilter: "deadbeef", traceRegex: regexp.MustCompile("(?i)deadbeef")}
	if !matchesTraceFilter(cfg2, []string{"deadbeef"}) {
		t.Fatal("expected matchesTraceFilter to return true for regex match")
	}
	if matchesTraceFilter(cfg2, []string{"other"}) {
		t.Fatal("expected matchesTraceFilter to return false for non-matching trace IDs")
	}
}

func TestMatchesFindQuery(t *testing.T) {
	if !matchesFindQuery("this is APP-1234 log", "app-1234") {
		t.Fatal("expected find query match")
	}
	if matchesFindQuery("nothing here", "search") {
		t.Fatal("expected find query non-match")
	}
}






