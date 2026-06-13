package store

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock lets capture tests control "now".
type fakeClock struct{ ms atomic.Int64 }

func (c *fakeClock) now() time.Time { return time.UnixMilli(c.ms.Load()) }
func (c *fakeClock) set(ms int64)   { c.ms.Store(ms) }

func newCaptureStore(t *testing.T) (*Store, *fakeClock) {
	t.Helper()
	db, err := OpenDB(filepath.Join(t.TempDir(), "cap.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	clk := &fakeClock{}
	clk.set(1_000_000)
	s := New(db, Config{NumBins: 2, Capacity: 100, LogInterval: time.Hour})
	s.now = clk.now
	return s, clk
}

// feed adds n frames spaced 100ms apart starting at the clock, advancing it.
func feed(s *Store, clk *fakeClock, n int) {
	freqs := []float64{5.15e9, 5.16e9}
	for i := 0; i < n; i++ {
		s.Add(testFrame(clk.now(), freqs, []float64{-60, -70}))
		clk.set(clk.ms.Load() + 100)
	}
}

func TestCaptureLifecycle(t *testing.T) {
	s, clk := newCaptureStore(t)

	// 30 frames of history (3s @ 100ms) so pre-roll has something to backfill.
	feed(s, clk, 30) // clock now at 1_003_000
	base := clk.ms.Load()

	c, err := s.CreateCapture(CaptureRequest{
		Label: "Q1", Code: "USCMP", PreRollMs: 2000,
	})
	if err != nil {
		t.Fatalf("CreateCapture: %v", err)
	}
	if c.Status != CaptureOpen {
		t.Errorf("status = %q, want open", c.Status)
	}
	if c.StartMs != base-2000 {
		t.Errorf("start = %d, want %d (now - preroll)", c.StartMs, base-2000)
	}

	// With LogInterval=1h, throttled persistence wrote ~1 frame. The pre-roll
	// backfill should have flushed the last 2s of ring (~20 frames).
	_, _, pre, err := s.CaptureFrames(c.ID, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(pre) < 15 {
		t.Errorf("pre-roll backfilled %d frames, want >=15", len(pre))
	}

	// Recording is active -> the next frames persist at full rate.
	feed(s, clk, 20) // 2s of match @ full rate

	// Close with a 1s post-roll; end is in the future -> stays open.
	closed, err := s.CloseCapture(c.ID, CaptureCloseRequest{PostRollMs: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if closed.Status != CaptureOpen {
		t.Errorf("status after scheduled close = %q, want still open", closed.Status)
	}

	// Feed through the post-roll, then let the finalizer run.
	feed(s, clk, 12) // 1.2s
	s.FinalizeDue()

	got, err := s.GetCapture(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != CaptureClosed {
		t.Errorf("status after finalize = %q, want closed", got.Status)
	}

	_, _, frames, err := s.CaptureFrames(c.ID, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	// Whole window densely recorded: pre-roll + match + post-roll.
	if len(frames) < 40 {
		t.Errorf("captured %d frames over the window, want a dense >=40", len(frames))
	}
}

func TestCaptureFocusFilter(t *testing.T) {
	db, err := OpenDB(filepath.Join(t.TempDir(), "focus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	clk := &fakeClock{}
	clk.set(1_000_000)
	// 5 bins spanning 5170..5770 MHz.
	s := New(db, Config{NumBins: 5, Capacity: 100, LogInterval: time.Hour})
	s.now = clk.now
	freqs := []float64{5_170e6, 5_180e6, 5_400e6, 5_760e6, 5_770e6}
	for i := 0; i < 10; i++ {
		s.Add(testFrame(clk.now(), freqs, []float64{-60, -61, -62, -63, -64}))
		clk.set(clk.ms.Load() + 100)
	}

	// Focus on ch36 (5170-5190) and ch153 (5755-5775); the 5400 bin is excluded.
	c, err := s.CreateCapture(CaptureRequest{
		PreRollMs: 2000,
		FocusRanges: []FreqRange{
			{LowHz: 5_170e6, HighHz: 5_190e6},
			{LowHz: 5_755e6, HighHz: 5_775e6},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Focus) != 2 {
		t.Fatalf("capture has %d focus ranges, want 2", len(c.Focus))
	}

	// Focused (default): only the 4 in-range bins.
	_, ffreqs, fframes, err := s.CaptureFrames(c.ID, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(ffreqs) != 4 {
		t.Errorf("focused freqs = %d, want 4 (5400 excluded)", len(ffreqs))
	}
	if len(fframes) == 0 || len(fframes[0].Powers) != 4 {
		t.Errorf("focused frame powers = %d, want 4", len(fframes[0].Powers))
	}
	for _, f := range ffreqs {
		if f == 5_400e6 {
			t.Error("out-of-focus bin leaked into focused result")
		}
	}

	// full=1 bypasses the filter.
	_, allFreqs, _, err := s.CaptureFrames(c.ID, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(allFreqs) != 5 {
		t.Errorf("full freqs = %d, want all 5", len(allFreqs))
	}
}

func TestCaptureNoSession(t *testing.T) {
	db, _ := OpenDB(filepath.Join(t.TempDir(), "ns.db"))
	defer db.Close()
	s := New(db, Config{NumBins: 1, Capacity: 10})
	if _, err := s.CreateCapture(CaptureRequest{}); err != ErrNoSession {
		t.Errorf("err = %v, want ErrNoSession", err)
	}
}

func TestCaptureListAndDelete(t *testing.T) {
	s, clk := newCaptureStore(t)
	feed(s, clk, 5)
	a, _ := s.CreateCapture(CaptureRequest{Code: "X", Label: "a"})
	s.CreateCapture(CaptureRequest{Code: "Y", Label: "b"})

	all, _ := s.ListCaptures(CaptureFilter{})
	if len(all) != 2 {
		t.Fatalf("listed %d, want 2", len(all))
	}
	onlyX, _ := s.ListCaptures(CaptureFilter{Code: "X"})
	if len(onlyX) != 1 || onlyX[0].Code != "X" {
		t.Errorf("code filter wrong: %+v", onlyX)
	}
	if err := s.DeleteCapture(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetCapture(a.ID); err != ErrCaptureNotFound {
		t.Errorf("after delete err = %v, want ErrCaptureNotFound", err)
	}
}

func TestCapturePastWindowClosedImmediately(t *testing.T) {
	s, clk := newCaptureStore(t)
	feed(s, clk, 40) // 4s of history
	now := clk.ms.Load()
	start := now - 3000
	end := now - 1000
	c, err := s.CreateCapture(CaptureRequest{StartMs: &start, EndMs: &end})
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != CaptureClosed {
		t.Errorf("fully-past window status = %q, want closed", c.Status)
	}
	_, _, frames, _ := s.CaptureFrames(c.ID, 1, false)
	if len(frames) < 15 {
		t.Errorf("past window backfilled %d frames, want >=15", len(frames))
	}
}
