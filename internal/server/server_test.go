package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"hackrf-logger/internal/dsp"
	"hackrf-logger/internal/store"
)

func newTestServer(t *testing.T, opts Options) (*Server, *store.Store) {
	t.Helper()
	db, err := store.OpenDB(filepath.Join(t.TempDir(), "srv.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	st := store.New(db, store.Config{NumBins: 2, Capacity: 100, LogInterval: time.Hour})

	// Seed a session with a few frames so captures have something to bind to.
	freqs := []float64{5.15e9, 5.16e9}
	now := time.Now()
	for i := 0; i < 10; i++ {
		st.Add(&dsp.Frame{Time: now.Add(time.Duration(i) * 100 * time.Millisecond), Freqs: freqs, Powers: []float64{-60, -70}})
	}
	status := func() Status { return Status{Serial: "TESTSERIAL", NumBins: 2, BinWidthHz: 1e6} }
	return New(st, db, status, opts), st
}

func do(t *testing.T, srv *Server, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestHealthAndStatus(t *testing.T) {
	srv, _ := newTestServer(t, Options{})

	rec := do(t, srv, "GET", "/api/v1/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health code = %d", rec.Code)
	}
	var h map[string]any
	json.Unmarshal(rec.Body.Bytes(), &h)
	if h["ok"] != true {
		t.Errorf("health ok = %v", h["ok"])
	}

	rec = do(t, srv, "GET", "/api/v1/status", "", nil)
	var st Status
	json.Unmarshal(rec.Body.Bytes(), &st)
	if st.Serial != "TESTSERIAL" {
		t.Errorf("status serial = %q", st.Serial)
	}
}

func TestCaptureCreateAndFetch(t *testing.T) {
	srv, _ := newTestServer(t, Options{})

	rec := do(t, srv, "POST", "/api/v1/captures", "", store.CaptureRequest{
		Label: "Q3", Code: "USCMP", PreRollMs: 2000,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create code = %d body=%s", rec.Code, rec.Body)
	}
	var c store.Capture
	json.Unmarshal(rec.Body.Bytes(), &c)
	if c.ID == 0 || c.Status != store.CaptureOpen || c.Code != "USCMP" {
		t.Fatalf("unexpected capture %+v", c)
	}

	// list
	rec = do(t, srv, "GET", "/api/v1/captures?code=USCMP", "", nil)
	var list struct {
		Captures []store.Capture `json:"captures"`
	}
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Captures) != 1 {
		t.Fatalf("list len = %d", len(list.Captures))
	}

	// frames in the window (pre-roll backfill)
	rec = do(t, srv, "GET", "/api/v1/captures/1/frames", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("frames code = %d", rec.Code)
	}
	var fr struct {
		Capture store.Capture     `json:"capture"`
		Freqs   []float64         `json:"freqs"`
		Frames  []store.HistFrame `json:"frames"`
	}
	json.Unmarshal(rec.Body.Bytes(), &fr)
	if len(fr.Freqs) != 2 || len(fr.Frames) == 0 {
		t.Errorf("expected backfilled frames, got freqs=%d frames=%d", len(fr.Freqs), len(fr.Frames))
	}

	// close (immediate, no post-roll)
	rec = do(t, srv, "POST", "/api/v1/captures/1/close", "", store.CaptureCloseRequest{})
	json.Unmarshal(rec.Body.Bytes(), &c)
	if c.Status != store.CaptureClosed {
		t.Errorf("after close status = %q", c.Status)
	}
}

func TestCaptureNotFound(t *testing.T) {
	srv, _ := newTestServer(t, Options{})
	rec := do(t, srv, "GET", "/api/v1/captures/999", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing capture code = %d, want 404", rec.Code)
	}
}

func TestAuthRequiredForWrites(t *testing.T) {
	srv, _ := newTestServer(t, Options{Token: "secret"})

	// No token -> 401.
	rec := do(t, srv, "POST", "/api/v1/captures", "", store.CaptureRequest{Label: "x"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no-token create code = %d, want 401", rec.Code)
	}
	// Reads stay open.
	if rec2 := do(t, srv, "GET", "/api/v1/captures", "", nil); rec2.Code != http.StatusOK {
		t.Fatalf("read code = %d, want 200", rec2.Code)
	}
	// With token -> created.
	rec = do(t, srv, "POST", "/api/v1/captures", "secret", store.CaptureRequest{Label: "x"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("token create code = %d, want 201", rec.Code)
	}
}

func TestCORSPreflight(t *testing.T) {
	srv, _ := newTestServer(t, Options{})
	req := httptest.NewRequest("OPTIONS", "/api/v1/captures", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Errorf("preflight code = %d, want 204", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("missing CORS origin header")
	}
}
