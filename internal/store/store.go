package store

import (
	"sort"
	"sync"
	"time"

	"hackrf-logger/internal/dsp"
)

// Config configures a Store.
type Config struct {
	FreqMinHz   int64
	FreqMaxHz   int64
	BinWidthHz  float64
	NumBins     int
	LNA         int
	VGA         int
	Amp         bool
	Capacity    int           // number of frames kept in the in-memory ring
	LogInterval time.Duration // minimum spacing between persisted frames

	// FixedScale pins the waterfall color range to [FixedMinDB, FixedMaxDB]
	// instead of auto-scaling. Useful for pulling faint signals out of the
	// noise floor by hand.
	FixedScale bool
	FixedMinDB float64
	FixedMaxDB float64
}

// RingFrame is a frame held in the in-memory ring, tagged with a monotonic
// sequence number so clients can fetch only what's new.
type RingFrame struct {
	Seq    uint64    `json:"seq"`
	TsMs   int64     `json:"t"`
	Powers []float64 `json:"powers"`
}

// Snapshot is the response to a waterfall poll: the frequency axis, current
// dynamic range, the latest sequence number, and any frames newer than the
// client's last-seen sequence.
type Snapshot struct {
	Freqs   []float64   `json:"freqs"`
	MinDB   float64     `json:"minDb"`
	MaxDB   float64     `json:"maxDb"`
	Seq     uint64      `json:"seq"`
	Frames  []RingFrame `json:"frames"`
	NumBins int         `json:"numBins"`
}

// Store keeps a bounded in-memory ring of recent frames for the live dashboard
// and (optionally) persists frames to SQLite at a throttled rate. It is safe for
// concurrent use.
type Store struct {
	cfg Config
	db  *DB

	mu          sync.RWMutex
	freqs       []float64
	ring        []RingFrame
	head        int // index of next write
	count       int
	seq         uint64
	minDB       float64
	maxDB       float64
	haveRange   bool
	sessionID   int64
	haveSession bool
	lastPersist time.Time
	frameCount  uint64

	recording   map[int64]bool // capture ids forcing full-rate persistence
	recordCount int

	now func() time.Time // injectable clock (tests)
}

// New creates a Store. db may be nil to disable persistence (in-memory only).
func New(db *DB, cfg Config) *Store {
	if cfg.Capacity < 1 {
		cfg.Capacity = 600
	}
	s := &Store{
		cfg:       cfg,
		db:        db,
		ring:      make([]RingFrame, 0, cfg.Capacity),
		recording: make(map[int64]bool),
		now:       time.Now,
	}
	if cfg.FixedScale {
		s.minDB, s.maxDB, s.haveRange = cfg.FixedMinDB, cfg.FixedMaxDB, true
	}
	return s
}

// Add records a completed sweep frame: it updates the ring and dynamic range,
// and persists the frame if enough time has elapsed since the last persist.
func (s *Store) Add(f *dsp.Frame) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.freqs == nil {
		s.freqs = append([]float64(nil), f.Freqs...)
		s.ensureSessionLocked(f.Time)
	}

	s.seq++
	s.frameCount++
	rf := RingFrame{
		Seq:    s.seq,
		TsMs:   f.Time.UnixMilli(),
		Powers: f.Powers,
	}
	if len(s.ring) < s.cfg.Capacity {
		s.ring = append(s.ring, rf)
	} else {
		s.ring[s.head] = rf
	}
	s.head = (s.head + 1) % s.cfg.Capacity
	if s.count < s.cfg.Capacity {
		s.count++
	}

	s.updateRangeLocked(f.Powers)
	s.maybePersistLocked(f)
}

// Color-scale tuning. The range tracks a low percentile (the noise floor) and a
// high percentile (typical strong bins) of each sweep, smoothed over time so the
// scale is stable. Because the smoothing is slow, a brief Wi-Fi burst rises
// above maxDB and shows as a bright streak instead of being averaged away.
const (
	rangeLoPercentile = 0.10
	rangeHiPercentile = 0.99
	rangeEMA          = 0.05 // smoothing factor (lower = steadier scale)
	rangeHeadroomDB   = 3.0  // lift the top a touch above the high percentile
	rangeMinSpanDB    = 20.0 // never collapse the scale on flat (noise-only) sweeps
)

