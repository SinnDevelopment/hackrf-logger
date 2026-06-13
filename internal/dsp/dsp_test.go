package dsp

import (
	"encoding/binary"
	"math"
	"testing"
	"time"
)

func TestIsPowerOfTwo(t *testing.T) {
	cases := map[int]bool{1: true, 2: true, 3: false, 8: true, 20: false, 1024: true, 0: false, -2: false}
	for n, want := range cases {
		if got := IsPowerOfTwo(n); got != want {
			t.Errorf("IsPowerOfTwo(%d) = %v, want %v", n, got, want)
		}
	}
}

func TestNearestPowerOfTwo(t *testing.T) {
	cases := map[int]int{1: 1, 3: 4, 20: 16, 24: 32, 100: 128, 200: 256, 5: 4}
	for n, want := range cases {
		if got := nearestPowerOfTwo(n); got != want {
			t.Errorf("nearestPowerOfTwo(%d) = %d, want %d", n, got, want)
		}
	}
}

func TestPlanSweep(t *testing.T) {
	cfg := PlanSweep(5150, 5895, 1_000_000)
	if !IsPowerOfTwo(cfg.NumFFTBins) {
		t.Fatalf("NumFFTBins=%d not a power of two", cfg.NumFFTBins)
	}
	if cfg.NumFFTBins != 16 {
		t.Errorf("NumFFTBins=%d, want 16 (nearest 2^n to 20)", cfg.NumFFTBins)
	}
	// 1 + (5895-5150-1)/20 = 38 steps -> high edge 5150 + 38*20 = 5910.
	if cfg.StepCount != 38 {
		t.Errorf("StepCount=%d, want 38", cfg.StepCount)
	}
	if cfg.FreqMaxMHz != 5910 {
		t.Errorf("FreqMaxMHz=%d, want 5910", cfg.FreqMaxMHz)
	}
	if cfg.StartFreqHz() != 5_150_000_000 {
		t.Errorf("StartFreqHz=%d, want 5150000000", cfg.StartFreqHz())
	}
}

// TestFFTTonePeaksAtBin verifies the radix-2 FFT puts a pure complex tone's
// energy in the expected output bin, with the same bin ordering as FFTW forward.
func TestFFTTonePeaksAtBin(t *testing.T) {
	const n = 256
	for _, k0 := range []int{1, 7, 64, 200} {
		re := make([]float64, n)
		im := make([]float64, n)
		for i := 0; i < n; i++ {
			ang := 2 * math.Pi * float64(k0) * float64(i) / float64(n)
			re[i] = math.Cos(ang)
			im[i] = math.Sin(ang)
		}
		fftRadix2(re, im)
		peak, peakIdx := -1.0, -1
		for i := 0; i < n; i++ {
			mag := re[i]*re[i] + im[i]*im[i]
			if mag > peak {
				peak, peakIdx = mag, i
			}
		}
		if peakIdx != k0 {
			t.Errorf("tone at bin %d peaked at %d", k0, peakIdx)
		}
	}
}

// makeToneBlock builds a synthetic sweep block whose IQ samples are a complex
// tone at FFT bin k0, with the standard 0x7F 0x7F + LE frequency header.
func makeToneBlock(freqHz uint64, n, k0 int) []byte {
	block := make([]byte, BytesPerBlock)
	block[0], block[1] = 0x7F, 0x7F
	binary.LittleEndian.PutUint64(block[2:10], freqHz)
	off := BytesPerBlock - n*2
	for i := 0; i < n; i++ {
		ang := 2 * math.Pi * float64(k0) * float64(i) / float64(n)
		block[off+2*i] = byte(int8(clampInt8(127 * math.Cos(ang))))
		block[off+2*i+1] = byte(int8(clampInt8(127 * math.Sin(ang))))
	}
	return block
}

func clampInt8(v float64) float64 {
	if v > 127 {
		return 127
	}
	if v < -128 {
		return -128
	}
	return math.Round(v)
}

// TestProcessorToneMapsToAbsoluteFreq feeds a tone whose FFT bin lands in
// segment A of the decode and asserts the assembled frame's peak sits at the
// correct absolute frequency, exercising the full hackrf_sweep-compatible
// pwr-index + frequency mapping.
func TestProcessorToneMapsToAbsoluteFreq(t *testing.T) {
	cfg := PlanSweep(5150, 5170, 39_063) // 20e6/39063 ~= 512 bins
	if cfg.NumFFTBins != 512 {
		t.Fatalf("expected 512 FFT bins, got %d", cfg.NumFFTBins)
	}
	n := cfg.NumFFTBins
	quarter := n / 4
	i := quarter / 2 // a bin safely inside segment A
	k0 := 1 + (n*5)/8 + i

	start := cfg.StartFreqHz()
	block := makeToneBlock(start, n, k0)

	p := NewProcessor(cfg)
	p.now = func() time.Time { return time.Unix(1700000000, 0) }

	if f := p.ProcessBlock(block); f != nil {
		t.Fatalf("first start block should not flush a frame")
	}
	// A second start block completes sweep 1.
	frame := p.ProcessBlock(makeToneBlock(start, n, k0))
	if frame == nil {
		t.Fatal("second start block should flush the first sweep")
	}

	wantFreq := float64(start) + (float64(i)+0.5)*cfg.BinWidthHz
	gotFreq := frame.peakBinHz()
	if math.Abs(gotFreq-wantFreq) > cfg.BinWidthHz {
		t.Errorf("peak at %.0f Hz, want ~%.0f Hz (bin width %.1f)", gotFreq, wantFreq, cfg.BinWidthHz)
	}
	if !frame.Time.Equal(time.Unix(1700000000, 0)) {
		t.Errorf("frame time = %v, want injected clock", frame.Time)
	}
	// One block decoded -> two quarter-band segments.
	if len(frame.Freqs) != quarter*2 {
		t.Errorf("frame has %d bins, want %d", len(frame.Freqs), quarter*2)
	}
}

// TestProcessorIgnoresInvalidBlocks ensures non-header blocks are skipped.
func TestProcessorIgnoresInvalidBlocks(t *testing.T) {
	cfg := PlanSweep(5150, 5170, 1_000_000)
	p := NewProcessor(cfg)
	junk := make([]byte, BytesPerBlock) // no 0x7F 0x7F header
	if f := p.ProcessBlock(junk); f != nil {
		t.Error("invalid block should not produce a frame")
	}
	short := make([]byte, 4)
	if f := p.ProcessBlock(short); f != nil {
		t.Error("short block should not produce a frame")
	}
}
