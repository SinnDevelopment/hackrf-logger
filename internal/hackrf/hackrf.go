// Package hackrf adapts github.com/SinnDevelopment/gohackrf to the buffering
// model this logger needs. It opens and configures a HackRF One through
// gohackrf, runs the firmware's hardware sweep mode, and copies the raw sweep
// transfers out of libhackrf's callback thread into a bounded free list,
// delivering them on a channel for host-side FFT. Transfers are dropped (and
// counted) rather than allocated unbounded when the consumer falls behind.
//
// All actual libhackrf interfacing is delegated to gohackrf; this package only
// adds the device-configuration defaults and the transfer plumbing that the
// rest of the logger depends on.
//
// Build requirements (inherited from gohackrf's cgo bindings):
//   - macOS:  brew install hackrf
//   - Linux:  apt install libhackrf-dev
package hackrf

import (
	"fmt"
	"sync/atomic"

	gohackrf "github.com/SinnDevelopment/gohackrf"

	"hackrf-logger/internal/dsp"
)

// transferBytes is the size of one sweep transfer buffer.
const transferBytes = dsp.BlocksPerTransfer * dsp.BytesPerBlock

// freelistDepth bounds how many transfer buffers are in flight; excess
// transfers are dropped (and counted) rather than allocated unbounded.
const freelistDepth = 8

// Init initialises libhackrf. Safe to call multiple times.
func Init() error { return gohackrf.Init() }

// Exit releases libhackrf global state. Call once at shutdown.
func Exit() { _ = gohackrf.Exit() }

// DeviceInfo describes the opened HackRF for display in the dashboard.
type DeviceInfo struct {
	Serial   string `json:"serial"`
	BoardID  string `json:"board"`
	Firmware string `json:"firmware"`
}

// Device is an open HackRF handle plus the plumbing to deliver sweep transfers.
type Device struct {
	dev *gohackrf.Device

	transfers chan []byte
	freelist  chan []byte
	dropped   atomic.Uint64
	stopping  atomic.Bool
}

// Open opens a HackRF. If serial is non-empty it selects that device by serial
// suffix; otherwise it opens the first device found.
func Open(serial string) (*Device, error) {
	if err := Init(); err != nil {
		return nil, err
	}
	d := &Device{
		transfers: make(chan []byte, freelistDepth),
		freelist:  make(chan []byte, freelistDepth),
	}
	for i := 0; i < freelistDepth; i++ {
		d.freelist <- make([]byte, transferBytes)
	}

	// OpenBySerial("") opens the first available device, covering both cases.
	dev, err := gohackrf.OpenBySerial(serial)
	if err != nil {
		return nil, fmt.Errorf("hackrf_open: %w", err)
	}
	d.dev = dev
	return d, nil
}

// Configure sets sample rate, baseband filter, gains and amp/antenna power to
// match hackrf_sweep's defaults plus the requested gains.
func (d *Device) Configure(lnaGain, vgaGain int, ampEnable, antennaPower bool) error {
	if err := d.dev.SetSampleRateManual(dsp.SampleRateHz, 1); err != nil {
		return fmt.Errorf("set sample rate: %w", err)
	}
	if err := d.dev.SetBasebandFilterBandwidth(dsp.BasebandFilterHz); err != nil {
		return fmt.Errorf("set baseband filter: %w", err)
	}
	if err := d.dev.SetVGAGain(uint32(vgaGain)); err != nil {
		return fmt.Errorf("set vga gain: %w", err)
	}
	if err := d.dev.SetLNAGain(uint32(lnaGain)); err != nil {
		return fmt.Errorf("set lna gain: %w", err)
	}
	if err := d.dev.SetAmpEnable(ampEnable); err != nil {
		return fmt.Errorf("set amp enable: %w", err)
	}
	if err := d.dev.SetAntennaEnable(antennaPower); err != nil {
		return fmt.Errorf("set antenna enable: %w", err)
	}
	return nil
}

// StartSweep programs and starts firmware sweep mode for the given plan. After
// this returns, sweep transfers arrive on Transfers().
func (d *Device) StartSweep(cfg dsp.SweepConfig) error {
	freqs := []uint16{uint16(cfg.FreqMinMHz), uint16(cfg.FreqMaxMHz)}
	if err := d.dev.InitSweep(
		freqs,
		dsp.BytesPerBlock,
		dsp.TuneStepMHz*1_000_000,
		dsp.SweepOffsetHz,
		gohackrf.SweepStyleInterleaved,
	); err != nil {
		return fmt.Errorf("hackrf_init_sweep: %w", err)
	}

	d.stopping.Store(false)
	if err := d.dev.StartRXSweep(d.onTransfer); err != nil {
		return fmt.Errorf("hackrf_start_rx_sweep: %w", err)
	}
	return nil
}

// Transfers delivers copied sweep transfer buffers. Each buffer must be returned
// to the device via Release once processed.
func (d *Device) Transfers() <-chan []byte { return d.transfers }

// Release returns a processed transfer buffer to the free list for reuse.
func (d *Device) Release(buf []byte) {
	select {
	case d.freelist <- buf[:cap(buf)]:
	default:
	}
}

// Dropped reports how many transfers were discarded because the consumer fell
// behind (no free buffer or full queue).
func (d *Device) Dropped() uint64 { return d.dropped.Load() }

// IsStreaming reports whether the device is currently streaming.
func (d *Device) IsStreaming() bool {
	streaming, _ := d.dev.IsStreaming()
	return streaming
}

// Stop halts sweep RX. It is safe to call when not streaming.
func (d *Device) Stop() error {
	d.stopping.Store(true)
	if err := d.dev.StopRX(); err != nil {
		return fmt.Errorf("hackrf_stop_rx: %w", err)
	}
	return nil
}

// Close stops streaming (best effort) and closes the device.
func (d *Device) Close() error {
	_ = d.Stop()
	if d.dev != nil {
		if err := d.dev.Close(); err != nil {
			return fmt.Errorf("hackrf_close: %w", err)
		}
		d.dev = nil
	}
	return nil
}

// Info reads identifying information from the device.
func (d *Device) Info() (DeviceInfo, error) {
	var info DeviceInfo

	ps, err := d.dev.BoardPartIDSerialNoRead()
	if err != nil {
		return info, fmt.Errorf("read part/serial: %w", err)
	}
	info.Serial = fmt.Sprintf("%08x%08x%08x%08x",
		ps.SerialNo[0], ps.SerialNo[1], ps.SerialNo[2], ps.SerialNo[3])

	if id, err := d.dev.BoardIDRead(); err == nil {
		info.BoardID = id.String()
	}
	if v, err := d.dev.VersionStringRead(); err == nil {
		info.Firmware = v
	}
	return info, nil
}

// onTransfer is the gohackrf sweep callback. It runs on libhackrf's transfer
// thread and must copy out of the transfer buffer before returning, since
// libhackrf reuses it for the next transfer. Returning 0 keeps transfers
// flowing; the device is stopped explicitly via Stop.
func (d *Device) onTransfer(t *gohackrf.Transfer) int {
	if d.stopping.Load() {
		return 0
	}
	src := t.Buffer[:t.ValidLength]
	select {
	case buf := <-d.freelist:
		buf = buf[:len(src)]
		copy(buf, src)
		select {
		case d.transfers <- buf:
		default:
			d.dropped.Add(1)
			d.Release(buf)
		}
	default:
		d.dropped.Add(1)
	}
	return 0
}
