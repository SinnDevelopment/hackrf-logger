// Package autogain picks LNA/VGA/amp settings that suit the currently connected
// antenna by measuring short captures at several gain settings and scoring each
// by usable dynamic range.
//
// The driving insight (confirmed empirically): with strong nearby signals,
// too much gain overloads the HackRF front end — the noise floor climbs faster
// than the signal peaks, spurs multiply, and the usable range collapses. Usable
// dynamic range (a high percentile of the per-bin peak hold minus the median
// noise floor) is maximized at the gain that's high enough to lift weak signals
// but low enough to avoid overload, which is exactly the setting we want.
package autogain

import (
	"math"
	"sort"

	"hackrf-logger/internal/dsp"
)

// Candidate is one gain setting to evaluate.
type Candidate struct {
	Amp bool
	LNA int
	VGA int
}

// Metrics summarizes a capture taken at a Candidate's gain setting.
type Metrics struct {
	FloorDB float64 // median per-bin mean power (the noise floor)
	PeakDB  float64 // 99.5th percentile of per-bin peak hold
	DR      float64 // usable dynamic range = PeakDB - FloorDB
	Spurs   int     // constant strong bins (likely internal birdies)
	Frames  int     // frames measured
	Bins    int
}

// Result pairs a Candidate with its measured Metrics.
type Result struct {
	Candidate Candidate
	Metrics   Metrics
}

// DefaultCandidates is a coarse low-to-high sweep of valid gain settings (LNA in
// 8 dB steps, VGA in 2 dB steps), including a couple of amp-on low-gain points
// to catch the weak-signal case. It is intentionally small so calibration is
// quick.
func DefaultCandidates() []Candidate {
	return []Candidate{
		{Amp: false, LNA: 8, VGA: 24},
		{Amp: false, LNA: 16, VGA: 24},
		{Amp: false, LNA: 24, VGA: 24},
		{Amp: false, LNA: 24, VGA: 40},
		{Amp: false, LNA: 32, VGA: 30},
		{Amp: false, LNA: 32, VGA: 40},
		{Amp: false, LNA: 40, VGA: 40},
		{Amp: true, LNA: 16, VGA: 20},
		{Amp: true, LNA: 24, VGA: 30},
	}
}

// emptyBinFloor matches dsp.logPower's clamp for zero-magnitude bins; such bins
// are ignored when estimating the noise floor and peak.
const emptyBinFloor = -190.0

// Measure aggregates a set of frames into Metrics. Frames whose bin count
// differs from the first frame are ignored.
func Measure(frames []*dsp.Frame) Metrics {
	if len(frames) == 0 {
		return Metrics{}
	}
	n := len(frames[0].Powers)
	if n == 0 {
		return Metrics{}
	}

	mean := make([]float64, n)
	m2 := make([]float64, n)
	peak := make([]float64, n)
	for i := range peak {
		peak[i] = math.Inf(-1)
	}

	cnt := 0
	for _, f := range frames {
		if len(f.Powers) != n {
			continue
		}
		cnt++
		for i, p := range f.Powers {
			// Welford online mean/variance.
			d := p - mean[i]
			mean[i] += d / float64(cnt)
			m2[i] += d * (p - mean[i])
			if p > peak[i] {
				peak[i] = p
			}
		}
	}
	if cnt == 0 {
		return Metrics{Bins: n}
	}

	floor := median(filterAbove(mean, emptyBinFloor))
	peakHi := percentile(filterAbove(peak, emptyBinFloor), 0.995)

	spurs := 0
	for i := 0; i < n; i++ {
		std := math.Sqrt(m2[i] / float64(cnt))
		if mean[i]-floor > 10 && std < 1.0 {
			spurs++
		}
	}

	return Metrics{
		FloorDB: floor,
		PeakDB:  peakHi,
		DR:      peakHi - floor,
		Spurs:   spurs,
		Frames:  cnt,
		Bins:    n,
	}
}

// Best chooses the result with the greatest usable dynamic range. Among results
// within tolerance of the best DR it prefers fewer spurs, then lower total gain
// (less gain means less power draw and fewer spurs for the same result). It
// returns ok=false if no result has enough frames to trust.
func Best(results []Result) (Result, bool) {
	const minFrames = 3
	var best Result
	found := false
	for _, r := range results {
		if r.Metrics.Frames < minFrames {
			continue
		}
		if !found || better(r, best) {
			best, found = r, true
		}
	}
	return best, found
}

func better(a, b Result) bool {
	const tol = 1.5 // dB
	switch {
	case a.Metrics.DR > b.Metrics.DR+tol:
		return true
	case b.Metrics.DR > a.Metrics.DR+tol:
		return false
	case a.Metrics.Spurs != b.Metrics.Spurs:
		return a.Metrics.Spurs < b.Metrics.Spurs
	default:
		return gainScore(a.Candidate) < gainScore(b.Candidate)
	}
}

// gainScore is a rough total-gain ordering used only as a tie-break.
func gainScore(c Candidate) int {
	g := c.LNA + c.VGA
	if c.Amp {
		g += 14
	}
	return g
}

func filterAbove(v []float64, floor float64) []float64 {
	out := make([]float64, 0, len(v))
	for _, x := range v {
		if x > floor && !math.IsInf(x, 0) {
			out = append(out, x)
		}
	}
	return out
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	return s[len(s)/2]
}

func percentile(v []float64, q float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	idx := int(q * float64(len(s)-1))
	if idx < 0 {
		idx = 0
	}
	if idx >= len(s) {
		idx = len(s) - 1
	}
	return s[idx]
}
