// Package server exposes the live spectrum dashboard and a structured JSON API
// under /api/v1, built on Gin. The API is designed for an external, decoupled
// application (e.g. an FTC match-event listener) to mark capture windows and pull
// the RF data inside them.
package server

import (
	"embed"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"hackrf-logger/internal/store"
)

//go:embed assets/index.html
var assets embed.FS

// Status is the device + capture status surfaced at /api/v1/status. It uses
// plain fields (no cgo types) so this package stays hardware-independent.
type Status struct {
	Serial       string  `json:"serial"`
	Board        string  `json:"board"`
	Firmware     string  `json:"firmware"`
	FreqMinHz    int64   `json:"freqMinHz"`
	FreqMaxHz    int64   `json:"freqMaxHz"`
	BinWidthHz   float64 `json:"binWidthHz"`
	NumBins      int     `json:"numBins"`
	LNA          int     `json:"lna"`
	VGA          int     `json:"vga"`
	Amp          bool    `json:"amp"`
	SessionID    int64   `json:"sessionId"`
	Frames       uint64  `json:"frames"`
	SweepsPerSec float64 `json:"sweepsPerSec"`
	Dropped      uint64  `json:"dropped"`
	Streaming    bool    `json:"streaming"`
	UptimeSec    float64 `json:"uptimeSec"`
}

// Options configures cross-cutting server behavior.
type Options struct {
	// Token, if non-empty, is required as "Authorization: Bearer <token>" on
	// mutating endpoints (capture create/close/delete).
	Token string
	// CORSOrigin is the Access-Control-Allow-Origin value (default "*").
	CORSOrigin string
}

// Server wires the store and a status callback into a Gin engine.
type Server struct {
	store  *store.Store
	db     *store.DB // may be nil if persistence is disabled
	status func() Status
	opts   Options
	engine *gin.Engine
}

// New builds a Server. db may be nil (capture/history endpoints then return 503).
func New(st *store.Store, db *store.DB, status func() Status, opts Options) *Server {
	gin.SetMode(gin.ReleaseMode)
	s := &Server{store: st, db: db, status: status, opts: opts}

	r := gin.New()
	r.Use(gin.Recovery(), requestLogger(), cors(opts.CORSOrigin))
	s.routes(r)
	s.engine = r
	return s
}

// Handler returns the HTTP handler for serving.
func (s *Server) Handler() http.Handler { return s.engine }

func (s *Server) routes(r *gin.Engine) {
	r.GET("/", s.handleIndex)

	v1 := r.Group("/api/v1")
	v1.GET("/health", s.handleHealth)
	v1.GET("/status", s.handleStatus)
	v1.GET("/frame", s.handleFrame)
	v1.GET("/waterfall", s.handleWaterfall)
	v1.GET("/history", s.handleHistory)

	// Captures: external tools mark windows and pull their frames.
	v1.POST("/captures", s.auth(), s.handleCreateCapture)
	v1.GET("/captures", s.handleListCaptures)
	v1.GET("/captures/:id", s.handleGetCapture)
	v1.POST("/captures/:id/close", s.auth(), s.handleCloseCapture)
	v1.DELETE("/captures/:id", s.auth(), s.handleDeleteCapture)
	v1.GET("/captures/:id/frames", s.handleCaptureFrames)
	v1.GET("/captures/:id/export", s.handleCaptureExport)
}

// auth enforces the bearer token on mutating endpoints when one is configured.
func (s *Server) auth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.opts.Token != "" && c.GetHeader("Authorization") != "Bearer "+s.opts.Token {
			writeError(c, http.StatusUnauthorized, "unauthorized")
			c.Abort()
			return
		}
		c.Next()
	}
}

func (s *Server) handleIndex(c *gin.Context) {
	data, err := assets.ReadFile("assets/index.html")
	if err != nil {
		c.String(http.StatusInternalServerError, "dashboard unavailable")
		return
	}
	c.Data(http.StatusOK, "text/html; charset=utf-8", data)
}

func (s *Server) handleHealth(c *gin.Context) {
	writeJSON(c, http.StatusOK, gin.H{
		"ok":          true,
		"timeMs":      time.Now().UnixMilli(),
		"persistence": s.db != nil,
	})
}

func (s *Server) handleStatus(c *gin.Context) {
	writeJSON(c, http.StatusOK, s.status())
}

func (s *Server) handleFrame(c *gin.Context) {
	latest, ok := s.store.Latest()
	resp := gin.H{"freqs": s.store.Freqs()}
	if ok {
		resp["seq"] = latest.Seq
		resp["t"] = latest.TsMs
		resp["powers"] = latest.Powers
	}
	writeJSON(c, http.StatusOK, resp)
}

func (s *Server) handleWaterfall(c *gin.Context) {
	writeJSON(c, http.StatusOK, s.store.SnapshotSince(parseUint(c.Query("since"))))
}

