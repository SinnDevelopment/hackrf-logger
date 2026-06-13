// Package dsp turns raw HackRF IQ sample blocks into calibrated power spectra.
//
// The frequency->bin mapping, windowing, and power scaling are deliberately a
// faithful port of the upstream hackrf_sweep tool
// (https://github.com/greatscottgadgets/hackrf, host/hackrf-tools/src/hackrf_sweep.c)
// so that the spectra this program records line up bin-for-bin with the proven
// reference implementation. The only intentional deviation is that the FFT size
// is constrained to a power of two so we can use a dependency-free radix-2 FFT
// instead of FFTW.
package dsp

import "math"

// IsPowerOfTwo reports whether n is a positive power of two.
func IsPowerOfTwo(n int) bool {
	return n > 0 && n&(n-1) == 0
}

// nearestPowerOfTwo returns the power of two closest to n (ties round up).
func nearestPowerOfTwo(n int) int {
	if n < 1 {
		return 1
	}
	lo := 1
	for lo<<1 <= n {
		lo <<= 1
	}
	hi := lo << 1
	if n-lo < hi-n {
		return lo
	}
	return hi
}

// hannWindow builds an N-point Hann window matching hackrf_sweep:
//
//	window[i] = 0.5 * (1 - cos(2*pi*i/(N-1)))
func hannWindow(n int) []float64 {
	w := make([]float64, n)
	if n == 1 {
		w[0] = 1
		return w
	}
	for i := 0; i < n; i++ {
		w[i] = 0.5 * (1.0 - math.Cos(2*math.Pi*float64(i)/float64(n-1)))
	}
	return w
}

// fftRadix2 computes an in-place forward DFT of a complex buffer whose length
// must be a power of two. It uses the same sign convention as FFTW's
// FFTW_FORWARD (X[k] = sum_n x[n] * exp(-2*pi*i*k*n/N)), so the output bin
// ordering matches hackrf_sweep exactly.
//
// re and im hold the real and imaginary parts and are overwritten with the
// transform. The caller owns the slices, allowing reuse across blocks.
func fftRadix2(re, im []float64) {
	n := len(re)
	if n <= 1 {
		return
	}

	// Bit-reversal permutation.
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			re[i], re[j] = re[j], re[i]
			im[i], im[j] = im[j], im[i]
		}
	}

	// Danielson-Lanczos butterflies.
	for length := 2; length <= n; length <<= 1 {
		ang := -2 * math.Pi / float64(length) // negative => forward transform
		wReal, wImag := math.Cos(ang), math.Sin(ang)
		for start := 0; start < n; start += length {
			curR, curI := 1.0, 0.0
			half := length >> 1
			for k := 0; k < half; k++ {
				a := start + k
				b := a + half
				// twiddle * lower half
				tr := curR*re[b] - curI*im[b]
				ti := curR*im[b] + curI*re[b]
				re[b] = re[a] - tr
				im[b] = im[a] - ti
				re[a] = re[a] + tr
				im[a] = im[a] + ti
				// advance twiddle factor
				curR, curI = curR*wReal-curI*wImag, curR*wImag+curI*wReal
			}
		}
	}
}

// logPower returns the power of one FFT bin in dB, matching hackrf_sweep's
// logPower(): 10*log10((re*scale)^2 + (im*scale)^2). The scale folds in the
// 1/N FFT normalisation. Zero-magnitude bins are clamped to a finite floor so
// the value is JSON-serialisable and chartable.
func logPower(re, im, scale float64) float64 {
	r := re * scale
	i := im * scale
	magsq := r*r + i*i
	if magsq <= 0 {
		return -200.0
	}
	return 10.0 * math.Log10(magsq)
}
