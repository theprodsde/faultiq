package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func approx(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("%s: got %v, want %v", name, got, want)
	}
}

// The live formula in ranker.go is evidence 40% + propagation 35% +
// impact 15% + errorRate 10% (not the older 50/30/20 split in issue #5).
func TestScoreFormula(t *testing.T) {
	approx(t, "zero evidence", Score(Candidate{ID: "a"}), 0)
	approx(t, "half evidence", Score(Candidate{Evidence: 5}), 0.20)
	approx(t, "saturated evidence", Score(Candidate{Evidence: 10}), 0.40)
	approx(t, "evidence saturates above 10", Score(Candidate{Evidence: 100}), 0.40)
	approx(t, "full house", Score(Candidate{
		Evidence: 10, Impact: 1, ErrorRate: 1, CallerScores: []float64{1},
	}), 1.0)
	approx(t, "propagation is the caller average", Score(Candidate{
		CallerScores: []float64{0.2, 0.4},
	}), 0.3*0.35)
	approx(t, "propagation caps at 1", Score(Candidate{
		CallerScores: []float64{2, 2},
	}), 0.35)
	approx(t, "impact and error rate", Score(Candidate{Impact: 0.5, ErrorRate: 0.5}), 0.125)
}

func TestScoreClampsNegativeInputs(t *testing.T) {
	// Negative evidence / caller scores are caller bugs; they must not
	// drag a candidate below the score its real signals earn.
	approx(t, "negative evidence", Score(Candidate{Evidence: -5, Impact: 1}), 0.15)
	approx(t, "negative caller score", Score(Candidate{CallerScores: []float64{-1}}), 0)
}

func ids(candidates []Candidate) []string {
	out := make([]string, len(candidates))
	for i, c := range candidates {
		out[i] = c.ID
	}
	return out
}

func TestRankExactOrderAndNoMutation(t *testing.T) {
	in := []Candidate{
		{ID: "low", Evidence: 1},
		{ID: "top", Evidence: 10, Impact: 1, ErrorRate: 1, CallerScores: []float64{1}},
		{ID: "mid", Evidence: 5, Impact: 0.5},
		{ID: "second", Evidence: 10},
		{ID: "zero"},
	}
	ranked := Rank(in)
	want := []string{"top", "second", "mid", "low", "zero"}
	got := ids(ranked)
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("rank order: got %v, want %v", got, want)
		}
	}
	if in[0].ID != "low" || in[1].ID != "top" {
		t.Fatalf("Rank mutated its input: %v", ids(in))
	}
}

func TestRankEdgeCases(t *testing.T) {
	if got := Rank(nil); len(got) != 0 {
		t.Fatalf("Rank(nil) = %v, want empty", got)
	}
	single := Rank([]Candidate{{ID: "only", Evidence: 3}})
	if len(single) != 1 || single[0].ID != "only" {
		t.Fatalf("single candidate: got %v", ids(single))
	}
	// Tied scores break deterministically by ID so map-fed callers
	// (the /rank handler) get a stable root cause.
	tied := Rank([]Candidate{
		{ID: "zeta", Evidence: 5},
		{ID: "alpha", Evidence: 5},
		{ID: "mid", Evidence: 5},
	})
	if got := ids(tied); got[0] != "alpha" || got[1] != "mid" || got[2] != "zeta" {
		t.Fatalf("tied order: got %v, want [alpha mid zeta]", got)
	}
}

func TestTopKCandidates(t *testing.T) {
	in := []Candidate{
		{ID: "a", Evidence: 10, ErrorRate: 0.9, CallerScores: []float64{0.8}},
		{ID: "b", Evidence: 1},
		{ID: "c", Evidence: 8, Impact: 0.5},
		{ID: "d", Evidence: 5},
	}
	top2 := TopKCandidates(in, 2)
	if got := ids(top2); len(got) != 2 || got[0] != "a" || got[1] != "c" {
		t.Fatalf("top2: got %v, want [a c]", got)
	}
	// The full candidate must survive the heap round-trip, not just
	// ID/evidence/impact.
	if top2[0].ErrorRate != 0.9 || len(top2[0].CallerScores) != 1 || top2[0].CallerScores[0] != 0.8 {
		t.Fatalf("top candidate lost fields: %+v", top2[0])
	}
	for _, k := range []int{0, -1, 4, 99} {
		if got := TopKCandidates(in, k); len(got) != len(in) || got[0].ID != "a" {
			t.Fatalf("k=%d: got %v, want all ranked", k, ids(got))
		}
	}
	if got := TopKCandidates(nil, 3); len(got) != 0 {
		t.Fatalf("TopK(nil) = %v, want empty", got)
	}
}

func TestRankHandler(t *testing.T) {
	body := `{"incident_id":"inc-1","top_k":2,"services":{
		"svc-db":{"evidence_count":10,"impact":0.8,"error_rate":0.9,"caller_scores":[0.7]},
		"svc-api":{"evidence_count":2,"impact":0.2,"error_rate":0.1},
		"svc-cache":{"evidence_count":0,"impact":0,"error_rate":0}}}`
	rec := httptest.NewRecorder()
	rankHandler(rec, httptest.NewRequest(http.MethodPost, "/rank", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	var resp RankResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.IncidentID != "inc-1" || resp.RootCause != "svc-db" {
		t.Fatalf("response: %+v", resp)
	}
	if len(resp.Candidates) != 2 {
		t.Fatalf("top_k=2 must truncate, got %d candidates", len(resp.Candidates))
	}
	if resp.Candidates[0].Rank != 1 || resp.Candidates[1].Rank != 2 {
		t.Fatalf("ranks not assigned in order: %+v", resp.Candidates)
	}
	if resp.Candidates[0].Confidence <= resp.Candidates[1].Confidence {
		t.Fatalf("candidates not sorted by confidence: %+v", resp.Candidates)
	}
}

func TestRankHandlerRejectsBadRequests(t *testing.T) {
	cases := []struct {
		name   string
		method string
		body   string
		want   int
	}{
		{"wrong method", http.MethodGet, "", http.StatusMethodNotAllowed},
		{"invalid json", http.MethodPost, "{nope", http.StatusBadRequest},
		{"missing incident", http.MethodPost, `{"services":{"a":{}}}`, http.StatusBadRequest},
		{"missing services", http.MethodPost, `{"incident_id":"i1"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			rankHandler(rec, httptest.NewRequest(tc.method, "/rank", strings.NewReader(tc.body)))
			if rec.Code != tc.want {
				t.Fatalf("status %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestHealthHandler(t *testing.T) {
	rec := httptest.NewRecorder()
	healthHandler(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("health: status %d body %s", rec.Code, rec.Body.String())
	}
}
