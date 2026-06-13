package hackrf

import (
	"os"
	"testing"
	"time"

	"hackrf-logger/internal/dsp"
)

// TestOpenAndSweep exercises the real device. It is skipped unless a HackRF is
// present, so it is a no-op in headless CI. Set HACKRF_HARDWARE=1 to require it.
func TestOpenAndSweep(t *testing.T) {
	requireHW := os.Getenv("HACKRF_HARDWARE") == "1"

	dev, err := Open("")
	if err != nil {
		if requireHW {
			t.Fatalf("HACKRF_HARDWARE=1 but Open failed: %v", err)
		}
		t.Skipf("no HackRF available: %v", err)
	}
	defer func() {
		_ = dev.Close()
		Exit()
	}()

	info, err := dev.Info()
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.Serial == "" {
		t.Error("empty serial from Info")
	}
	t.Logf("device: serial=%s board=%q firmware=%q", info.Serial, info.BoardID, info.Firmware)

	if err := dev.Configure(16, 20, false, false); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	cfg := dsp.PlanSweep(5150, 5250, 1_000_000)
	if err := dev.StartSweep(cfg); err != nil {
		t.Fatalf("StartSweep: %v", err)
	}

	// Expect at least one transfer promptly.
	select {
	case buf := <-dev.Transfers():
		if len(buf) == 0 {
			t.Error("empty transfer")
		}
		dev.Release(buf)
	case <-time.After(5 * time.Second):
		t.Error("no sweep transfer within 5s")
	}
	if err := dev.Stop(); err != nil {
		t.Errorf("Stop: %v", err)
	}
}
