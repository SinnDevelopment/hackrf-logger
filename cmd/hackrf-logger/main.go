// Command hackrf-logger continuously sweeps the 5 GHz Wi-Fi spectrum with a
// HackRF One, logs the resulting power spectra to SQLite, and serves a live web
// dashboard (spectrum + waterfall).
//
// It drives libhackrf's hardware sweep mode directly (cgo) and computes the FFT
// in-process, so no external tools are shelled out.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"hackrf-logger/internal/autogain"
	"hackrf-logger/internal/dsp"
	"hackrf-logger/internal/hackrf"
	"hackrf-logger/internal/server"
	"hackrf-logger/internal/store"
)

type options struct {
	freqRange   string
	binWidthHz  int
	lna, vga    int
	amp         bool
	antenna     bool
	addr        string
	dbPath      string
	logInterval time.Duration
	ringFrames  int
	serial      string
	minDB       float64
	maxDB       float64
	fixedScale  bool
	autoGain    bool
	apiToken    string
	corsOrigin  string
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("hackrf-logger: ")

	var o options
	flag.StringVar(&o.freqRange, "f", "5150:5895", "frequency range MIN:MAX in MHz")
	flag.IntVar(&o.binWidthHz, "w", 100_000, "target FFT bin width in Hz (snapped to nearest power-of-two FFT size)")
	flag.IntVar(&o.lna, "lna", 32, "RX LNA (IF) gain in dB, 0-40 in 8 dB steps")
	flag.IntVar(&o.vga, "vga", 30, "RX VGA (baseband) gain in dB, 0-62 in 2 dB steps")
	flag.BoolVar(&o.amp, "amp", true, "enable the front-end RF amplifier (~11 dB)")
	flag.BoolVar(&o.antenna, "antenna-power", false, "enable antenna port DC power (for active antennas/amps)")
	flag.StringVar(&o.addr, "addr", ":8080", "HTTP listen address for the dashboard")
	flag.StringVar(&o.dbPath, "db", "./data/hackrf.db", "SQLite database path (empty to disable persistence)")
	flag.DurationVar(&o.logInterval, "log-interval", 2*time.Second, "minimum spacing between persisted frames")
	flag.IntVar(&o.ringFrames, "history", 600, "number of recent frames kept in memory for the live waterfall")
	flag.StringVar(&o.serial, "device", "", "HackRF serial number (suffix); empty selects the first device")
	flag.Float64Var(&o.minDB, "min-db", -110, "waterfall color floor in dB (only used with -max-db; otherwise auto-scaled)")
	flag.Float64Var(&o.maxDB, "max-db", -50, "waterfall color ceiling in dB (only used with -min-db; otherwise auto-scaled)")
	flag.BoolVar(&o.autoGain, "autogain", false, "probe gain settings at startup and pick the best for the connected antenna (overrides -lna/-vga/-amp)")
	flag.StringVar(&o.apiToken, "api-token", "", "require 'Authorization: Bearer <token>' on capture create/close/delete endpoints (empty disables auth)")
	flag.StringVar(&o.corsOrigin, "cors-origin", "*", "Access-Control-Allow-Origin for the API")
	flag.Parse()

	// Auto-scale by default; switch to a fixed color range only if the user
	// explicitly set -min-db or -max-db.
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "min-db" || f.Name == "max-db" {
			o.fixedScale = true
		}
	})

	if err := run(o); err != nil {
		log.Fatal(err)
	}
}

