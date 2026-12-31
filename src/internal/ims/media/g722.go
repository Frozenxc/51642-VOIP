package media

// Pure-Go ITU-T G.722 (64 kbps, 16 kHz wideband) encoder and decoder,
// plus 8 kHz <-> 16 kHz linear resamplers for mixed-rate bridging.
//
// In RTP (RFC 3551), G.722 uses payload type 9 and an 8000 Hz RTP timestamp
// clock (160 timestamp ticks per 20 ms frame = 320 PCM16 audio samples at 16 kHz
// encoded into 160 bytes).

const g722FrameSamples = 320 // 20 ms at 16 kHz
const g722FrameBytes = 160

var qmfCoeffs = [12]int32{
	3, -11, 12, 32, -210, 951, 3876, -805, 362, -156, 53, -11,
}

var (
	q6    = [32]int32{0, 35, 72, 110, 150, 190, 233, 276, 323, 370, 422, 473, 530, 587, 650, 714, 786, 858, 940, 1023, 1121, 1219, 1339, 1458, 1612, 1765, 1980, 2195, 2557, 2919, 0, 0}
	iln   = [32]int32{0, 63, 62, 31, 30, 29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 0}
	ilp   = [32]int32{0, 61, 60, 59, 58, 57, 56, 55, 54, 53, 52, 51, 50, 49, 48, 47, 46, 45, 44, 43, 42, 41, 40, 39, 38, 37, 36, 35, 34, 33, 32, 0}
	wl    = [8]int32{-60, -30, 58, 172, 334, 538, 1198, 3042}
	rl42  = [16]int32{0, 7, 6, 5, 4, 3, 2, 1, 7, 6, 5, 4, 3, 2, 1, 0}
	ilb   = [32]int32{2048, 2093, 2139, 2186, 2233, 2282, 2332, 2383, 2435, 2489, 2543, 2599, 2656, 2714, 2774, 2834, 2896, 2960, 3025, 3091, 3158, 3228, 3298, 3371, 3444, 3520, 3597, 3676, 3756, 3838, 3922, 4008}
	qm4   = [16]int32{0, -20456, -12896, -8968, -6288, -4240, -2584, -1200, 20456, 12896, 8968, 6288, 4240, 2584, 1200, 0}
	qm2   = [4]int32{-7408, -1616, 7408, 1616}
	qh2   = [4]int32{-9888, -2848, 9888, 2848}
	wh    = [3]int32{0, -214, 798}
	rh2   = [4]int32{2, 1, 2, 1}
	qq4   = [16]int32{0, -20456, -12896, -8968, -6288, -4240, -2584, -1200, 20456, 12896, 8968, 6288, 4240, 2584, 1200, 0}
	qq6   = [64]int32{
		-136, -136, -136, -136, -24808, -21904, -19008, -16704,
		-14984, -13512, -12280, -11192, -10232, -9360, -8576, -7856,
		-7192, -6576, -6000, -5456, -4944, -4464, -4008, -3576,
		-3168, -2776, -2400, -2032, -1688, -1360, -1040, -728,
		24808, 21904, 19008, 16704, 14984, 13512, 12280, 11192,
		10232, 9360, 8576, 7856, 7192, 6576, 6000, 5456,
		4944, 4464, 4008, 3576, 3168, 2776, 2400, 2032,
		1688, 1360, 1040, 728, 432, 136, -432, -136,
	}
	misil = [32]int32{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31}
	ihn   = [3]int32{0, 1, 0}
	ihp   = [3]int32{0, 3, 2}
)

type g722Band struct {
	s      int32
	sp     int32
	sz     int32
	r      [3]int32
	a      [3]int32
	ap     [3]int32
	p      [3]int32
	d      [7]int32
	b      [7]int32
	bp     [7]int32
	sg     [7]int32
	nb     int32
	det    int32
	nbl    int32
}

