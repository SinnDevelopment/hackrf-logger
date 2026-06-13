package dsp

import (
	"encoding/binary"
	"math"
	"sort"
	"time"
)

// HackRF sweep constants, mirrored from hackrf_sweep.c so our host-side
// processing matches what the firmware produces in sweep mode.
const (
	SampleRateHz      = 20_000_000               // DEFAULT_SAMPLE_RATE_HZ
	BasebandFilterHz  = 15_000_000               // DEFAULT_BASEBAND_FILTER_BANDWIDTH
	BytesPerBlock     = 16384                    // BYTES_PER_BLOCK
	BlocksPerTransfer = 16                       // BLOCKS_PER_TRANSFER
	TuneStepMHz       = SampleRateHz / 1_000_000 // 20 MHz tuning step
	SweepOffsetHz     = 7_500_000                // OFFSET passed to hackrf_init_sweep
	FreqMaxLimitMHz   = 7250                     // FREQ_MAX_MHZ guard

	minFFTBins = 8
	maxFFTBins = 8192
)

// blockHeaderLen is the 10-byte "0x7F 0x7F + uint64 LE frequency" prefix on each
// sweep block.
const blockHeaderLen = 10

// SweepConfig is a fully resolved sweep plan. It is produced by PlanSweep and
// shared between the cgo layer (to program hackrf_init_sweep) and the
// Processor (to decode the resulting blocks identically).
type SweepConfig struct {
	FreqMinMHz int     // requested low edge, also the sweep start frequency
	FreqMaxMHz int     // high edge, rounded up to a whole number of tuning steps
	StepCount  int     // number of 20 MHz tuning steps per sweep
	NumFFTBins int     // FFT size (power of two)
	BinWidthHz float64 // resolution = SampleRateHz / NumFFTBins
}

// StartFreqHz is the header frequency that marks the beginning of each sweep.
func (c SweepConfig) StartFreqHz() uint64 { return uint64(c.FreqMinMHz) * 1_000_000 }

// PlanSweep resolves a user request (frequency range in MHz, desired bin width
// in Hz) into a concrete SweepConfig. The FFT size is snapped to the nearest
// power of two within [minFFTBins, maxFFTBins] so the radix-2 FFT applies, and
// the high edge is rounded up to a whole number of 20 MHz steps exactly as
// hackrf_sweep does.
func PlanSweep(freqMinMHz, freqMaxMHz, targetBinWidthHz int) SweepConfig {
	if freqMaxMHz <= freqMinMHz {
		freqMaxMHz = freqMinMHz + TuneStepMHz
	}
	if targetBinWidthHz <= 0 {
		targetBinWidthHz = 1_000_000
	}

	bins := nearestPowerOfTwo(SampleRateHz / targetBinWidthHz)
	if bins < minFFTBins {
		bins = minFFTBins
	}
	if bins > maxFFTBins {
		bins = maxFFTBins
	}

	stepCount := 1 + (freqMaxMHz-freqMinMHz-1)/TuneStepMHz
	adjustedMax := freqMinMHz + stepCount*TuneStepMHz

	return SweepConfig{
		FreqMinMHz: freqMinMHz,
		FreqMaxMHz: adjustedMax,
		StepCount:  stepCount,
		NumFFTBins: bins,
		BinWidthHz: float64(SampleRateHz) / float64(bins),
	}
}

// Frame is one fully assembled sweep across the configured band. Freqs holds bin
// center frequencies in Hz (ascending) and Powers the corresponding power in dB.
// The two slices are parallel and of equal length.
type Frame struct {
	Time   time.Time
	Freqs  []float64
	Powers []float64
}

// Processor decodes a stream of sweep blocks into Frames. It is not safe for
// concurrent use; feed it from a single goroutine.
type Processor struct {
	cfg     SweepConfig
	window  []float64
	re, im  []float64
	pwr     []float64
	startHz uint64

	started   bool
	sweepTime time.Time
	acc       map[int64]float64 // bin center Hz (rounded) -> power dB

	// now allows tests to inject a deterministic clock.
	now func() time.Time
}

