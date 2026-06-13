package store

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/glebarez/sqlite" // pure-Go (cgo-free) SQLite driver for GORM
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	gormlogger "gorm.io/gorm/logger"
)

// DB persists sweep sessions, frames and captures via GORM on top of the pure-Go
// glebarez/sqlite driver (which wraps modernc.org/sqlite), keeping the storage
// layer cgo-free and portable.
//
// Large numeric arrays are stored as packed little-endian blobs rather than as
// GORM-serialized JSON: freqs as float64[n_bins], powers as float32[n_bins].
// This keeps frame rows compact (4 bytes/bin) even at high sweep rates. Capture
// metadata and focus ranges are small and stored as JSON text.
type DB struct {
	gdb *gorm.DB
}

// --- GORM models ------------------------------------------------------------

type sessionRow struct {
	ID          int64 `gorm:"primaryKey;autoIncrement"`
	StartedAtMs int64
	FreqMinHz   int64
	FreqMaxHz   int64
	BinWidthHz  float64
	NumBins     int `gorm:"column:n_bins"`
	LNA         int
	VGA         int
	Amp         bool
	Freqs       []byte
}

func (sessionRow) TableName() string { return "sessions" }

type frameRow struct {
	ID        int64 `gorm:"primaryKey;autoIncrement"`
	SessionID int64 `gorm:"uniqueIndex:idx_frames_unique,priority:1;index:idx_frames_session_ts,priority:1"`
	TsMs      int64 `gorm:"uniqueIndex:idx_frames_unique,priority:2;index:idx_frames_session_ts,priority:2;index:idx_frames_ts"`
	Powers    []byte
}

func (frameRow) TableName() string { return "frames" }

type captureRow struct {
	ID        int64 `gorm:"primaryKey;autoIncrement"`
	SessionID int64 `gorm:"index"`
	Label     string
	Code      string `gorm:"index"`
	Status    string `gorm:"index"`
	StartMs   int64  `gorm:"index"`
	EndMs     *int64
	Metadata  string
	Focus     string
	CreatedMs int64
}

func (captureRow) TableName() string { return "captures" }

// --- public types -----------------------------------------------------------

// SessionMeta captures the configuration of a capture session.
type SessionMeta struct {
	StartedAtMs int64
	FreqMinHz   int64
	FreqMaxHz   int64
	BinWidthHz  float64
	NumBins     int
	LNA         int
	VGA         int
	Amp         bool
}

// HistFrame is a persisted frame returned by history/capture queries.
type HistFrame struct {
	TsMs   int64     `json:"t"`
	Powers []float64 `json:"powers"`
}

// --- open / migrate ---------------------------------------------------------

// OpenDB opens (creating if needed) the database at path and migrates the
// schema. Parent directories are created.
func OpenDB(path string) (*DB, error) {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create data dir: %w", err)
		}
	}

	gdb, err := gorm.Open(sqlite.Open(path), &gorm.Config{
		// Single-row writes don't need GORM's implicit transaction; skipping it
		// (and caching prepared statements) keeps high-rate frame inserts cheap.
		SkipDefaultTransaction: true,
		PrepareStmt:            true,
		Logger:                 gormlogger.Default.LogMode(gormlogger.Error),
	})
	if err != nil {
		return nil, err
	}

	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, err
	}
	// modernc/SQLite is safest with a single writer connection.
	sqlDB.SetMaxOpenConns(1)

	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA busy_timeout=5000",
	} {
		if err := gdb.Exec(pragma).Error; err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("%s: %w", pragma, err)
		}
	}

	if err := gdb.AutoMigrate(&sessionRow{}, &frameRow{}, &captureRow{}); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return &DB{gdb: gdb}, nil
}