// G722Codec implements stateful ITU-T G.722 64 kbps encoding and decoding at 16 kHz.
type G722Codec struct {
	encX    [24]int32
	decX    [24]int32
	encBand [2]g722Band
	decBand [2]g722Band
}

func NewG722Codec() *G722Codec {
	c := &G722Codec{}
	c.encBand[0].det = 32
	c.encBand[1].det = 8
	c.decBand[0].det = 32
	c.decBand[1].det = 8
	return c
}

func scaleDet(ilbVal, shift int32) int32 {
	if shift >= 0 {
		return ilbVal >> shift
	}
	return ilbVal << (-shift)
}

func saturate16(v int32) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(v)
}

func block4(s *g722Band, d int32) {
	s.d[0] = d
	// 1. Update 6th-order adaptive zero predictor (b[1..6])
	for i := 1; i <= 6; i++ {
		var wd1 int32 = -128
		if (s.d[i] ^ s.d[0]) >= 0 {
			wd1 = 128
		}
		s.bp[i] = wd1 + ((s.b[i] * 32640) >> 15)
		if s.bp[i] > 32767 {
			s.bp[i] = 32767
		} else if s.bp[i] < -32768 {
			s.bp[i] = -32768
		}
		s.b[i] = s.bp[i]
	}

	// 2. Shift d[0..6] and r[0..2], p[0..2], compute new p[0] and r[0]
	for i := 6; i >= 1; i-- {
		s.d[i] = s.d[i-1]
	}
	s.r[2] = s.r[1]
	s.r[1] = s.r[0]
	s.p[2] = s.p[1]
	s.p[1] = s.p[0]

	s.r[0] = s.s + d
	if s.r[0] > 16383 {
		s.r[0] = 16383
	} else if s.r[0] < -16384 {
		s.r[0] = -16384
	}
	s.p[0] = s.sz + d
	if s.p[0] > 16383 {
		s.p[0] = 16383
	} else if s.p[0] < -16384 {
		s.p[0] = -16384
	}

	// 3. Update 2nd-order adaptive pole predictor (a[1..2]) using new p[0], p[1], p[2]
	var wd1 int32 = -s.a[1]
	if (s.p[0] ^ s.p[1]) < 0 {
		wd1 = s.a[1]
	}
	if wd1 > 8191 {
		wd1 = 8191
	} else if wd1 < -8192 {
		wd1 = -8192
	}
	wd2 := (wd1 * 4) >> 7 // clamp(a1)*4/128 = a1/32
	var wd3 int32 = -128
	if (s.p[0] ^ s.p[2]) >= 0 {
		wd3 = 128
	}
	s.ap[2] = wd2 + wd3 + ((s.a[2] * 32256) >> 15)
	if s.ap[2] > 12288 {
		s.ap[2] = 12288
	} else if s.ap[2] < -12288 {
		s.ap[2] = -12288
	}

	var p1wd int32 = -192
	if (s.p[0] ^ s.p[1]) >= 0 {
		p1wd = 192
	}
	s.ap[1] = p1wd + ((s.a[1] * 32512) >> 15)
	lim := 15360 - s.ap[2]
	if s.ap[1] > lim {
		s.ap[1] = lim
	} else if s.ap[1] < -lim {
		s.ap[1] = -lim
	}
	s.a[1] = s.ap[1]
	s.a[2] = s.ap[2]

	// 4. Compute predicted signal s = sp + sz
	var sz int32
	for i := 1; i <= 6; i++ {
		sz += (s.b[i] * s.d[i]) >> 14
	}
	s.sz = sz
	s.sp = ((s.a[1] * s.r[1]) + (s.a[2] * s.r[2])) >> 14
	s.s = s.sp + s.sz
	if s.s > 16383 {
		s.s = 16383
	} else if s.s < -16384 {
		s.s = -16384
	}
}

