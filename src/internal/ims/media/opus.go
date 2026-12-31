package media

/*
#cgo pkg-config: opus
#include <opus.h>

static void jodu_opus_init(OpusEncoder *enc) {
	opus_encoder_ctl(enc, OPUS_SET_BITRATE(40000));
	opus_encoder_ctl(enc, OPUS_SET_VBR(1));
	opus_encoder_ctl(enc, OPUS_SET_COMPLEXITY(8));
	opus_encoder_ctl(enc, OPUS_SET_SIGNAL(OPUS_SIGNAL_VOICE));
	opus_encoder_ctl(enc, OPUS_SET_MAX_BANDWIDTH(OPUS_BANDWIDTH_WIDEBAND));
	opus_encoder_ctl(enc, OPUS_SET_INBAND_FEC(1));
	opus_encoder_ctl(enc, OPUS_SET_PACKET_LOSS_PERC(5));
	opus_encoder_ctl(enc, OPUS_SET_DTX(0));
}
*/
import "C"

import (
	"fmt"
	"sync"
	"unsafe"
)

// OpusCodec wraps libopus at 16 kHz mono (320 samples per 20 ms frame) for wideband VoIP.
// Per RFC 7587, RTP uses a 48000 Hz clock (960 timestamp ticks per 20 ms) while
// libopus natively encodes/decodes 16 kHz PCM16 frames without external resampling.
type OpusCodec struct {
	mu  sync.Mutex
	enc *C.OpusEncoder
	dec *C.OpusDecoder
}

func NewOpusCodec() (*OpusCodec, error) {
	var errEnc, errDec C.int
	enc := C.opus_encoder_create(16000, 1, C.OPUS_APPLICATION_VOIP, &errEnc)
	if enc == nil || errEnc != C.OPUS_OK {
		if enc != nil {
			C.opus_encoder_destroy(enc)
		}
		return nil, fmt.Errorf("opus_encoder_create failed: %d", int(errEnc))
	}
	dec := C.opus_decoder_create(16000, 1, &errDec)
	if dec == nil || errDec != C.OPUS_OK {
		C.opus_encoder_destroy(enc)
		if dec != nil {
			C.opus_decoder_destroy(dec)
		}
		return nil, fmt.Errorf("opus_decoder_create failed: %d", int(errDec))
	}
	C.jodu_opus_init(enc)
	return &OpusCodec{enc: enc, dec: dec}, nil
}

func (c *OpusCodec) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.enc != nil {
		C.opus_encoder_destroy(c.enc)
		c.enc = nil
	}
	if c.dec != nil {
		C.opus_decoder_destroy(c.dec)
		c.dec = nil
	}
}

// Encode16k encodes 320 16 kHz PCM16 samples (20 ms) into an Opus packet.
func (c *OpusCodec) Encode16k(pcm []int16, dst []byte) ([]byte, error) {
	if len(pcm) != 320 {
		return nil, fmt.Errorf("opus expects 320 samples (20ms at 16kHz), got %d", len(pcm))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.enc == nil {
		return nil, fmt.Errorf("opus encoder closed")
	}
	n := int(C.opus_encode(c.enc, (*C.opus_int16)(unsafe.Pointer(&pcm[0])), 320, (*C.uchar)(unsafe.Pointer(&dst[0])), C.opus_int32(len(dst))))
	if n < 0 {
		return nil, fmt.Errorf("opus_encode failed: %d", n)
	}
	return dst[:n], nil
}

// Decode16k decodes an Opus packet into 16 kHz PCM16 samples (typically 320 samples for 20 ms).
func (c *OpusCodec) Decode16k(pkt []byte, dst []int16) ([]int16, error) {
	if len(pkt) == 0 {
		return nil, fmt.Errorf("empty opus packet")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dec == nil {
		return nil, fmt.Errorf("opus decoder closed")
	}
	n := int(C.opus_decode(c.dec, (*C.uchar)(unsafe.Pointer(&pkt[0])), C.opus_int32(len(pkt)), (*C.opus_int16)(unsafe.Pointer(&dst[0])), C.int(len(dst)), 0))
	if n < 0 {
		return nil, fmt.Errorf("opus_decode failed: %d", n)
	}
	return dst[:n], nil
}
