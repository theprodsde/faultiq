package main

import (
	"context"
	"math"
	"testing"
	"time"
)

func suspectSet(suspects []string) map[string]bool {
	out := make(map[string]bool, len(suspects))
	for _, s := range suspects {
		out[s] = true
	}
	return out
}

func TestDetectSuspectsDepthLimit(t *testing.T) {
	g := &Graph{
		Nodes: map[string]*Node{
			"a": {ID: "a", StatusClass: "2xx"},
			"b": {ID: "b", StatusClass: "5xx"},
			"c": {ID: "c", StatusClass: "timeout"},
		},
		Edges: map[string][]string{"a": {"b"}, "b": {"c"}},
	}
	rev := buildReverseEdges(g.Edges)
	if got := suspectSet(DetectSuspects(g, []string{"a"}, 1, rev)); !got["b"] || got["c"] {
		t.Fatalf("maxDepth=1: got %v, want only b", got)
	}
	if got := suspectSet(DetectSuspects(g, []string{"a"}, 3, rev)); !got["b"] || !got["c"] {
		t.Fatalf("maxDepth=3: got %v, want b and c", got)
	}
	if got := DetectSuspects(g, []string{"a"}, 0, rev); len(got) != 0 {
		t.Fatalf("maxDepth=0 from healthy a: got %v, want none", got)
	}
}

func TestDetectSuspectsHealthyNodePrunesSubtree(t *testing.T) {
	// The only path to the failing node runs through a healthy node,
	// so BFS must prune there instead of blaming the whole subtree.
	g := &Graph{
		Nodes: map[string]*Node{
			"gw":      {ID: "gw", StatusClass: "2xx"},
			"healthy": {ID: "healthy", StatusClass: "2xx"},
			"bad":     {ID: "bad", StatusClass: "5xx"},
		},
		Edges: map[string][]string{"gw": {"healthy"}, "healthy": {"bad"}},
	}
	if got := DetectSuspects(g, []string{"gw"}, 5, buildReverseEdges(g.Edges)); len(got) != 0 {
		t.Fatalf("healthy prune: got %v, want no suspects", got)
	}
}

func TestDetectSuspectsStatusClasses(t *testing.T) {
	for _, status := range []string{"5xx", "503", "504", "timeout", "connection_error", "down"} {
		g := &Graph{Nodes: map[string]*Node{"svc": {ID: "svc", StatusClass: status}}}
		if got := DetectSuspects(g, []string{"svc"}, 1, nil); len(got) != 1 {
			t.Fatalf("status %q: got %v, want svc suspect", status, got)
		}
	}
	for _, status := range []string{"", "2xx", "200", "4xx", "404"} {
		g := &Graph{Nodes: map[string]*Node{"svc": {ID: "svc", StatusClass: status}}}
		if got := DetectSuspects(g, []string{"svc"}, 1, nil); len(got) != 0 {
			t.Fatalf("status %q: got %v, want no suspects", status, got)
		}
	}
}

func TestDetectSuspectsBoundaries(t *testing.T) {
	if got := DetectSuspects(nil, []string{"a"}, 3, nil); len(got) != 0 {
		t.Fatalf("nil graph: got %v, want none", got)
	}
	g := &Graph{Nodes: map[string]*Node{"a": {ID: "a", StatusClass: "5xx"}}}
	if got := DetectSuspects(g, nil, 3, nil); len(got) != 0 {
		t.Fatalf("no impacted: got %v, want none", got)
	}
	if got := DetectSuspects(g, []string{"ghost"}, 3, nil); len(got) != 0 {
		t.Fatalf("unknown impacted node: got %v, want none", got)
	}
	// Cycles and duplicate impacted entries terminate with one suspect.
	cyclic := &Graph{
		Nodes: map[string]*Node{
			"a": {ID: "a", StatusClass: "5xx"},
			"b": {ID: "b", StatusClass: "timeout"},
		},
		Edges: map[string][]string{"a": {"b"}, "b": {"a"}},
	}
	got := DetectSuspects(cyclic, []string{"a", "a"}, 10, buildReverseEdges(cyclic.Edges))
	if set := suspectSet(got); len(got) != 2 || !set["a"] || !set["b"] {
		t.Fatalf("cycle: got %v, want a and b once each", got)
	}
}