// Encode encodes 16 kHz PCM16 samples (even length, typically 320 samples = 20 ms) into G.722 bytes.
func (c *G722Codec) Encode(pcm []int16) []byte {
	out := make([]byte, len(pcm)/2)
	for j := 0; j+1 < len(pcm); j += 2 {
		for i := 23; i >= 2; i-- {
			c.encX[i] = c.encX[i-2]
		}
		c.encX[1] = int32(pcm[j+1])
		c.encX[0] = int32(pcm[j])

		var sumeven, sumodd int32
		for i := 0; i < 12; i++ {
			sumeven += c.encX[2*i] * qmfCoeffs[i]
			sumodd += c.encX[2*i+1] * qmfCoeffs[11-i]
		}
		xlow := (sumeven + sumodd) >> 14
		xhigh := (sumeven - sumodd) >> 14
		if xlow > 16383 {
			xlow = 16383
		} else if xlow < -16384 {
			xlow = -16384
		}
		if xhigh > 16383 {
			xhigh = 16383
		} else if xhigh < -16384 {
			xhigh = -16384
		}

		// Low band
		el := xlow - c.encBand[0].s
		wd := el
		if wd < 0 {
			wd = -wd
		}
		var sil int32 = 1
		for sil < 30 {
			wd1 := (q6[sil] * c.encBand[0].det) >> 12
			if wd < wd1 {
				break
			}
			sil++
		}
		var il int32
		if el < 0 {
			il = iln[sil]
		} else {
			il = ilp[sil]
		}
		il4 := il >> 2
		dlow := (c.encBand[0].det * qm4[il4]) >> 15
		block4(&c.encBand[0], dlow)
		wd2 := rl42[il4]
		c.encBand[0].nb = (c.encBand[0].nb*127)>>7 + wl[wd2]
		if c.encBand[0].nb < 0 {
			c.encBand[0].nb = 0
		} else if c.encBand[0].nb > 18432 {
			c.encBand[0].nb = 18432
		}
		wd1 := (c.encBand[0].nb >> 6) & 31
		if c.encBand[0].nb < 384 {
			wd1 = 0
		}
		wd3 := (c.encBand[0].nb >> 11) + 8
		c.encBand[0].det = scaleDet(ilb[wd1], 15-wd3)

		// High band
		eh := xhigh - c.encBand[1].s
		wd = eh
		if wd < 0 {
			wd = -wd
		}
		wd1 = (564 * c.encBand[1].det) >> 12
		var mih int32 = 1
		if wd >= wd1 {
			mih = 2
		}
		var ih int32
		if eh < 0 {
			ih = ihn[mih]
		} else {
			ih = ihp[mih]
		}
		dhigh := (c.encBand[1].det * qh2[ih]) >> 15
		block4(&c.encBand[1], dhigh)
		wd2 = rh2[ih]
		c.encBand[1].nb = (c.encBand[1].nb*127)>>7 + wh[wd2]
		if c.encBand[1].nb < 0 {
			c.encBand[1].nb = 0
		} else if c.encBand[1].nb > 22528 {
			c.encBand[1].nb = 22528
		}
		wd1 = (c.encBand[1].nb >> 6) & 31
		wd3 = (c.encBand[1].nb >> 11) + 10
		c.encBand[1].det = scaleDet(ilb[wd1], 15-wd3)

		out[j/2] = byte(((ih & 3) << 6) | (il & 63))
	}
	return out
}