func run(o options) error {
	fmin, fmax, err := parseRange(o.freqRange)
	if err != nil {
		return err
	}
	cfg := dsp.PlanSweep(fmin, fmax, o.binWidthHz)
	log.Printf("sweep plan: %d-%d MHz, %d FFT bins, %.1f kHz resolution, %d steps/sweep",
		cfg.FreqMinMHz, cfg.FreqMaxMHz, cfg.NumFFTBins, cfg.BinWidthHz/1e3, cfg.StepCount)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Persistence (optional).
	var db *store.DB
	if o.dbPath != "" {
		db, err = store.OpenDB(o.dbPath)
		if err != nil {
			return fmt.Errorf("open database: %w", err)
		}
		defer db.Close()
		log.Printf("logging to %s", o.dbPath)
	} else {
		log.Print("persistence disabled (-db empty); live dashboard only")
	}

	// Device.
	dev, err := hackrf.Open(o.serial)
	if err != nil {
		return fmt.Errorf("open HackRF: %w", err)
	}
	defer func() {
		_ = dev.Close()
		hackrf.Exit()
	}()

	info, err := dev.Info()
	if err != nil {
		return fmt.Errorf("read device info: %w", err)
	}
	log.Printf("HackRF serial=%s board=%q firmware=%q", info.Serial, info.BoardID, info.Firmware)

	// Optionally probe gain settings for the connected antenna before the run.
	if o.autoGain {
		best, err := calibrateGain(ctx, dev, cfg, o.antenna)
		if err != nil {
			if ctx.Err() != nil {
				return nil // interrupted during calibration
			}
			log.Printf("auto-gain failed (%v); using -lna %d -vga %d amp=%v", err, o.lna, o.vga, o.amp)
		} else {
			o.lna, o.vga, o.amp = best.LNA, best.VGA, best.Amp
		}
	}

	if err := dev.Configure(o.lna, o.vga, o.amp, o.antenna); err != nil {
		return fmt.Errorf("configure device: %w", err)
	}
	log.Printf("gains: LNA %d dB, VGA %d dB, amp=%v", o.lna, o.vga, o.amp)

	st := store.New(db, store.Config{
		FreqMinHz:   int64(cfg.FreqMinMHz) * 1_000_000,
		FreqMaxHz:   int64(cfg.FreqMaxMHz) * 1_000_000,
		BinWidthHz:  cfg.BinWidthHz,
		NumBins:     cfg.NumFFTBins,
		LNA:         o.lna,
		VGA:         o.vga,
		Amp:         o.amp,
		Capacity:    o.ringFrames,
		LogInterval: o.logInterval,
		FixedScale:  o.fixedScale,
		FixedMinDB:  o.minDB,
		FixedMaxDB:  o.maxDB,
	})
	if o.fixedScale {
		log.Printf("fixed color scale: %.0f..%.0f dB", o.minDB, o.maxDB)
	}

	// Status callback for the dashboard.
	started := time.Now()
	rate := &rateMeter{}
	status := func() server.Status {
		uptime := time.Since(started).Seconds()
		// Report the assembled spectrum width once frames flow; before that,
		// fall back to the per-tune FFT size.
		numBins := cfg.NumFFTBins
		if f := st.Freqs(); len(f) > 0 {
			numBins = len(f)
		}
		return server.Status{
			Serial:       info.Serial,
			Board:        info.BoardID,
			Firmware:     info.Firmware,
			FreqMinHz:    int64(cfg.FreqMinMHz) * 1_000_000,
			FreqMaxHz:    int64(cfg.FreqMaxMHz) * 1_000_000,
			BinWidthHz:   cfg.BinWidthHz,
			NumBins:      numBins,
			LNA:          o.lna,
			VGA:          o.vga,
			Amp:          o.amp,
			SessionID:    st.SessionID(),
			Frames:       st.FrameCount(),
			SweepsPerSec: rate.rate(st.FrameCount()),
			Dropped:      dev.Dropped(),
			Streaming:    dev.IsStreaming(),
			UptimeSec:    uptime,
		}
	}

	// Capture finalizer: closes scheduled windows and re-arms recording after a
	// restart. No-op when persistence is disabled.
	go st.Maintain(ctx)

	// HTTP server.
	srv := server.New(st, db, status, server.Options{Token: o.apiToken, CORSOrigin: o.corsOrigin})
	httpServer := &http.Server{Addr: o.addr, Handler: srv.Handler()}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		log.Printf("dashboard on %s", displayAddr(o.addr))
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("http server error: %v", err)
			stop() // bring everything down if the listener fails
		}
	}()

	// Sweep until interrupted.
	superviseSweep(ctx, dev, st, cfg)

	// Graceful shutdown.
	log.Print("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutCtx)
	wg.Wait()
	return nil
}

// superviseSweep runs the sweep, restarting it with backoff if it stalls or
// fails, until ctx is cancelled.
func superviseSweep(ctx context.Context, dev *hackrf.Device, st *store.Store, cfg dsp.SweepConfig) {
	const (
		minBackoff   = 500 * time.Millisecond
		maxBackoff   = 10 * time.Second
		stallTimeout = 5 * time.Second
	)
	backoff := minBackoff

	for ctx.Err() == nil {
		if err := dev.StartSweep(cfg); err != nil {
			log.Printf("start sweep failed: %v (retrying in %s)", err, backoff)
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = nextBackoff(backoff, maxBackoff)
			continue
		}
		backoff = minBackoff // a clean start resets backoff

		err := pump(ctx, dev, st, dsp.NewProcessor(cfg), stallTimeout)
		_ = dev.Stop()
		if ctx.Err() != nil {
			return
		}
		log.Printf("sweep interrupted: %v (restarting)", err)
		if !sleepCtx(ctx, backoff) {
			return
		}
		backoff = nextBackoff(backoff, maxBackoff)
	}
}

