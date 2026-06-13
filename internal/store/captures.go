package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// FreqRange is an inclusive frequency band in Hz, used to focus a capture on a
// subset of the swept spectrum (e.g. the Wi-Fi channels for a match's teams).
type FreqRange struct {
	LowHz  int64 `json:"lowHz"`
	HighHz int64 `json:"highHz"`
}

// Capture is a generic labeled time window over the spectrum log. External tools
// create captures around events of interest and later pull the frames inside the
// window. Because normal logging is throttled, creating a capture backfills the
// window from the in-memory ring and switches persistence to full rate for as
// long as the capture is recording.
//
// The model is deliberately domain-agnostic: Label and Code are freeform tags,
// Metadata is arbitrary caller JSON, and Focus is a set of frequency ranges to
// restrict retrieval to (the full band is still recorded; pass full=1 to bypass).
type Capture struct {
	ID        int64           `json:"id"`
	SessionID int64           `json:"sessionId"`
	Label     string          `json:"label,omitempty"`
	Code      string          `json:"code,omitempty"`
	Status    string          `json:"status"` // "open" while recording, "closed" when finalized
	StartMs   int64           `json:"startMs"`
	EndMs     *int64          `json:"endMs,omitempty"` // scheduled/actual end; nil = open-ended
	Metadata  json.RawMessage `json:"metadata,omitempty"`
	Focus     []FreqRange     `json:"focus,omitempty"`
	CreatedMs int64           `json:"createdMs"`
}

// Capture status values.
const (
	CaptureOpen   = "open"
	CaptureClosed = "closed"
)

// CaptureRequest creates a capture. Start defaults to now minus PreRollMs; if
// EndMs is omitted the capture stays open (recording at full rate) until closed.
type CaptureRequest struct {
	Label       string          `json:"label"`
	Code        string          `json:"code"`
	StartMs     *int64          `json:"startMs"`
	EndMs       *int64          `json:"endMs"`
	PreRollMs   int64           `json:"preRollMs"`
	PostRollMs  int64           `json:"postRollMs"`
	Metadata    json.RawMessage `json:"metadata"`
	FocusRanges []FreqRange     `json:"focusRanges"`
}

// CaptureCloseRequest finalizes a capture. End defaults to now; PostRollMs keeps
// recording that much longer past the end before the window is sealed.
type CaptureCloseRequest struct {
	EndMs      *int64 `json:"endMs"`
	PostRollMs int64  `json:"postRollMs"`
}

// CaptureFilter narrows a capture listing.
type CaptureFilter struct {
	Code   string
	Status string
	Limit  int
}

// ErrNoSession is returned when a capture is requested before any frame (and
// thus any session) exists.
var ErrNoSession = errors.New("no active capture session yet")

// ErrCaptureNotFound is returned for an unknown capture id.
var ErrCaptureNotFound = errors.New("capture not found")

func (s *Store) nowMs() int64 { return s.now().UnixMilli() }

// CreateCapture records a new capture window and backfills it from the ring.
func (s *Store) CreateCapture(req CaptureRequest) (Capture, error) {
	if s.db == nil {
		return Capture{}, errors.New("persistence disabled; captures unavailable")
	}
	sid := s.SessionID()
	if sid == 0 {
		return Capture{}, ErrNoSession
	}
	now := s.nowMs()

	start := now - req.PreRollMs
	if req.StartMs != nil {
		start = *req.StartMs
	}
	var end *int64
	if req.EndMs != nil {
		e := *req.EndMs + req.PostRollMs
		end = &e
	}
	if end != nil && *end <= start {
		return Capture{}, errors.New("capture end must be after start")
	}

	status := CaptureOpen
	recording := true
	if end != nil && *end <= now {
		status = CaptureClosed // window is entirely in the past
		recording = false
	}

	c := Capture{
		SessionID: sid, Label: req.Label, Code: req.Code,
		Status: status, StartMs: start, EndMs: end,
		Metadata: req.Metadata, Focus: req.FocusRanges, CreatedMs: now,
	}
	id, err := s.db.insertCapture(c)
	if err != nil {
		return Capture{}, err
	}
	c.ID = id

	// Backfill the historical part of the window from the ring at full rate.
	flushTo := now
	if end != nil && *end < now {
		flushTo = *end
	}
	s.FlushRange(start, flushTo)

	if recording {
		s.beginRecording(id)
	}
	return c, nil
}

// CloseCapture finalizes (or schedules finalization of) a capture.
func (s *Store) CloseCapture(id int64, req CaptureCloseRequest) (Capture, error) {
	if s.db == nil {
		return Capture{}, errors.New("persistence disabled; captures unavailable")
	}
	c, err := s.db.getCapture(id)
	if err != nil {
		return Capture{}, err
	}
	if c.Status == CaptureClosed {
		return c, nil // idempotent
	}
	now := s.nowMs()
	base := now
	if req.EndMs != nil {
		base = *req.EndMs
	}
	end := base + req.PostRollMs
	if end < c.StartMs {
		end = c.StartMs
	}
	c.EndMs = &end

	if end <= now {
		// Finalize immediately.
		if err := s.db.updateCaptureEnd(id, &end, CaptureClosed); err != nil {
			return Capture{}, err
		}
		c.Status = CaptureClosed
		s.FlushRange(c.StartMs, end)
		s.endRecording(id)
		return c, nil
	}
	// Keep recording until the finalizer reaches `end`.
	if err := s.db.updateCaptureEnd(id, &end, CaptureOpen); err != nil {
		return Capture{}, err
	}
	s.beginRecording(id)
	return c, nil
}

