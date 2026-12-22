package main

import (
	"container/heap"
	"math"
	"sort"
)

type Candidate struct {
	ID           string
	Evidence     int
	Impact       float64   // callerCount / totalNodes
	ErrorRate    float64
	CallerScores []float64 // the confidence scores of failing callers
}

// Score computes a PageRank-inspired weighted score for an RCA candidate.
// A service that MANY FAILING callers all depend on scores higher than one with few callers.
func Score(c Candidate) float64 {
	// Direct evidence (time-normalized, saturates at 10)
	evidenceNorm := math.Max(0, math.Min(float64(c.Evidence)/10.0, 1.0))

	// Propagated fault signal: average of failing callers' raw scores
	// If 3 failing callers all depend on this service, their combined failure propagates
	propagation := 0.0
	if len(c.CallerScores) > 0 {
		sum := 0.0
		for _, s := range c.CallerScores {
			sum += s
		}
		propagation = math.Max(0, math.Min(sum/float64(len(c.CallerScores)), 1.0))
	}

	// Weighted formula: evidence 40%, propagation 35%, impact 15%, errorRate 10%
	return evidenceNorm*0.40 + propagation*0.35 + c.Impact*0.15 + c.ErrorRate*0.10
}

// candidateHeap is a min-heap of RankedCandidate ordered by ascending Confidence.
// Used by TopKCandidates to maintain the k highest-confidence candidates in O(n log k).
// scoredCandidate pairs a candidate with its score so sorting and the
// top-k heap never separate a score from the candidate it belongs to.
type scoredCandidate struct {
	candidate Candidate
	score     float64
}

type candidateHeap []scoredCandidate

func (h candidateHeap) Len() int { return len(h) }
func (h candidateHeap) Less(i, j int) bool {
	if h[i].score != h[j].score {
		return h[i].score < h[j].score
	}
	// Deterministic tie-break: the larger ID is evicted first, so the
	// survivors match Rank's ascending-ID order for tied scores.
	return h[i].candidate.ID > h[j].candidate.ID
}
func (h candidateHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *candidateHeap) Push(x interface{}) {
	*h = append(*h, x.(scoredCandidate))
}
func (h *candidateHeap) Pop() interface{} {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

// TopKCandidates returns the top k highest-confidence candidates in O(n log k).
// Falls back to Rank when k <= 0 or k >= len(candidates).
func TopKCandidates(candidates []Candidate, k int) []Candidate {
	if k <= 0 || k >= len(candidates) {
		return Rank(candidates)
	}
	h := &candidateHeap{}
	heap.Init(h)
	for _, c := range candidates {
		heap.Push(h, scoredCandidate{candidate: c, score: Score(c)})
		if h.Len() > k {
			heap.Pop(h) // remove the lowest-confidence entry
		}
	}
	result := make([]Candidate, h.Len())
	for i := h.Len() - 1; i >= 0; i-- {
		result[i] = heap.Pop(h).(scoredCandidate).candidate
	}
	return result
}

// Rank returns candidates sorted by descending score.
func Rank(candidates []Candidate) []Candidate {
	if len(candidates) == 0 {
		return candidates
	}
	// Score each candidate once and sort the pairs. (Sorting the
	// candidates against a separate scores slice indexed by position
	// compares the wrong scores as soon as elements swap.)
	scored := make([]scoredCandidate, len(candidates))
	for i, c := range candidates {
		scored[i] = scoredCandidate{candidate: c, score: Score(c)}
	}
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].candidate.ID < scored[j].candidate.ID
	})
	out := make([]Candidate, len(scored))
	for i, s := range scored {
		out[i] = s.candidate
	}
	return out
}
