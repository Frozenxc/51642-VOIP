package media

import (
	"bytes"
	"math"
	"testing"
)

func TestVoiceRTPFraming(t *testing.T) {
	p := make([]byte, 16)
	p[0], p[1] = 0xb1, 97 // padding, extension, one CSRC
	p = append(p, 0xbe, 0xde, 0, 1, 0x10, 42, 0, 0, 11, 12, 13, 0, 2)
	_, v, _, ok := ParseRTPPacket(p, 97)
	if !ok || !bytes.Equal(v, []byte{11, 12, 13}) {
		t.Fatalf("speech bytes %x", v)
	}
	for _, n := range []byte{0, 5, 255} {
		p[len(p)-1] = n
		if _, _, _, ok := ParseRTPPacket(p, 97); ok {
			t.Errorf("accepted padding %d", n)
		}
	}
	p[0] = 0x91
	for i := 16; i <= 24; i++ {
		if _, _, _, ok := ParseRTPPacket(p[:i], 97); ok {
			t.Errorf("accepted truncated extension %d", i)
		}
	}
}

func TestVoiceWideband(t *testing.T) {
	for _, oa := range []bool{false, true} {
		c := NewAMRWBCodec(oa, "")
		defer c.Close()
		for mode := 0; mode <= 8; mode++ {
			raw := make([]byte, 1+(amrwbSpeechBits[mode]+7)/8)
			raw[0] = byte(mode<<3) | 4
			p := packBandwidthEfficientAMRWB(raw)
			if oa {
				p = append([]byte{240}, raw...)
			}
			if _, err := c.DecodePCM16(p[:len(p)-1]); err == nil {
				t.Fatalf("accepted short mode %d aligned=%v", mode, oa)
			}
			if _, err := c.DecodePCM16(p); err != nil {
				t.Fatal(err)
			}
			if oa {
				p[1] |= 128
			} else {
				p[0] |= 8
			}
			if _, err := c.DecodePCM16(p); err == nil {
				t.Fatal("multiple TOCs treated as one frame")
			}
		}
	}
}

func TestVoiceConversion(t *testing.T) {
	for _, hz := range []float64{1000, 5100} {
		var filter voiceDecimator
		var energy float64
		for frame := 0; frame < 10; frame++ {
			x := make([]int16, 320)
			for i := range x {
				x[i] = int16(12000 * math.Sin(2*math.Pi*hz*float64(frame*320+i)/16000))
			}
			y := filter.downsample16to8(x)
			if frame > 0 {
				for _, v := range y {
					energy += float64(v) * float64(v)
				}
			}
		}
		db := 10 * math.Log10(energy/(9*160*12000*12000/2))
		t.Logf("%.0f Hz: %.2f dB", hz, db)
		if (hz == 1000 && math.Abs(db) > 0.2) || (hz == 5100 && db > -45) {
			t.Error("unexpected filter response")
		}
	}
}

func TestVoiceRoundTrip(t *testing.T) {
	for _, oa := range []bool{false, true} {
		wb := NewAMRWBCodec(oa, "")
		defer wb.Close()
		nb := NewAMRCodec(oa)
		defer nb.Close()
		op, err := NewOpusCodec()
		if err != nil {
			t.Fatal(err)
		}
		defer op.Close()
		var filter voiceDecimator
		var energy float64
		for frame := 0; frame < 20; frame++ {
			x := make([]int16, 320)
			for i := range x {
				x[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(frame*320+i)/16000))
			}
			p, err := wb.EncodePCM16(x)
			if err != nil {
				t.Fatal(err)
			}
			y, err := wb.DecodePCM16(p)
			if err != nil {
				t.Fatal(err)
			}
			enc, err := op.Encode16k(y, make([]byte, 256))
			if err != nil {
				t.Fatal(err)
			}
			z, err := op.Decode16k(enc, make([]int16, 320))
			if err != nil || len(z) != 320 {
				t.Fatalf("Opus: %d samples, %v", len(z), err)
			}
			n, err := nb.PCM16ToAMRPayload(filter.downsample16to8(z))
			if err != nil {
				t.Fatal(err)
			}
			v, err := nb.AMRPayloadToPCM16(n)
			if err != nil || len(v) != 160 {
				t.Fatalf("AMR: %d samples, %v", len(v), err)
			}
			for _, s := range v {
				energy += float64(s) * float64(s)
			}
		}
		if energy < 1e8 {
			t.Fatal("unexpected silence")
		}
	}
}
