package media

import (
	"math"
	"slices"
	"testing"
)

func TestSpeechContinuity(t *testing.T) {
	x := make([]int16, 160*25)
	for i := range x {
		x[i] = int16(10000 * math.Sin(2*math.Pi*3100*float64(i)/8000))
	}
	var continuous, streaming voiceInterpolator
	whole := continuous.upsample8to16(x)
	var parts []int16
	for i := 0; i < len(x); i += 160 {
		parts = append(parts, streaming.upsample8to16(x[i:i+160])...)
	}
	peak := 0
	for i, v := range parts {
		peak = max(peak, int(math.Abs(float64(v)-float64(whole[i]))))
	}
	t.Logf("peak packet boundary error %d PCM units", peak)
	if !slices.Equal(whole, parts) {
		t.Error("audio depends on packet boundaries")
	}
	var real, imag float64
	for i, v := range parts[320:] {
		a := 2 * math.Pi * 4900 * float64(i) / 16000
		real += float64(v) * math.Cos(a)
		imag += float64(v) * math.Sin(a)
	}
	db := 20 * math.Log10(2*math.Hypot(real, imag)/float64(len(parts)-320)/10000)
	t.Logf("4900 Hz image %.1f dB relative to input", db)
	if db > -42 {
		t.Error("audible spectral image")
	}
}

func TestSpeechFilterLevel(t *testing.T) {
	for _, hz := range []float64{300, 1000, 2400, 3100, 3400} {
		var interp voiceInterpolator
		var power float64
		for frame := 0; frame < 20; frame++ {
			var in [160]int16
			for i := range in {
				in[i] = int16(10000 * math.Sin(2*math.Pi*hz*float64(frame*160+i)/8000))
			}
			out := interp.upsample8to16(in[:])
			if frame > 0 {
				for _, v := range out {
					power += float64(v) * float64(v)
				}
			}
		}
		db := 10 * math.Log10(power/(19*320*5e7))
		t.Logf("%.0f Hz %.3f dB", hz, db)
		if math.Abs(db) > 0.1 {
			t.Error("speech level changed")
		}
		tail := interp.upsample8to16(make([]int16, 320))
		for _, v := range tail[64:] {
			if v != 0 {
				t.Fatal("nonzero output after filter settled")
			}
		}
	}
}
