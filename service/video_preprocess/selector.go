package video_preprocess

import (
	"context"
	"math"
	"slices"
)

// selectAdaptiveFrames reserves time coverage, then scene/motion events, then
// their neighbours. All phases share quality, time-gap and duplicate checks.
// Insufficient visual evidence (all black/blurred candidates) is the only
// condition that permits the caller to fall back to uniform-v1.
func selectAdaptiveFrames(ctx context.Context, analysis *VideoAnalysis, duration float64, budget, minimum int, cfg AnalysisConfig) ([]FrameCandidate, error) {
	if err := timeoutOrCancel(ctx); err != nil {
		return nil, err
	}
	candidates := analysis.Candidates
	var maxSharpness float64
	for i := range candidates {
		maxSharpness = max(maxSharpness, candidates[i].Sharpness)
	}
	// Keep time order and score order as indices into the same candidates.
	eligible := make([]int, 0, len(candidates))
	for i := range candidates {
		c := &candidates[i]
		if c.BlackRatio >= cfg.BlackThreshold {
			continue
		}
		if maxSharpness > 1 && c.Sharpness < maxSharpness*0.08 {
			continue
		}
		eligible = append(eligible, i)
	}
	if len(eligible) == 0 {
		return nil, nil
	}
	budget = min(budget, len(eligible))
	minimum = min(minimum, budget)
	selected := make([]FrameCandidate, 0, budget)
	conflicts := make([]candidateConflicts, len(candidates))
	cfg.MinGapSeconds = max(cfg.MinGapSeconds, 0.000001)
	// Temporal anchors guarantee representation from the whole clip rather than
	// allowing one burst of motion to consume the request's entire frame budget.
	anchors := min(budget, max(minimum, int(math.Ceil(float64(budget)*0.4))))
	for i := range anchors {
		if err := timeoutOrCancel(ctx); err != nil {
			return nil, err
		}
		target := (float64(i) + 0.5) * duration / float64(anchors)
		if i < minimum {
			target = (float64(i) + 0.5) * duration / float64(minimum)
		}
		best := -1
		bestValue := math.Inf(-1)
		for _, j := range eligible {
			c := &candidates[j]
			if !conflicts[j].fits(c, selected, &cfg, i >= minimum) {
				continue
			}
			value := c.Value - cfg.TemporalWeight*math.Abs(c.Timestamp-target)/max(duration/float64(anchors), 0.001)
			if value > bestValue {
				best, bestValue = j, value
			}
		}
		if best >= 0 {
			anchor := candidates[best]
			anchor.Value += cfg.TemporalWeight
			selected = append(selected, anchor)
		}
	}
	ranked := slices.Clone(eligible)
	slices.SortStableFunc(ranked, func(a, b int) int {
		if candidates[a].Value > candidates[b].Value {
			return -1
		}
		if candidates[a].Value < candidates[b].Value {
			return 1
		}
		return 0
	})
	changes := max(1, int(math.Ceil(float64(budget)*0.4)))
	for _, i := range ranked {
		if len(selected) >= budget || changes == 0 {
			break
		}
		if !conflicts[i].fits(&candidates[i], selected, &cfg, true) {
			continue
		}
		selected = append(selected, candidates[i])
		changes--
	}
	// Preserve context on both sides of the strongest event. A neighbour must
	// still be distinct, clear, non-black and separated by the configured gap.
	for _, eventIndex := range ranked[:budget] {
		if len(selected) >= budget {
			break
		}
		if err := timeoutOrCancel(ctx); err != nil {
			return nil, err
		}
		event := &candidates[eventIndex]
		if event.Scene+event.Motion < 0.05 {
			continue
		}
		for _, direction := range []float64{-1, 1} {
			if len(selected) >= budget {
				break
			}
			best := -1
			distance := math.Inf(1)
			for _, i := range eligible {
				c := &candidates[i]
				delta := (c.Timestamp - event.Timestamp) * direction
				if delta <= 0 || delta >= distance || !conflicts[i].fits(c, selected, &cfg, true) {
					continue
				}
				best, distance = i, delta
			}
			if best >= 0 {
				selected = append(selected, candidates[best])
			}
		}
	}
	// Fill unused capacity only with distinct content. A static clip keeps its
	// minimum temporal anchors instead of manufacturing many duplicate frames.
	for _, i := range ranked {
		if len(selected) >= budget {
			break
		}
		if conflicts[i].fits(&candidates[i], selected, &cfg, true) {
			selected = append(selected, candidates[i])
		}
	}
	slices.SortFunc(selected, func(a, b FrameCandidate) int {
		if a.Timestamp < b.Timestamp {
			return -1
		}
		if a.Timestamp > b.Timestamp {
			return 1
		}
		return 0
	})
	if err := timeoutOrCancel(ctx); err != nil {
		return nil, err
	}
	return selected, nil
}

// The selection only grows until its final sort. Each candidate therefore
// needs to check each selected frame at most once across all phases.
type candidateConflicts struct {
	checked             int
	tooClose, duplicate bool
}

func (s *candidateConflicts) fits(candidate *FrameCandidate, selected []FrameCandidate, cfg *AnalysisConfig, deduplicate bool) bool {
	if s.tooClose || (deduplicate && s.duplicate) {
		return false
	}
	for i := s.checked; i < len(selected); i++ {
		other := &selected[i]
		if math.Abs(candidate.Timestamp-other.Timestamp) < cfg.MinGapSeconds {
			s.tooClose = true
			return false
		}
		// Minimum anchors permit duplicates, but subsequent selections
		// must still honour duplicates found during that phase.
		if !s.duplicate && duplicateCandidate(*candidate, *other, cfg.DuplicateThreshold) {
			s.duplicate = true
			if deduplicate {
				return false
			}
		}
	}
	s.checked = len(selected)
	return true
}

// selectUniformCandidates keeps fallback on the same source timeline, even
// when a sparse or single-frame clip has fewer candidates than its budget.
func selectUniformCandidates(candidates []FrameCandidate, duration float64, budget int) []FrameCandidate {
	budget = min(budget, len(candidates))
	selected := make([]FrameCandidate, 0, budget)
	next := 0
	for i := range budget {
		target := (float64(i) + 0.5) * duration / float64(budget)
		best := next
		// Leave enough distinct source frames for the remaining targets.
		last := len(candidates) - (budget - i)
		for j := next + 1; j <= last; j++ {
			if math.Abs(candidates[j].Timestamp-target) < math.Abs(candidates[best].Timestamp-target) {
				best = j
			}
			// Validated source timestamps are monotone. Once we reach the
			// target, later frames cannot be closer or win a tie.
			if candidates[j].Timestamp >= target {
				break
			}
		}
		candidate := candidates[best]
		candidate.Value = 0
		selected = append(selected, candidate)
		next = best + 1
	}
	return selected
}
