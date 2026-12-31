package media

import "fmt"

// Keep the sender's media timeline across silence suppression and packet loss.
// Each step is one 20 ms frame in the corresponding RTP clock domain.
type audioClock struct {
	last, inputStep, output uint32
}

func (c *audioClock) mapFrame(ts, inputStep, outputStep uint32) (uint32, bool) {
	delta := ts - c.last
	switch {
	case c.inputStep != inputStep:
		c.output += outputStep
	case delta == 0 || (int32(delta) < 0 && c.last-ts < 500*inputStep):
		return 0, false // duplicate or late speech
	case int32(delta) < 0:
		c.output += outputStep // source restarted
	default:
		c.output += uint32(uint64(delta) * uint64(outputStep) / uint64(inputStep))
	}
	c.last, c.inputStep = ts, inputStep
	return c.output, true
}

// Retain only an incomplete AMR frame. Never join samples across an RTP gap.
type speechBuffer struct {
	pcm        [320]int16
	used       int
	next, step uint32
	marker     bool
}

func (s *speechBuffer) push(pcm []int16, ts, step uint32, marker bool, send func([]int16, uint32, bool)) {
	if s.step != step || ts != s.next || marker {
		s.used = 0
		s.marker = marker
	}
	s.step = step
	for len(pcm) > 0 {
		n := copy(s.pcm[s.used:], pcm)
		s.used += n
		ts += uint32(n) * step / 320
		pcm = pcm[n:]
		if s.used == 320 {
			send(s.pcm[:], ts-step, s.marker)
			s.used = 0
			s.marker = false
		}
	}
	s.next = ts
}

// Split RFC 4867 mono packets before decoding. In bandwidth-efficient mode
// the speech bits follow the complete TOC list without per-frame padding.
func splitAMR(p []byte, aligned, wide bool) ([][]byte, error) {
	if len(p) < 2 {
		return nil, fmt.Errorf("short AMR packet")
	}
	if (aligned && p[1]&128 == 0) || (!aligned && p[0]&8 == 0) {
		return [][]byte{p}, nil
	}
	sizes := &nbBits
	if wide {
		sizes = &amrwbSpeechBits
	}
	header, tocBits := 4, 6
	if aligned {
		header, tocBits = 8, 8
	}
	r := bitReader{b: p, pos: header}
	var toc []byte
	total := header
	for {
		if len(toc) >= 6 || r.pos+tocBits > 8*len(p) {
			return nil, fmt.Errorf("invalid AMR TOC list")
		}
		t := r.readBits(tocBits) << (8 - tocBits)
		ft := t >> 3 & 15
		n := sizes[ft]
		if n == 0 && ft != 15 {
			return nil, fmt.Errorf("invalid AMR frame type")
		}
		if aligned {
			n = (n + 7) &^ 7
		}
		total += tocBits + n
		toc = append(toc, t&0x7c)
		if t&128 == 0 {
			break
		}
	}
	if (total+7)/8 != len(p) {
		return nil, fmt.Errorf("AMR packet length mismatch")
	}
	frames := make([][]byte, len(toc))
	for i, t := range toc {
		n := sizes[t>>3]
		if aligned {
			n = (n + 7) &^ 7
		}
		out := make([]byte, (header+tocBits+n+7)/8)
		out[0] = p[0] & 0xf0
		w := bitWriter{b: out, pos: header}
		w.writeBits(t>>(8-tocBits), tocBits)
		for ; n > 0; n-- {
			w.writeBits(r.readBits(1), 1)
		}
		frames[i] = out
	}
	return frames, nil
}

var nbBits = [16]int{95, 103, 118, 134, 148, 159, 204, 244, 39}

// Validate the single-frame RFC 4867 layout before unpacking or calling OpenCORE.
// Q=0 requests decoder concealment instead of playing damaged speech.
func checkAMRFrame(p []byte, aligned bool, sizes *[16]int) (ft byte, bad int, err error) {
	if len(p) < 2 {
		return 0, 0, fmt.Errorf("missing AMR header")
	}
	toc := p[1]
	headerBits := 16
	if !aligned {
		toc = p[0]<<4 | p[1]>>4
		headerBits = 10
	}
	ft = toc >> 3 & 15
	if toc&128 != 0 || (sizes[ft] == 0 && ft != 15) {
		return 0, 0, fmt.Errorf("unsupported AMR TOC %#x", toc)
	}
	if want := (headerBits + sizes[ft] + 7) / 8; len(p) != want {
		return 0, 0, fmt.Errorf("AMR mode %d: got %d bytes, want %d", ft, len(p), want)
	}
	if toc&4 == 0 {
		bad = 1
	}
	return ft, bad, nil
}
