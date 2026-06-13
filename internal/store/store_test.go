package store

import (
	"path/filepath"
	"testing"
	"time"

	"hackrf-logger/internal/dsp"
)

func testFrame(ts time.Time, freqs, powers []float64) *dsp.Frame {
	return &dsp.Frame{Time: ts, Freqs: freqs, Powers: powers}
}

func TestSQLiteRoundTrip(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := OpenDB(dbPath)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer db.Close()

	freqs := []float64{5_150_500_000, 5_151_500_000, 5_152_500_000}
	id, err := db.CreateSession(SessionMeta{
		StartedAtMs: 1700000000000,
		FreqMinHz:   5_150_000_000,
		FreqMaxHz:   5_160_000_000,
		BinWidthHz:  1_000_000,
		NumBins:     3,
		LNA:         16, VGA: 20, Amp: true,
	}, freqs)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	powers := [][]float64{
		{-61.5, -68.25, -64.0},
		{-59.0, -70.5, -62.75},
	}
	base := int64(1700000000000)
	for i, p := range powers {
		if err := db.InsertFrame(id, base+int64(i)*1000, p); err != nil {
			t.Fatalf("InsertFrame: %v", err)
		}
	}

	gotFreqs, frames, err := db.QueryFrames(id, base, base+10_000, 1)
	if err != nil {
		t.Fatalf("QueryFrames: %v", err)
	}
	if len(gotFreqs) != len(freqs) {
		t.Fatalf("got %d freqs, want %d", len(gotFreqs), len(freqs))
	}
	for i := range freqs {
		if gotFreqs[i] != freqs[i] {
			t.Errorf("freq[%d] = %v, want %v", i, gotFreqs[i], freqs[i])
		}
	}
	if len(frames) != 2 {
		t.Fatalf("got %d frames, want 2", len(frames))
	}
	// float32 storage: compare within tolerance.
	for fi, want := range powers {
		for i := range want {
			if diff := frames[fi].Powers[i] - want[i]; diff > 0.01 || diff < -0.01 {
				t.Errorf("frame %d power[%d] = %v, want ~%v", fi, i, frames[fi].Powers[i], want[i])
			}
		}
	}
}

func TestQueryFramesStep(t *testing.T) {
	db, err := OpenDB(filepath.Join(t.TempDir(), "step.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, _ := db.CreateSession(SessionMeta{NumBins: 1}, []float64{5e9})
	for i := 0; i < 10; i++ {
		if err := db.InsertFrame(id, int64(i), []float64{float64(-i)}); err != nil {
			t.Fatal(err)
		}
	}
	_, frames, err := db.QueryFrames(id, 0, 100, 3)
	if err != nil {
		t.Fatal(err)
	}
	// Keeping every 3rd of 10 -> indices 0,3,6,9 = 4 frames.
	if len(frames) != 4 {
		t.Errorf("got %d frames with step 3, want 4", len(frames))
	}
}

func TestStoreRingAndSnapshot(t *testing.T) {
	s := New(nil, Config{NumBins: 2, Capacity: 3})
	freqs := []float64{5.15e9, 5.16e9}
	tBase := time.Unix(1700000000, 0)

	for i := 0; i < 5; i++ {
		s.Add(testFrame(tBase.Add(time.Duration(i)*time.Second), freqs,
			[]float64{-60 - float64(i), -70 + float64(i)}))
	}

	// Ring capacity 3 -> only last 3 frames retained (seq 3,4,5).
	snap := s.SnapshotSince(0)
	if len(snap.Frames) != 3 {
		t.Fatalf("snapshot has %d frames, want 3", len(snap.Frames))
	}
	if snap.Seq != 5 {
		t.Errorf("seq = %d, want 5", snap.Seq)
	}
	if snap.Frames[0].Seq != 3 || snap.Frames[2].Seq != 5 {
		t.Errorf("ring order wrong: %d..%d", snap.Frames[0].Seq, snap.Frames[2].Seq)
	}

	// Incremental: since=4 -> only seq 5.
	inc := s.SnapshotSince(4)
	if len(inc.Frames) != 1 || inc.Frames[0].Seq != 5 {
		t.Errorf("incremental snapshot wrong: %+v", inc.Frames)
	}

	latest, ok := s.Latest()
	if !ok || latest.Seq != 5 {
		t.Errorf("latest seq = %d (ok=%v), want 5", latest.Seq, ok)
	}
	if got := s.FrameCount(); got != 5 {
		t.Errorf("FrameCount = %d, want 5", got)
	}
}

func TestPercentiles(t *testing.T) {
	powers := []float64{-100, -95, -90, -85, -80, -200 /* floor, ignored */}
	lo, hi, ok := percentiles(powers, 0.10, 0.99)
	if !ok {
		t.Fatal("expected ok")
	}
	if lo != -100 {
		t.Errorf("lo = %v, want -100", lo)
	}
	// nearest-rank quantile: idx = int(0.99*(5-1)) = 3 -> -85.
	if hi != -85 {
		t.Errorf("hi = %v, want -85", hi)
	}
	if _, _, ok := percentiles([]float64{-200, -250}, 0.1, 0.9); ok {
		t.Error("all-floor input should not be ok")
	}
}

func TestStoreAutoScaleMinSpan(t *testing.T) {
	s := New(nil, Config{NumBins: 4, Capacity: 10})
	freqs := []float64{1, 2, 3, 4}
	// A flat (noise-only) sweep must not collapse the color scale.
	s.Add(testFrame(time.Unix(1, 0), freqs, []float64{-100, -100, -100, -100}))
	snap := s.SnapshotSince(0)
	if span := snap.MaxDB - snap.MinDB; span < rangeMinSpanDB-0.001 {
		t.Errorf("color span = %.1f, want >= %.1f", span, rangeMinSpanDB)
	}
}

func TestStoreFixedScale(t *testing.T) {
	s := New(nil, Config{NumBins: 2, Capacity: 10, FixedScale: true, FixedMinDB: -120, FixedMaxDB: -40})
	s.Add(testFrame(time.Unix(1, 0), []float64{1, 2}, []float64{-30, 10})) // out-of-range powers
	snap := s.SnapshotSince(0)
	if snap.MinDB != -120 || snap.MaxDB != -40 {
		t.Errorf("fixed scale not honored: got %.0f..%.0f", snap.MinDB, snap.MaxDB)
	}
}

func TestStorePersistThrottle(t *testing.T) {
	db, err := OpenDB(filepath.Join(t.TempDir(), "throttle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	s := New(db, Config{NumBins: 1, Capacity: 100, LogInterval: 2 * time.Second})
	freqs := []float64{5.15e9}
	tBase := time.Unix(1700000000, 0)

	// 5 frames 500ms apart over 2s; with a 2s throttle we expect the first plus
	// one more (~at the 2s mark): persisted frames should be far fewer than 5.
	for i := 0; i < 5; i++ {
		s.Add(testFrame(tBase.Add(time.Duration(i)*500*time.Millisecond), freqs, []float64{-50}))
	}

	sid := s.SessionID()
	if sid == 0 {
		t.Fatal("no session created")
	}
	_, frames, err := db.QueryFrames(sid, 0, tBase.Add(time.Hour).UnixMilli(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) == 0 || len(frames) >= 5 {
		t.Errorf("persisted %d frames, want throttled (1..4)", len(frames))
	}
}