func (s *Server) handleHistory(c *gin.Context) {
	if s.db == nil {
		writeError(c, http.StatusServiceUnavailable, "persistence disabled")
		return
	}
	session := int64(parseUint(c.Query("session")))
	if session == 0 {
		session = s.store.SessionID()
	}
	if session == 0 {
		writeError(c, http.StatusNotFound, "no session")
		return
	}
	from := int64(parseUint(c.Query("from")))
	to := int64(parseUint(c.Query("to")))
	if to == 0 {
		to = time.Now().UnixMilli()
	}
	step, _ := strconv.Atoi(c.Query("step"))

	freqs, frames, err := s.db.QueryFrames(session, from, to, step)
	if err != nil {
		writeError(c, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(c, http.StatusOK, gin.H{"session": session, "freqs": freqs, "frames": frames})
}

// --- Captures ---------------------------------------------------------------

func (s *Server) handleCreateCapture(c *gin.Context) {
	var req store.CaptureRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, http.StatusBadRequest, err.Error())
		return
	}
	cap, err := s.store.CreateCapture(req)
	if err != nil {
		writeCaptureError(c, err)
		return
	}
	writeJSON(c, http.StatusCreated, cap)
}

func (s *Server) handleListCaptures(c *gin.Context) {
	limit, _ := strconv.Atoi(c.Query("limit"))
	caps, err := s.store.ListCaptures(store.CaptureFilter{
		Code:   c.Query("code"),
		Status: c.Query("status"),
		Limit:  limit,
	})
	if err != nil {
		writeError(c, http.StatusInternalServerError, err.Error())
		return
	}
	if caps == nil {
		caps = []store.Capture{}
	}
	writeJSON(c, http.StatusOK, gin.H{"captures": caps})
}

func (s *Server) handleGetCapture(c *gin.Context) {
	id, ok := pathID(c)
	if !ok {
		return
	}
	cap, err := s.store.GetCapture(id)
	if err != nil {
		writeCaptureError(c, err)
		return
	}
	writeJSON(c, http.StatusOK, cap)
}

func (s *Server) handleCloseCapture(c *gin.Context) {
	id, ok := pathID(c)
	if !ok {
		return
	}
	var req store.CaptureCloseRequest
	if err := bindOptionalJSON(c, &req); err != nil {
		writeError(c, http.StatusBadRequest, err.Error())
		return
	}
	cap, err := s.store.CloseCapture(id, req)
	if err != nil {
		writeCaptureError(c, err)
		return
	}
	writeJSON(c, http.StatusOK, cap)
}

func (s *Server) handleDeleteCapture(c *gin.Context) {
	id, ok := pathID(c)
	if !ok {
		return
	}
	if err := s.store.DeleteCapture(id); err != nil {
		writeCaptureError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) handleCaptureFrames(c *gin.Context) {
	id, ok := pathID(c)
	if !ok {
		return
	}
	step, _ := strconv.Atoi(c.Query("step"))
	full := c.Query("full") == "1"
	cap, freqs, frames, err := s.store.CaptureFrames(id, step, full)
	if err != nil {
		writeCaptureError(c, err)
		return
	}
	writeJSON(c, http.StatusOK, gin.H{"capture": cap, "freqs": freqs, "frames": frames})
}

// handleCaptureExport returns a self-contained bundle (capture metadata + freq
// axis + frames) with a download-friendly filename, for the external app to save.
func (s *Server) handleCaptureExport(c *gin.Context) {
	id, ok := pathID(c)
	if !ok {
		return
	}
	step, _ := strconv.Atoi(c.Query("step"))
	full := c.Query("full") == "1"
	cap, freqs, frames, err := s.store.CaptureFrames(id, step, full)
	if err != nil {
		writeCaptureError(c, err)
		return
	}
	c.Header("Content-Disposition", "attachment; filename=capture-"+strconv.FormatInt(id, 10)+".json")
	writeJSON(c, http.StatusOK, gin.H{
		"capture":    cap,
		"freqs":      freqs,
		"frames":     frames,
		"binWidthHz": s.status().BinWidthHz,
		"exportedMs": time.Now().UnixMilli(),
	})
}

// --- helpers ----------------------------------------------------------------

func writeJSON(c *gin.Context, code int, v any) {
	c.Header("Cache-Control", "no-store")
	c.JSON(code, v)
}

func writeError(c *gin.Context, code int, msg string) {
	writeJSON(c, code, gin.H{"error": msg})
}

// writeCaptureError maps store errors to HTTP status codes.
func writeCaptureError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, store.ErrCaptureNotFound):
		writeError(c, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrNoSession):
		writeError(c, http.StatusConflict, err.Error())
	default:
		writeError(c, http.StatusBadRequest, err.Error())
	}
}

// bindOptionalJSON binds a JSON body, treating an empty body as a no-op so
// endpoints like capture close work with or without a body.
func bindOptionalJSON(c *gin.Context, v any) error {
	if c.Request.Body == nil || c.Request.ContentLength == 0 {
		return nil
	}
	if err := c.ShouldBindJSON(v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func pathID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(c, http.StatusBadRequest, "invalid capture id")
		return 0, false
	}
	return id, true
}

func parseUint(s string) uint64 {
	n, _ := strconv.ParseUint(s, 10, 64)
	return n
}