// Decode decodes G.722 bytes into 16 kHz PCM16 samples (2 samples per byte).
func (c *G722Codec) Decode(data []byte) []int16 {
	out := make([]int16, len(data)*2)
	for j, code := range data {
		il := int32(code & 63)
		ih := int32((code >> 6) & 3)

		// Low band
		dlow6 := (c.decBand[0].det * qq6[il]) >> 15
		rlow := c.decBand[0].s + dlow6
		if rlow > 16383 {
			rlow = 16383
		} else if rlow < -16384 {
			rlow = -16384
		}
		il4 := il >> 2
		dlow := (c.decBand[0].det * qq4[il4]) >> 15
		block4(&c.decBand[0], dlow)
		wd2 := rl42[il4]
		c.decBand[0].nb = (c.decBand[0].nb*127)>>7 + wl[wd2]
		if c.decBand[0].nb < 0 {
			c.decBand[0].nb = 0
		} else if c.decBand[0].nb > 18432 {
			c.decBand[0].nb = 18432
		}
		wd1 := (c.decBand[0].nb >> 6) & 31
		wd3 := (c.decBand[0].nb >> 11) + 8
		c.decBand[0].det = scaleDet(ilb[wd1], 15-wd3)

		// High band
		dhigh := (c.decBand[1].det * qh2[ih]) >> 15
		rhigh := c.decBand[1].s + dhigh
		if rhigh > 16383 {
			rhigh = 16383
		} else if rhigh < -16384 {
			rhigh = -16384
		}
		block4(&c.decBand[1], dhigh)
		wd2 = rh2[ih]
		c.decBand[1].nb = (c.decBand[1].nb*127)>>7 + wh[wd2]
		if c.decBand[1].nb < 0 {
			c.decBand[1].nb = 0
		} else if c.decBand[1].nb > 22528 {
			c.decBand[1].nb = 22528
		}
		wd1 = (c.decBand[1].nb >> 6) & 31
		wd3 = (c.decBand[1].nb >> 11) + 10
		c.decBand[1].det = scaleDet(ilb[wd1], 15-wd3)

		// QMF synthesis
		for i := 23; i >= 2; i-- {
			c.decX[i] = c.decX[i-2]
		}
		c.decX[1] = rlow - rhigh
		c.decX[0] = rlow + rhigh

		var xout1, xout2 int32
		for i := 0; i < 12; i++ {
			xout1 += c.decX[2*i] * qmfCoeffs[11-i]
			xout2 += c.decX[2*i+1] * qmfCoeffs[i]
		}
		out[2*j] = saturate16(xout1 >> 11)
		out[2*j+1] = saturate16(xout2 >> 11)
	}
	return out
}

// voiceInterpolator keeps the last 32 input samples across RTP packets.
// A 65-tap Blackman-windowed half-band FIR has a 2 ms group delay.
// Even outputs are delayed originals. Odd outputs use symmetric Q15 taps.
type voiceInterpolator struct {
	history [32]int16
	next    int
}

func (f *voiceInterpolator) upsample8to16(in []int16) []int16 {
	taps := [16]int64{20778, -6710, 3777, -2450, 1673, -1159, 800, -543, 359, -229, 139, -79, 41, -18, 6, -1}
	out := make([]int16, 2*len(in))
	for i, v := range in {
		f.history[f.next] = v
		mid := f.next - 16
		out[2*i] = f.history[mid&31]
		var acc int64
		for j, h := range taps {
			acc += h * (int64(f.history[(mid-j)&31]) + int64(f.history[(mid+1+j)&31]))
		}
		out[2*i+1] = saturate16(int32((acc + 16384) >> 15))
		f.next = (f.next + 1) & 31
	}
	return out
}

// Symmetric 33-tap Hamming-windowed half-band FIR, Q15, unity DC gain.
// Keep the last 32 samples across packet boundaries separately in each direction.
type voiceDecimator struct{ history [32]int16 }

func (d *voiceDecimator) downsample16to8(in []int16) []int16 {
	const center = 16430
	taps := [8]int32{10338, -3207, 1660, -938, 522, -270, 126, -62}
	x := append(d.history[:], in...)
	out := make([]int16, len(in)/2)
	for i := range out {
		m := 2*i + 16
		sum := int32(x[m]) * center
		for k, h := range taps {
			offset := 2*k + 1
			sum += h * (int32(x[m-offset]) + int32(x[m+offset]))
		}
		out[i] = saturate16((sum + 16384) >> 15)
	}
	copy(d.history[:], x[len(in):])
	return out
}