// updateRangeLocked updates the smoothed color range from one sweep's powers.
func (s *Store) updateRangeLocked(powers []float64) {
	if s.cfg.FixedScale {
		return
	}
	lo, hi, ok := percentiles(powers, rangeLoPercentile, rangeHiPercentile)
	if !ok {
		return
	}
	hi += rangeHeadroomDB
	if !s.haveRange {
		s.minDB, s.maxDB = lo, hi
		s.haveRange = true
	} else {
		s.minDB += rangeEMA * (lo - s.minDB)
		s.maxDB += rangeEMA * (hi - s.maxDB)
	}
	if s.maxDB-s.minDB < rangeMinSpanDB {
		s.maxDB = s.minDB + rangeMinSpanDB
	}
}

// percentiles returns the lo and hi quantiles of powers, ignoring the clamped
// floor used for empty bins. ok is false if there are no valid samples.
func percentiles(powers []float64, lo, hi float64) (loVal, hiVal float64, ok bool) {
	vals := make([]float64, 0, len(powers))
	for _, p := range powers {
		if p > -190 { // skip the empty-bin floor
			vals = append(vals, p)
		}
	}
	if len(vals) == 0 {
		return 0, 0, false
	}
	sort.Float64s(vals)
	return quantile(vals, lo), quantile(vals, hi), true
}

// quantile returns the q-th quantile (0..1) of an already-sorted slice.
func quantile(sorted []float64, q float64) float64 {
	if q <= 0 {
		return sorted[0]
	}
	if q >= 1 {
		return sorted[len(sorted)-1]
	}
	idx := int(q * float64(len(sorted)-1))
	return sorted[idx]
}

func (s *Store) ensureSessionLocked(t time.Time) {
	if s.db == nil || s.haveSession {
		return
	}
	id, err := s.db.CreateSession(SessionMeta{
		StartedAtMs: t.UnixMilli(),
		FreqMinHz:   s.cfg.FreqMinHz,
		FreqMaxHz:   s.cfg.FreqMaxHz,
		BinWidthHz:  s.cfg.BinWidthHz,
		NumBins:     s.cfg.NumBins,
		LNA:         s.cfg.LNA,
		VGA:         s.cfg.VGA,
		Amp:         s.cfg.Amp,
	}, s.freqs)
	if err != nil {
		// Persistence is best-effort; the live view keeps working regardless.
		return
	}
	s.sessionID = id
	s.haveSession = true
}

func (s *Store) maybePersistLocked(f *dsp.Frame) {
	if s.db == nil || !s.haveSession {
		return
	}
	// While a capture is recording, persist every frame for full temporal
	// resolution; otherwise honor the throttle interval.
	if s.recordCount == 0 && !s.lastPersist.IsZero() && f.Time.Sub(s.lastPersist) < s.cfg.LogInterval {
		return
	}
	if err := s.db.InsertFrame(s.sessionID, f.Time.UnixMilli(), f.Powers); err == nil {
		s.lastPersist = f.Time
	}
}

// SnapshotSince returns the freq axis, range, current sequence and all ring
// frames with Seq > since (oldest first).
func (s *Store) SnapshotSince(since uint64) Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	snap := Snapshot{
		Freqs:   s.freqs,
		MinDB:   s.minDB,
		MaxDB:   s.maxDB,
		Seq:     s.seq,
		NumBins: s.cfg.NumBins,
	}
	if !s.haveRange {
		snap.MinDB, snap.MaxDB = -100, -20
	}
	// Walk the ring oldest->newest.
	start := 0
	if s.count == s.cfg.Capacity {
		start = s.head
	}
	for i := 0; i < s.count; i++ {
		rf := s.ring[(start+i)%s.cfg.Capacity]
		if rf.Seq > since {
			snap.Frames = append(snap.Frames, rf)
		}
	}
	return snap
}

// Latest returns the most recent frame, or false if none yet.
func (s *Store) Latest() (RingFrame, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.count == 0 {
		return RingFrame{}, false
	}
	idx := (s.head - 1 + s.cfg.Capacity) % s.cfg.Capacity
	return s.ring[idx], true
}

// Freqs returns the bin frequency axis (nil until the first frame).
func (s *Store) Freqs() []float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.freqs
}

// FrameCount returns the total number of frames added since startup.
func (s *Store) FrameCount() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.frameCount
}

// SessionID returns the persisted session id (0 if persistence is disabled or
// not yet created).
func (s *Store) SessionID() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessionID
}
