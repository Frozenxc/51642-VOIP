package media

/*
#cgo pkg-config: opencore-amrwb vo-amrwbenc
#include <opencore-amrwb/dec_if.h>
#include <vo-amrwbenc/enc_if.h>
*/
import "C"

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unsafe"
)

// AMR-WB (16 kHz) RFC 4867 frame speech bit counts per FT (0..8) and SID (9).
var amrwbSpeechBits = [16]int{
	132, // FT 0: 6.60 kbps
	177, // FT 1: 8.85 kbps
	253, // FT 2: 12.65 kbps
	285, // FT 3: 14.25 kbps
	317, // FT 4: 15.85 kbps
	365, // FT 5: 18.25 kbps
	397, // FT 6: 19.85 kbps
	461, // FT 7: 23.05 kbps
	477, // FT 8: 23.85 kbps
	40,  // FT 9: SID
}

// ParseHighestAMRWBMode parses the highest valid AMR-WB mode (0..8) from an SDP fmtp mode-set parameter.
// Defaults to 8 (23.85 kbps) when mode-set is absent or has no valid entries.
func ParseHighestAMRWBMode(fmtp string) int {
	best := -1
	for _, rawTok := range strings.Split(fmtp, ";") {
		tok := strings.TrimSpace(rawTok)
		low := strings.ToLower(tok)
		if !strings.HasPrefix(low, "mode-set=") {
			continue
		}
		val := strings.TrimSpace(tok[len("mode-set="):])
		for _, item := range strings.Split(val, ",") {
			if n, err := strconv.Atoi(strings.TrimSpace(item)); err == nil && n >= 0 && n <= 8 && n > best {
				best = n
			}
		}
	}
	if best < 0 {
		return 8
	}
	return best
}

// AMRWBCodec wraps opencore-amrwb (decoder) and vo-amrwbenc (encoder) to transcode
// 20 ms 16 kHz audio frames (320 samples) between 3GPP AMR-WB and linear PCM16.
type AMRWBCodec struct {
	mu           sync.Mutex
	dec          unsafe.Pointer
	enc          unsafe.Pointer
	encMode      C.int
	octetAligned bool
}

func NewAMRWBCodec(octetAligned bool, fmtp string) *AMRWBCodec {
	return &AMRWBCodec{
		dec:          C.D_IF_init(),
		enc:          C.E_IF_init(),
		encMode:      C.int(ParseHighestAMRWBMode(fmtp)),
		octetAligned: octetAligned,
	}
}

func (c *AMRWBCodec) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dec != nil {
		C.D_IF_exit(c.dec)
		c.dec = nil
	}
	if c.enc != nil {
		C.E_IF_exit(c.enc)
		c.enc = nil
	}
}

// DecodePCM16 decodes an RFC 4867 AMR-WB RTP payload into 320 16-bit PCM samples (16 kHz).
func (c *AMRWBCodec) DecodePCM16(rtpPayload []byte) ([]int16, error) {
	if len(rtpPayload) < 2 {
		return nil, fmt.Errorf("amrwb payload too short: %d", len(rtpPayload))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dec == nil {
		return nil, fmt.Errorf("amrwb decoder closed")
	}

	ft, bad, err := checkAMRFrame(rtpPayload, c.octetAligned, &amrwbSpeechBits)
	if err != nil {
		return nil, err
	}
	if ft == 15 {
		return make([]int16, 320), nil
	}
	var frame []byte
	if c.octetAligned {
		frame = rtpPayload[1:] // skip CMR byte; TOC + speech follows
	} else {
		frame = unpackBandwidthEfficientAMRWB(rtpPayload)
	}
	if len(frame) == 0 {
		return nil, fmt.Errorf("empty amrwb frame")
	}

	var pcm [320]int16
	C.D_IF_decode(c.dec, (*C.uchar)(unsafe.Pointer(&frame[0])), (*C.short)(unsafe.Pointer(&pcm[0])), C.int(bad))
	return pcm[:], nil
}

// EncodePCM16 encodes 320 16-bit PCM samples (16 kHz) into an RFC 4867 AMR-WB RTP payload.
func (c *AMRWBCodec) EncodePCM16(samples []int16) ([]byte, error) {
	if len(samples) != 320 {
		return nil, fmt.Errorf("amrwb expects 320 samples (20ms at 16kHz), got %d", len(samples))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.enc == nil {
		return nil, fmt.Errorf("amrwb encoder closed")
	}

	var raw [64]byte
	n := int(C.E_IF_encode(c.enc, c.encMode, (*C.short)(unsafe.Pointer(&samples[0])), (*C.uchar)(unsafe.Pointer(&raw[0])), 0))
	if n <= 0 || n > len(raw) {
		return nil, fmt.Errorf("E_IF_encode failed: %d", n)
	}

	if c.octetAligned {
		out := make([]byte, 1+n)
		out[0] = 0xF0 // CMR=15 (no mode request)
		copy(out[1:], raw[:n])
		return out, nil
	}
	return packBandwidthEfficientAMRWB(raw[:n]), nil
}

type bitReader struct {
	b   []byte
	pos int
}

func (r *bitReader) readBits(n int) uint8 {
	var v uint8
	for i := 0; i < n; i++ {
		byteIdx := r.pos / 8
		bitIdx := 7 - (r.pos % 8)
		r.pos++
		if byteIdx < len(r.b) {
			v = (v << 1) | ((r.b[byteIdx] >> bitIdx) & 1)
		} else {
			v <<= 1
		}
	}
	return v
}

type bitWriter struct {
	b   []byte
	pos int
}

func (w *bitWriter) writeBits(v uint8, n int) {
	for i := n - 1; i >= 0; i-- {
		byteIdx := w.pos / 8
		bitIdx := 7 - (w.pos % 8)
		w.pos++
		if byteIdx < len(w.b) && ((v>>i)&1) != 0 {
			w.b[byteIdx] |= 1 << bitIdx
		}
	}
}

func unpackBandwidthEfficientAMRWB(b []byte) []byte {
	br := &bitReader{b: b}
	_ = br.readBits(4) // CMR
	f := br.readBits(1)
	ft := br.readBits(4)
	q := br.readBits(1)
	_ = f
	if ft == 15 {
		return []byte{byte((ft << 3) | (q << 2))}
	}
	nbits := amrwbSpeechBits[ft&0x0F]
	nbytes := (nbits + 7) / 8
	out := make([]byte, 1+nbytes)
	out[0] = byte((ft << 3) | (q << 2))
	for i := 0; i < nbits; i++ {
		bit := br.readBits(1)
		if bit != 0 {
			out[1+i/8] |= 1 << (7 - (i % 8))
		}
	}
	return out
}

func packBandwidthEfficientAMRWB(raw []byte) []byte {
	if len(raw) == 0 {
		return nil
	}
	toc := raw[0]
	ft := (toc >> 3) & 0x0F
	q := (toc >> 2) & 0x01
	nbits := amrwbSpeechBits[ft&0x0F]
	totalBits := 4 + 1 + 4 + 1 + nbits
	out := make([]byte, (totalBits+7)/8)
	bw := &bitWriter{b: out}
	bw.writeBits(0x0F, 4) // CMR=15
	bw.writeBits(0, 1)    // F=0
	bw.writeBits(ft, 4)
	bw.writeBits(q, 1)
	for i := 0; i < nbits; i++ {
		byteIdx := 1 + i/8
		var bit byte
		if byteIdx < len(raw) {
			bit = (raw[byteIdx] >> (7 - (i % 8))) & 1
		}
		bw.writeBits(bit, 1)
	}
	return out
}