// NewProcessor builds a Processor for the given resolved sweep plan.
func NewProcessor(cfg SweepConfig) *Processor {
	n := cfg.NumFFTBins
	return &Processor{
		cfg:     cfg,
		window:  hannWindow(n),
		re:      make([]float64, n),
		im:      make([]float64, n),
		pwr:     make([]float64, n),
		startHz: cfg.StartFreqHz(),
		acc:     make(map[int64]float64, cfg.StepCount*n),
		now:     time.Now,
	}
}

// Config returns the resolved sweep plan this Processor decodes.
func (p *Processor) Config() SweepConfig { return p.cfg }

// ProcessBlock consumes one 16384-byte sweep block. When the block marks the
// start of a new sweep and a previous sweep was in progress, the completed Frame
// is returned; otherwise it returns nil. Blocks without a valid header are
// ignored (returns nil).
func (p *Processor) ProcessBlock(block []byte) *Frame {
	if len(block) < blockHeaderLen+p.cfg.NumFFTBins*2 {
		return nil
	}
	if block[0] != 0x7F || block[1] != 0x7F {
		return nil
	}
	freq := binary.LittleEndian.Uint64(block[2:10])

	var completed *Frame
	if freq == p.startHz {
		if p.started && len(p.acc) > 0 {
			completed = p.flush()
		}
		p.started = true
		p.sweepTime = p.now()
	}
	if !p.started {
		return nil
	}
	if freq > FreqMaxLimitMHz*1_000_000 {
		return completed
	}

	p.decode(block, freq)
	return completed
}

// decode runs the FFT on a block's samples and scatters the two usable quarter
// bands into the accumulator, matching hackrf_sweep's rx_callback.
func (p *Processor) decode(block []byte, freq uint64) {
	n := p.cfg.NumFFTBins
	// hackrf_sweep uses the final num_fft_bins*2 bytes of the block.
	off := BytesPerBlock - n*2
	if off+n*2 > len(block) {
		off = len(block) - n*2
	}
	samples := block[off:]
	for i := 0; i < n; i++ {
		iv := float64(int8(samples[2*i]))
		qv := float64(int8(samples[2*i+1]))
		w := p.window[i]
		p.re[i] = iv * w / 128.0
		p.im[i] = qv * w / 128.0
	}
	fftRadix2(p.re, p.im)

	scale := 1.0 / float64(n)
	for i := 0; i < n; i++ {
		p.pwr[i] = logPower(p.re[i], p.im[i], scale)
	}

	bw := p.cfg.BinWidthHz
	quarter := n / 4

	// Segment A: covers [freq, freq + SampleRate/4), bins pwr[1 + 5N/8 + i].
	baseA := float64(freq)
	idxA := 1 + (n*5)/8
	for i := 0; i < quarter; i++ {
		center := baseA + (float64(i)+0.5)*bw
		p.acc[int64(center+0.5)] = p.pwr[idxA+i]
	}

	// Segment B: covers [freq + SampleRate/2, freq + 3*SampleRate/4),
	// bins pwr[1 + N/8 + i].
	baseB := float64(freq) + float64(SampleRateHz)/2
	idxB := 1 + n/8
	for i := 0; i < quarter; i++ {
		center := baseB + (float64(i)+0.5)*bw
		p.acc[int64(center+0.5)] = p.pwr[idxB+i]
	}
}

// flush turns the accumulator into a sorted Frame and resets it for the next
// sweep.
func (p *Processor) flush() *Frame {
	keys := make([]int64, 0, len(p.acc))
	for k := range p.acc {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })

	freqs := make([]float64, len(keys))
	powers := make([]float64, len(keys))
	for i, k := range keys {
		freqs[i] = float64(k)
		powers[i] = p.acc[k]
	}

	t := p.sweepTime
	if t.IsZero() {
		t = p.now()
	}
	p.acc = make(map[int64]float64, len(keys))
	return &Frame{Time: t, Freqs: freqs, Powers: powers}
}

// peakBinHz is a small helper used in tests: it returns the center frequency of
// the strongest bin in a frame.
func (f *Frame) peakBinHz() float64 {
	best := math.Inf(-1)
	var bestFreq float64
	for i, p := range f.Powers {
		if p > best {
			best = p
			bestFreq = f.Freqs[i]
		}
	}
	return bestFreq
}