// calibrateGain probes a set of gain settings against the connected antenna and
// returns the one with the best usable dynamic range. Each setting is measured
// from a short capture, so this takes a few seconds.
func calibrateGain(ctx context.Context, dev *hackrf.Device, cfg dsp.SweepConfig, antennaPower bool) (autogain.Candidate, error) {
	const (
		targetFrames = 60
		perProbe     = 3 * time.Second
	)
	cands := autogain.DefaultCandidates()
	log.Printf("auto-gain: probing %d gain settings (~%s each)...", len(cands), perProbe)

	var results []autogain.Result
	for _, c := range cands {
		if ctx.Err() != nil {
			return autogain.Candidate{}, ctx.Err()
		}
		if err := dev.Configure(c.LNA, c.VGA, c.Amp, antennaPower); err != nil {
			return autogain.Candidate{}, fmt.Errorf("configure during calibration: %w", err)
		}
		frames, err := collectFrames(ctx, dev, cfg, targetFrames, perProbe)
		if err != nil {
			if ctx.Err() != nil {
				return autogain.Candidate{}, ctx.Err()
			}
			log.Printf("auto-gain: amp=%v lna=%2d vga=%2d -> skipped (%v)", c.Amp, c.LNA, c.VGA, err)
			continue
		}
		m := autogain.Measure(frames)
		results = append(results, autogain.Result{Candidate: c, Metrics: m})
		log.Printf("auto-gain: amp=%-5v lna=%2d vga=%2d -> floor %6.1f dB | DR %4.1f dB | spurs %2d | %d frames",
			c.Amp, c.LNA, c.VGA, m.FloorDB, m.DR, m.Spurs, m.Frames)
	}

	best, ok := autogain.Best(results)
	if !ok {
		return autogain.Candidate{}, errors.New("no usable calibration captures")
	}
	log.Printf("auto-gain: selected amp=%v LNA=%d VGA=%d (dynamic range %.1f dB)",
		best.Candidate.Amp, best.Candidate.LNA, best.Candidate.VGA, best.Metrics.DR)
	return best.Candidate, nil
}

// collectFrames starts a sweep, gathers up to target frames (or until timeout),
// then stops and drains. The device must already be configured.
func collectFrames(ctx context.Context, dev *hackrf.Device, cfg dsp.SweepConfig, target int, timeout time.Duration) ([]*dsp.Frame, error) {
	if err := dev.StartSweep(cfg); err != nil {
		return nil, err
	}
	defer func() {
		_ = dev.Stop()
		drainTransfers(dev)
	}()

	proc := dsp.NewProcessor(cfg)
	frames := make([]*dsp.Frame, 0, target)
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	for len(frames) < target {
		select {
		case <-ctx.Done():
			return frames, ctx.Err()
		case <-deadline.C:
			return frames, nil
		case buf, ok := <-dev.Transfers():
			if !ok {
				return frames, nil
			}
			for off := 0; off+dsp.BytesPerBlock <= len(buf); off += dsp.BytesPerBlock {
				if f := proc.ProcessBlock(buf[off : off+dsp.BytesPerBlock]); f != nil {
					frames = append(frames, f)
				}
			}
			dev.Release(buf)
		}
	}
	return frames, nil
}

// drainTransfers returns any buffered transfers to the free list so a fresh
// probe starts clean.
func drainTransfers(dev *hackrf.Device) {
	for {
		select {
		case buf := <-dev.Transfers():
			dev.Release(buf)
		default:
			return
		}
	}
}

var errStalled = errors.New("no sweep data within stall timeout")

// pump consumes sweep transfers, decodes blocks into frames, and stores them. It
// returns when ctx is cancelled, the transfer stream stalls, or it closes.
func pump(ctx context.Context, dev *hackrf.Device, st *store.Store, proc *dsp.Processor, stallTimeout time.Duration) error {
	watchdog := time.NewTimer(stallTimeout)
	defer watchdog.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-watchdog.C:
			return errStalled
		case buf, ok := <-dev.Transfers():
			if !ok {
				return errors.New("transfer channel closed")
			}
			for off := 0; off+dsp.BytesPerBlock <= len(buf); off += dsp.BytesPerBlock {
				if frame := proc.ProcessBlock(buf[off : off+dsp.BytesPerBlock]); frame != nil {
					st.Add(frame)
				}
			}
			dev.Release(buf)
			watchdog.Reset(stallTimeout)
		}
	}
}

// rateMeter computes a smoothed sweeps-per-second figure between status polls.
type rateMeter struct {
	mu       sync.Mutex
	lastN    uint64
	lastTime time.Time
	smoothed float64
}

func (r *rateMeter) rate(frames uint64) float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if r.lastTime.IsZero() {
		r.lastN, r.lastTime = frames, now
		return 0
	}
	dt := now.Sub(r.lastTime).Seconds()
	if dt < 0.2 {
		return r.smoothed
	}
	inst := float64(frames-r.lastN) / dt
	if r.smoothed == 0 {
		r.smoothed = inst
	} else {
		r.smoothed = 0.6*r.smoothed + 0.4*inst
	}
	r.lastN, r.lastTime = frames, now
	return r.smoothed
}

func parseRange(s string) (min, max int, err error) {
	parts := strings.SplitN(s, ":", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid -f %q: want MIN:MAX in MHz", s)
	}
	min, err = strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid -f min: %w", err)
	}
	max, err = strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid -f max: %w", err)
	}
	if min <= 0 || max <= min {
		return 0, 0, fmt.Errorf("invalid -f %q: need 0 < min < max", s)
	}
	return min, max, nil
}

func nextBackoff(cur, max time.Duration) time.Duration {
	cur *= 2
	if cur > max {
		return max
	}
	return cur
}

// sleepCtx sleeps for d or until ctx is cancelled. It returns false if cancelled.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func displayAddr(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return "http://localhost" + addr
	}
	return "http://" + addr
}
