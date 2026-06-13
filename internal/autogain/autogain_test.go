package autogain

import (
	"math"
	"testing"
	"time"

	"hackrf-logger/internal/dsp"
)

// synthFrames builds n frames of `bins` bins. Bin behaviors:
//   - most bins: flat noise at floorDB
//   - spurBin: constant high level (no variance) -> should count as a spur
//   - trafficBin: alternates between floor and a strong level -> high variance
func synthFrames(nFrames, bins int, floorDB, spurDB, trafficHi float64, spurBin, trafficBin int) []*dsp.Frame {
	freqs := make([]float64, bins)
	for i := range freqs {
		freqs[i] = 5_150_000_000 + float64(i)*100_000
	}
	frames := make([]*dsp.Frame, nFrames)
	for f := 0; f < nFrames; f++ {
		powers := make([]float64, bins)
		for i := range powers {
			powers[i] = floorDB
		}
		powers[spurBin] = spurDB
		if f%2 == 0 {
			powers[trafficBin] = trafficHi
		} else {
			powers[trafficBin] = floorDB
		}
		frames[f] = &dsp.Frame{Time: time.Unix(int64(f), 0), Freqs: freqs, Powers: powers}
	}
	return frames
}

func TestMeasure(t *testing.T) {
	frames := synthFrames(20, 200, -85, -25, -30, 100, 50)
	m := Measure(frames)

	if m.Frames != 20 {
		t.Errorf("Frames = %d, want 20", m.Frames)
	}
	if math.Abs(m.FloorDB-(-85)) > 1 {
		t.Errorf("FloorDB = %.1f, want ~-85", m.FloorDB)
	}
	// Peak (99.5pct) should reflect the strong bins (~-25..-30).
	if m.PeakDB > -20 || m.PeakDB < -35 {
		t.Errorf("PeakDB = %.1f, want ~-25..-30", m.PeakDB)
	}
	if m.DR < 45 {
		t.Errorf("DR = %.1f, want a wide range", m.DR)
	}
	// The constant strong bin should be flagged as a spur; the bursty one not.
	if m.Spurs != 1 {
		t.Errorf("Spurs = %d, want 1 (the constant bin)", m.Spurs)
	}
}

func TestMeasureEmpty(t *testing.T) {
	if m := Measure(nil); m.Frames != 0 || m.DR != 0 {
		t.Errorf("empty Measure = %+v, want zero", m)
	}
}

func TestBestPrefersDynamicRange(t *testing.T) {
	results := []Result{
		{Candidate{true, 40, 62}, Metrics{FloorDB: -31, PeakDB: -8, DR: 23, Spurs: 11, Frames: 50}},
		{Candidate{false, 32, 30}, Metrics{FloorDB: -66, PeakDB: -22, DR: 44, Spurs: 5, Frames: 50}},
		{Candidate{false, 24, 20}, Metrics{FloorDB: -77, PeakDB: -42, DR: 35, Spurs: 6, Frames: 50}},
	}
	best, ok := Best(results)
	if !ok {
		t.Fatal("expected a best result")
	}
	if best.Candidate.LNA != 32 || best.Candidate.VGA != 30 || best.Candidate.Amp {
		t.Errorf("best = %+v, want amp=false lna=32 vga=30", best.Candidate)
	}
}

func TestBestTieBreakLowerGain(t *testing.T) {
	// Two within DR tolerance (1.5 dB): prefer fewer spurs, then lower gain.
	results := []Result{
		{Candidate{false, 40, 40}, Metrics{DR: 44.0, Spurs: 5, Frames: 50}},
		{Candidate{false, 32, 30}, Metrics{DR: 43.0, Spurs: 5, Frames: 50}}, // lower gain, ~same DR
	}
	best, _ := Best(results)
	if best.Candidate.LNA != 32 {
		t.Errorf("tie-break picked lna=%d, want 32 (lower gain)", best.Candidate.LNA)
	}
}

func TestBestIgnoresThinCaptures(t *testing.T) {
	results := []Result{
		{Candidate{false, 40, 40}, Metrics{DR: 99, Frames: 1}}, // too few frames
		{Candidate{false, 24, 20}, Metrics{DR: 30, Frames: 50}},
	}
	best, ok := Best(results)
	if !ok || best.Candidate.LNA != 24 {
		t.Errorf("expected to ignore thin capture and pick lna=24, got %+v ok=%v", best.Candidate, ok)
	}
}

func TestDefaultCandidatesValid(t *testing.T) {
	for _, c := range DefaultCandidates() {
		if c.LNA < 0 || c.LNA > 40 || c.LNA%8 != 0 {
			t.Errorf("invalid LNA %d (must be 0-40 in 8 dB steps)", c.LNA)
		}
		if c.VGA < 0 || c.VGA > 62 || c.VGA%2 != 0 {
			t.Errorf("invalid VGA %d (must be 0-62 in 2 dB steps)", c.VGA)
		}
	}
}