// Close closes the underlying database.
func (d *DB) Close() error {
	sqlDB, err := d.gdb.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// --- sessions & frames ------------------------------------------------------

// CreateSession inserts a new session row and returns its id.
func (d *DB) CreateSession(meta SessionMeta, freqs []float64) (int64, error) {
	row := sessionRow{
		StartedAtMs: meta.StartedAtMs,
		FreqMinHz:   meta.FreqMinHz,
		FreqMaxHz:   meta.FreqMaxHz,
		BinWidthHz:  meta.BinWidthHz,
		NumBins:     meta.NumBins,
		LNA:         meta.LNA,
		VGA:         meta.VGA,
		Amp:         meta.Amp,
		Freqs:       packFloat64(freqs),
	}
	if err := d.gdb.Create(&row).Error; err != nil {
		return 0, err
	}
	return row.ID, nil
}

// InsertFrame appends a frame's powers, ignoring duplicates of (session_id, ts_ms).
func (d *DB) InsertFrame(sessionID, tsMs int64, powers []float64) error {
	return d.gdb.
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(&frameRow{SessionID: sessionID, TsMs: tsMs, Powers: packFloat32(powers)}).
		Error
}

// SessionFreqs returns the bin center frequencies recorded for a session.
func (d *DB) SessionFreqs(sessionID int64) ([]float64, error) {
	var row sessionRow
	if err := d.gdb.Select("freqs").First(&row, sessionID).Error; err != nil {
		return nil, err
	}
	return unpackFloat64(row.Freqs), nil
}

// QueryFrames returns frames for a session within [fromMs, toMs] (inclusive),
// keeping every step-th frame (step <= 1 keeps all), plus the session's freqs.
func (d *DB) QueryFrames(sessionID, fromMs, toMs int64, step int) ([]float64, []HistFrame, error) {
	if step < 1 {
		step = 1
	}
	freqs, err := d.SessionFreqs(sessionID)
	if err != nil {
		return nil, nil, err
	}
	var rows []frameRow
	err = d.gdb.
		Where("session_id = ? AND ts_ms BETWEEN ? AND ?", sessionID, fromMs, toMs).
		Order("ts_ms asc").
		Find(&rows).Error
	if err != nil {
		return nil, nil, err
	}
	frames := make([]HistFrame, 0, len(rows)/step+1)
	for i, r := range rows {
		if i%step == 0 {
			frames = append(frames, HistFrame{TsMs: r.TsMs, Powers: unpackFloat32(r.Powers)})
		}
	}
	return freqs, frames, nil
}

// --- captures ---------------------------------------------------------------

func (d *DB) insertCapture(c Capture) (int64, error) {
	row := captureRow{
		SessionID: c.SessionID,
		Label:     c.Label,
		Code:      c.Code,
		Status:    c.Status,
		StartMs:   c.StartMs,
		EndMs:     c.EndMs,
		Metadata:  string(c.Metadata),
		Focus:     focusJSON(c.Focus),
		CreatedMs: c.CreatedMs,
	}
	if err := d.gdb.Create(&row).Error; err != nil {
		return 0, err
	}
	return row.ID, nil
}

func (d *DB) updateCaptureEnd(id int64, endMs *int64, status string) error {
	return d.gdb.Model(&captureRow{}).
		Where("id = ?", id).
		Updates(map[string]any{"end_ms": endMs, "status": status}).
		Error
}

func (d *DB) getCapture(id int64) (Capture, error) {
	var row captureRow
	if err := d.gdb.First(&row, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Capture{}, ErrCaptureNotFound
		}
		return Capture{}, err
	}
	return rowToCapture(row), nil
}

func (d *DB) listCaptures(f CaptureFilter) ([]Capture, error) {
	q := d.gdb.Model(&captureRow{})
	if f.Code != "" {
		q = q.Where("code = ?", f.Code)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	q = q.Order("id desc")
	if f.Limit > 0 {
		q = q.Limit(f.Limit)
	}
	var rows []captureRow
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]Capture, len(rows))
	for i, r := range rows {
		out[i] = rowToCapture(r)
	}
	return out, nil
}

func (d *DB) openCaptures() ([]Capture, error) {
	return d.listCaptures(CaptureFilter{Status: CaptureOpen})
}

func (d *DB) deleteCapture(id int64) error {
	res := d.gdb.Delete(&captureRow{}, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrCaptureNotFound
	}
	return nil
}

func rowToCapture(r captureRow) Capture {
	c := Capture{
		ID:        r.ID,
		SessionID: r.SessionID,
		Label:     r.Label,
		Code:      r.Code,
		Status:    r.Status,
		StartMs:   r.StartMs,
		EndMs:     r.EndMs,
		CreatedMs: r.CreatedMs,
	}
	if r.Metadata != "" {
		c.Metadata = json.RawMessage(r.Metadata)
	}
	if r.Focus != "" {
		_ = json.Unmarshal([]byte(r.Focus), &c.Focus)
	}
	return c
}

func focusJSON(focus []FreqRange) string {
	if len(focus) == 0 {
		return ""
	}
	b, err := json.Marshal(focus)
	if err != nil {
		return ""
	}
	return string(b)
}

// --- packing helpers --------------------------------------------------------

func packFloat32(v []float64) []byte {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(float32(x)))
	}
	return b
}

func unpackFloat32(b []byte) []float64 {
	n := len(b) / 4
	out := make([]float64, n)
	for i := 0; i < n; i++ {
		out[i] = float64(math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:])))
	}
	return out
}

func packFloat64(v []float64) []byte {
	b := make([]byte, 8*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint64(b[i*8:], math.Float64bits(x))
	}
	return b
}

func unpackFloat64(b []byte) []float64 {
	n := len(b) / 8
	out := make([]float64, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float64frombits(binary.LittleEndian.Uint64(b[i*8:]))
	}
	return out
}