func TestDetectSuspectsWeightedOrdersByEdgeReliability(t *testing.T) {
	// Both callers depend on the impacted service. Edge weight is
	// (1-successRatio), so the unreliable edge is cheaper to traverse
	// and its caller ranks most suspicious (first).
	g := &Graph{
		Nodes: map[string]*Node{
			"db":       {ID: "db", StatusClass: "5xx"},
			"flaky":    {ID: "flaky", StatusClass: "5xx"},
			"reliable": {ID: "reliable", StatusClass: "2xx"},
		},
		Edges: map[string][]string{"flaky": {"db"}, "reliable": {"db"}},
		EdgeDetails: map[string]*EdgeDetail{
			"flaky->db":    {SuccessRatio: 0.1, Confidence: 0.9},
			"reliable->db": {SuccessRatio: 0.99, Confidence: 0.9},
		},
	}
	got := DetectSuspectsWeighted(g, buildReverseEdges(g.Edges), []string{"db"}, 3)
	if len(got) != 2 || got[0] != "flaky" || got[1] != "reliable" {
		t.Fatalf("weighted order: got %v, want [flaky reliable]", got)
	}
}

func TestDetectSuspectsWeightedDepthAndBoundaries(t *testing.T) {
	g := &Graph{
		Nodes: map[string]*Node{
			"db":    {ID: "db"},
			"api":   {ID: "api"},
			"gw":    {ID: "gw"},
			"other": {ID: "other"},
		},
		Edges: map[string][]string{"api": {"db"}, "gw": {"api"}},
	}
	rev := buildReverseEdges(g.Edges)
	if got := DetectSuspectsWeighted(g, rev, []string{"db"}, 0); len(got) != 0 {
		t.Fatalf("maxDepth=0: got %v, want none", got)
	}
	if got := DetectSuspectsWeighted(g, rev, []string{"db"}, 1); len(got) != 1 || got[0] != "api" {
		t.Fatalf("maxDepth=1: got %v, want [api] only", got)
	}
	got := DetectSuspectsWeighted(g, rev, []string{"db"}, 5)
	if len(got) != 2 || got[0] != "api" || got[1] != "gw" {
		t.Fatalf("maxDepth=5: got %v, want [api gw], impacted/unreached excluded", got)
	}
	if got := DetectSuspectsWeighted(nil, rev, []string{"db"}, 3); len(got) != 0 {
		t.Fatalf("nil graph: got %v, want none", got)
	}
	if got := DetectSuspectsWeighted(g, rev, nil, 3); len(got) != 0 {
		t.Fatalf("no impacted: got %v, want none", got)
	}
}

func TestDecayEvidence(t *testing.T) {
	nowMs := float64(time.Now().UnixMilli())
	fresh := func() map[string]interface{} { return map[string]interface{}{"timestamp": nowMs} }

	if got := decayEvidence(nil); got != 0 {
		t.Fatalf("empty: got %v, want 0", got)
	}
	if got := decayEvidence([]map[string]interface{}{fresh()}); math.Abs(got-0.2) > 0.01 {
		t.Fatalf("one fresh signal: got %v, want ~0.2", got)
	}
	five := []map[string]interface{}{fresh(), fresh(), fresh(), fresh(), fresh()}
	if got := decayEvidence(five); got < 0.99 || got > 1.0 {
		t.Fatalf("five fresh signals: got %v, want ~1 capped", got)
	}
	tenMinAgo := map[string]interface{}{"timestamp": nowMs - 10*60*1000}
	want := math.Exp(-1) / 5 // lambda=0.1/min over 10 minutes
	if got := decayEvidence([]map[string]interface{}{tenMinAgo}); math.Abs(got-want) > 0.01 {
		t.Fatalf("10min old: got %v, want ~%v", got, want)
	}
	// Unknown-age signals get half credit: 0.5/5.
	if got := decayEvidence([]map[string]interface{}{{"timestamp": "soon"}}); got != 0.1 {
		t.Fatalf("unknown age: got %v, want 0.1", got)
	}
	// A future timestamp (clock skew) must not outscore a fresh signal.
	future := map[string]interface{}{"timestamp": nowMs + 10*60*1000}
	if got := decayEvidence([]map[string]interface{}{future}); got > 0.21 {
		t.Fatalf("future signal: got %v, want clamped to fresh (~0.2)", got)
	}
}

func TestScoreCandidateFormula(t *testing.T) {
	// evidence*0.5 + impact*0.3 + errorRate*0.2, evidence saturated at 1.
	if got := scoreCandidate(0, 0, 0, 0); got != 0 {
		t.Fatalf("zero: got %v", got)
	}
	if got := scoreCandidate(10, 1, 1, 0); math.Abs(got-1.0) > 1e-9 {
		t.Fatalf("full: got %v, want 1", got)
	}
	if got := scoreCandidate(100, 0, 0, 0); got != 0.5 {
		t.Fatalf("evidence saturation: got %v, want 0.5", got)
	}
	// Decayed evidence wins over a small raw count.
	if got := scoreCandidate(1, 0, 0, 0.8); math.Abs(got-0.4) > 1e-9 {
		t.Fatalf("decayed dominates: got %v, want 0.4", got)
	}
}