// GetCapture returns one capture.
func (s *Store) GetCapture(id int64) (Capture, error) {
	if s.db == nil {
		return Capture{}, ErrCaptureNotFound
	}
	return s.db.getCapture(id)
}

// ListCaptures returns captures matching the filter, newest first.
func (s *Store) ListCaptures(f CaptureFilter) ([]Capture, error) {
	if s.db == nil {
		return nil, nil
	}
	return s.db.listCaptures(f)
}

// DeleteCapture removes a capture marker (the underlying frames are kept).
func (s *Store) DeleteCapture(id int64) error {
	if s.db == nil {
		return ErrCaptureNotFound
	}
	s.endRecording(id)
	return s.db.deleteCapture(id)
}

// CaptureFrames returns the capture plus the frames inside its window. If the
// capture has focus ranges and full is false, the returned bins are restricted
// to those ranges (e.g. just the Wi-Fi channels for the match's teams).
func (s *Store) CaptureFrames(id int64, step int, full bool) (Capture, []float64, []HistFrame, error) {
	if s.db == nil {
		return Capture{}, nil, nil, ErrCaptureNotFound
	}
	c, err := s.db.getCapture(id)
	if err != nil {
		return Capture{}, nil, nil, err
	}
	end := s.nowMs()
	if c.EndMs != nil && *c.EndMs < end {
		end = *c.EndMs
	}
	freqs, frames, err := s.db.QueryFrames(c.SessionID, c.StartMs, end, step)
	if err != nil {
		return c, nil, nil, err
	}
	if !full && len(c.Focus) > 0 {
		freqs, frames = filterToFocus(freqs, frames, c.Focus)
	}
	return c, freqs, frames, nil
}

// filterToFocus keeps only the bins whose center frequency falls within any of
// the focus ranges, subsetting every frame's powers to match.
func filterToFocus(freqs []float64, frames []HistFrame, focus []FreqRange) ([]float64, []HistFrame) {
	idx := make([]int, 0, len(freqs))
	outFreqs := make([]float64, 0, len(freqs))
	for i, f := range freqs {
		if inAnyRange(f, focus) {
			idx = append(idx, i)
			outFreqs = append(outFreqs, f)
		}
	}
	outFrames := make([]HistFrame, len(frames))
	for j, fr := range frames {
		p := make([]float64, len(idx))
		for k, i := range idx {
			if i < len(fr.Powers) {
				p[k] = fr.Powers[i]
			}
		}
		outFrames[j] = HistFrame{TsMs: fr.TsMs, Powers: p}
	}
	return outFreqs, outFrames
}

func inAnyRange(hz float64, ranges []FreqRange) bool {
	for _, r := range ranges {
		if hz >= float64(r.LowHz) && hz <= float64(r.HighHz) {
			return true
		}
	}
	return false
}

// FinalizeDue closes any open capture whose scheduled end has passed.
func (s *Store) FinalizeDue() {
	if s.db == nil {
		return
	}
	open, err := s.db.openCaptures()
	if err != nil {
		return
	}
	now := s.nowMs()
	for _, c := range open {
		if c.EndMs == nil || *c.EndMs > now {
			continue
		}
		if err := s.db.updateCaptureEnd(c.ID, c.EndMs, CaptureClosed); err == nil {
			s.FlushRange(c.StartMs, *c.EndMs)
			s.endRecording(c.ID)
		}
	}
}

// Maintain runs the capture finalizer until ctx is cancelled. On startup it also
// reconciles recording state from any captures left open by a previous run.
func (s *Store) Maintain(ctx context.Context) {
	s.resumeOpenCaptures()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.FinalizeDue()
		}
	}
}

// resumeOpenCaptures re-arms full-rate recording for captures that were still
// open (and not yet past their end) when the process restarted.
func (s *Store) resumeOpenCaptures() {
	if s.db == nil {
		return
	}
	open, err := s.db.openCaptures()
	if err != nil {
		return
	}
	now := s.nowMs()
	for _, c := range open {
		if c.EndMs == nil || *c.EndMs > now {
			s.beginRecording(c.ID)
		}
	}
}

// FlushRange persists all ring frames whose timestamp falls in [fromMs, toMs] to
// SQLite (duplicates are ignored), giving a capture window full temporal
// resolution even though normal logging is throttled.
func (s *Store) FlushRange(fromMs, toMs int64) {
	if s.db == nil {
		return
	}
	s.mu.RLock()
	sid := s.sessionID
	var frames []RingFrame
	start := 0
	if s.count == s.cfg.Capacity {
		start = s.head
	}
	for i := 0; i < s.count; i++ {
		rf := s.ring[(start+i)%s.cfg.Capacity]
		if rf.TsMs >= fromMs && rf.TsMs <= toMs {
			frames = append(frames, rf)
		}
	}
	s.mu.RUnlock()

	if sid == 0 {
		return
	}
	for _, f := range frames {
		_ = s.db.InsertFrame(sid, f.TsMs, f.Powers)
	}
}

// recording bookkeeping ------------------------------------------------------

func (s *Store) beginRecording(id int64) {
	s.mu.Lock()
	if !s.recording[id] {
		s.recording[id] = true
		s.recordCount++
	}
	s.mu.Unlock()
}

func (s *Store) endRecording(id int64) {
	s.mu.Lock()
	if s.recording[id] {
		delete(s.recording, id)
		if s.recordCount > 0 {
			s.recordCount--
		}
	}
	s.mu.Unlock()
}
