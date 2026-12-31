package media

import (
	"bytes"
	"net/netip"
	"strings"
	"testing"
)

func TestSpeechClock(t *testing.T) {
	var c audioClock
	start := uint32(0xffffff60)
	for _, tc := range []struct{ offset, want uint32 }{{0, 960}, {160, 1920}, {160, 0}, {0, 0}, {640, 4800}} {
		got, ok := c.mapFrame(start+tc.offset, 160, 960)
		if got != tc.want || ok != (tc.want != 0) {
			t.Fatalf("timestamp offset %d got %d %v", tc.offset, got, ok)
		}
	}
}
func TestPacketDurations(t *testing.T) {
	for _, step := range []uint32{960, 160} {
		var s speechBuffer
		var out []uint32
		send := func(x []int16, ts uint32, marker bool) {
			if len(x) != 320 || marker != (len(out) == 0) {
				t.Fatal("bad framing")
			}
			out = append(out, ts)
		}
		s.push(make([]int16, 160), 0, step, true, send)
		s.push(make([]int16, 160), step/2, step, false, send)
		s.push(make([]int16, 960), step, step, false, send)
		s.push(make([]int16, 160), 4*step, step, false, send)
		s.push(make([]int16, 320), 6*step, step, false, send)
		if len(out) != 5 {
			t.Fatal(out)
		}
		for i, n := range []uint32{0, 1, 2, 3, 6} {
			if out[i] != n*step {
				t.Fatal(out)
			}
		}
	}
}
func TestAMRAggregation(t *testing.T) {
	for _, wide := range []bool{true, false} {
		for _, aligned := range []bool{true, false} {
			var packet []byte
			var frames [][]byte
			if wide {
				c := NewAMRWBCodec(aligned, "")
				defer c.Close()
				for i := 0; i < 2; i++ {
					x, err := c.EncodePCM16(make([]int16, 320))
					if err != nil {
						t.Fatal(err)
					}
					frames = append(frames, x)
				}
			} else {
				c := NewAMRCodec(aligned)
				defer c.Close()
				for i := 0; i < 2; i++ {
					x, err := c.PCM16ToAMRPayload(make([]int16, 160))
					if err != nil {
						t.Fatal(err)
					}
					frames = append(frames, x)
				}
			}
			if aligned {
				packet = []byte{240, frames[0][1] | 128, frames[1][1]}
				for _, x := range frames {
					packet = append(packet, x[2:]...)
				}
			} else {
				bits := 244
				if wide {
					bits = 477
				}
				packet = make([]byte, (16+2*bits+7)/8)
				packet[0] = 240
				w := bitWriter{b: packet, pos: 4}
				for i, x := range frames {
					r := bitReader{b: x, pos: 4}
					w.writeBits(r.readBits(6)|byte((1-i)<<5), 6)
				}
				for _, x := range frames {
					r := bitReader{b: x, pos: 10}
					for i := 0; i < bits; i++ {
						w.writeBits(r.readBits(1), 1)
					}
				}
			}
			got, err := splitAMR(packet, aligned, wide)
			if err != nil || len(got) != 2 || !bytes.Equal(got[0], frames[0]) || !bytes.Equal(got[1], frames[1]) {
				t.Fatalf("wide=%v aligned=%v err=%v", wide, aligned, err)
			}
			if _, err = splitAMR(packet[:len(packet)-1], aligned, wide); err == nil {
				t.Fatal("accepted truncated packet")
			}
		}
	}
}
func TestWidebandFallback(t *testing.T) {
	offer := BuildIMSSDP(netip.MustParseAddr("192.0.2.1"), 4000, 96, false)
	if strings.Count(offer, "AMR-WB/16000") != 2 || !strings.Contains(offer, "m=audio 4000 RTP/AVP 97 99 96 ") {
		t.Fatal(offer)
	}
	for _, pt := range []string{"97", "99", "96"} {
		answer := strings.Replace(offer, "97 99 96 102 101", pt, 1)
		s, err := ParseSDP(answer)
		if err != nil || s.UseAMRWB != (pt != "96") || s.AMRWBOctetAligned != (pt == "99") || (pt == "96" && s.AMRPayload != 96) {
			t.Fatal(pt, s, err)
		}
	}
}