func TestClassifyFault(t *testing.T) {
	cases := []struct {
		status string
		err    float64
		want   FaultType
	}{
		{"down", 0, FaultServiceDown},
		{"connection_error", 0.9, FaultServiceDown},
		{"timeout", 0.9, FaultTimeout},
		{"504", 0.81, FaultTimeout},
		{"timeout", 0.8, FaultLatencyAnomaly},
		{"5xx", 0.51, FaultHighErrorRate},
		{"503", 0.5, FaultCascading},
		{"2xx", 0.2, FaultTransient},
		{"2xx", 0.1, FaultLatencyAnomaly},
		{"2xx", 0.31, FaultLatencyAnomaly},
		{"", 0, FaultLatencyAnomaly},
	}
	for _, tc := range cases {
		if got := ClassifyFault(tc.status, tc.err, 100); got != tc.want {
			t.Fatalf("ClassifyFault(%q,%v): got %v, want %v", tc.status, tc.err, got, tc.want)
		}
	}
}

func TestMeetsExpectedSignal(t *testing.T) {
	healthy := Signal{StatusClass: "2xx", ErrorRate: 0.01, LatencyP95: 120}
	cases := []struct {
		condition string
		signal    Signal
		want      bool
	}{
		{"", healthy, true},
		{"2xx", healthy, true},
		{"2xx", Signal{StatusClass: "5xx", ErrorRate: 0.01}, false},
		{"2xx", Signal{StatusClass: "2xx", ErrorRate: 0.05}, false},
		{"latency<200ms", healthy, true},
		{"latency<100ms", healthy, false},
		{"latency<200ms", Signal{StatusClass: "timeout", LatencyP95: 50}, false},
		{"errorRate<0.05", healthy, true},
		{"errorRate<0.005", healthy, false},
		{"latency<abc", healthy, true}, // malformed threshold falls back to health
		{"unknown-condition", healthy, true},
		{"unknown-condition", Signal{StatusClass: "5xx"}, false},
	}
	for _, tc := range cases {
		if got := meetsExpectedSignal(tc.condition, tc.signal); got != tc.want {
			t.Fatalf("meetsExpectedSignal(%q,%+v): got %v, want %v", tc.condition, tc.signal, got, tc.want)
		}
	}
}

func TestPhaseTransitionsFromEvidence(t *testing.T) {
	if to, ok := nextEvidencePhase(PhaseDetecting, 0, ""); !ok || to != PhaseNarrowing {
		t.Fatalf("DETECTING: got %v,%v want NARROWING,true", to, ok)
	}
	if to, ok := nextEvidencePhase(PhaseNarrowing, confidenceThreshold, "svc-db"); !ok || to != PhaseConfirmed {
		t.Fatalf("NARROWING at threshold: got %v,%v want CONFIRMED,true", to, ok)
	}
	if _, ok := nextEvidencePhase(PhaseNarrowing, confidenceThreshold-0.01, "svc-db"); ok {
		t.Fatal("NARROWING below threshold must not advance")
	}
	if _, ok := nextEvidencePhase(PhaseNarrowing, 1, ""); ok {
		t.Fatal("NARROWING with no best candidate must not advance")
	}
	for _, phase := range []Phase{PhaseConfirmed, PhaseTriaging, PhaseFixing, PhaseVerifying, PhaseResolved} {
		if _, ok := nextEvidencePhase(phase, 1, "svc-db"); ok {
			t.Fatalf("%s is not evidence-driven and must not auto-advance here", phase)
		}
	}
}

func TestAdvancePhaseWithoutDBIsNoop(t *testing.T) {
	// A Detector with no pool (unit tests, degraded startup) must not panic.
	d := &Detector{}
	d.advancePhase(context.Background(), "inc-1", "proj", "tenant", PhaseDetecting, PhaseNarrowing)
}

func TestHealthAndKeys(t *testing.T) {
	for _, s := range []string{"", "2xx", "200", "204"} {
		if !isHealthyStatus(s) {
			t.Fatalf("isHealthyStatus(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"5xx", "timeout", "down", "404"} {
		if isHealthyStatus(s) {
			t.Fatalf("isHealthyStatus(%q) = true, want false", s)
		}
	}
	if dedupKey("svc", "ns-a") == dedupKey("svc", "ns-b") {
		t.Fatal("dedup keys must be namespace-scoped")
	}
	if consecKey("svc", "ns") == dedupKey("svc", "ns") {
		t.Fatal("consec and dedup keys must not collide")
	}
	rev := buildReverseEdges(map[string][]string{"a": {"b", "c"}, "b": {"c"}})
	if len(rev["c"]) != 2 || len(rev["b"]) != 1 {
		t.Fatalf("reverse edges: got %v", rev)
	}
}
