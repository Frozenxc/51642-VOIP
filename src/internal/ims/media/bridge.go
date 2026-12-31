package media

/*
#cgo pkg-config: opencore-amrnb
#include <opencore-amrnb/interf_dec.h>
#include <opencore-amrnb/interf_enc.h>
*/
import "C"

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"jodu51642-openwrt/internal/epdg/netstack"
)

// G.711 mu-law (PT=0) & A-law (PT=8) <-> 16-bit Linear PCM (8kHz, 160 samples = 20ms)
func ulawToLinear(u byte) int16 {
	u = ^u
	sign := u & 0x80
	exponent := (u >> 4) & 0x07
	mantissa := int32(u & 0x0F)
	sample := ((mantissa << 3) + 0x84) << exponent
	sample -= 0x84
	if sign != 0 {
		return int16(-sample)
	}
	return int16(sample)
}

func linearToUlaw(pcm int16) byte {
	const bias = 0x84
	const clip = 32635
	var sign byte
	s := int(pcm)
	if s < 0 {
		s = -s
		sign = 0x80
	}
	if s > clip {
		s = clip
	}
	s += bias
	exp := byte(7)
	for expMask := 0x4000; (s&expMask) == 0 && exp > 0; expMask >>= 1 {
		exp--
	}
	mantissa := byte((s >> (exp + 3)) & 0x0F)
	return ^(sign | (exp << 4) | mantissa)
}

// AMRCodec wraps libopencore-amrnb (Ubuntu 26.04 standard package) to transcode 20ms 8kHz audio frames
// between 3GPP VoWiFi AMR-NB (RFC 4867 octet-aligned OR bandwidth-efficient) and G.711 PCMU (u-law) / 16-bit PCM!
type AMRCodec struct {
	mu           sync.Mutex
	dec          unsafe.Pointer
	enc          unsafe.Pointer
	octetAligned bool
	encMode      C.enum_Mode
}

// ParseHighestAMRMode parses the highest valid AMR-NB mode (0..7) from an SDP fmtp mode-set parameter.
// Defaults to 7 (MR122, 12.2 kbps) when mode-set is absent or has no valid entries.
func ParseHighestAMRMode(fmtp string) int {
	for _, rawTok := range strings.Split(fmtp, ";") {
		tok := strings.TrimSpace(rawTok)
		low := strings.ToLower(tok)
		if !strings.HasPrefix(low, "mode-set=") {
			continue
		}
		val := strings.TrimSpace(tok[len("mode-set="):])
		best := -1
		for _, item := range strings.Split(val, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(item))
			if err == nil && n >= 0 && n <= 7 && n > best {
				best = n
			}
		}
		if best >= 0 {
			return best
		}
	}
	return 7
}

func amrModeFromInt(mode int) C.enum_Mode {
	switch mode {
	case 0:
		return C.MR475
	case 1:
		return C.MR515
	case 2:
		return C.MR59
	case 3:
		return C.MR67
	case 4:
		return C.MR74
	case 5:
		return C.MR795
	case 6:
		return C.MR102
	default:
		return C.MR122
	}
}

func NewAMRCodec(octetAligned bool) *AMRCodec {
	return NewAMRCodecWithFmtp(octetAligned, "")
}

func NewAMRCodecWithFmtp(octetAligned bool, fmtp string) *AMRCodec {
	return &AMRCodec{
		dec:          C.Decoder_Interface_init(),
		enc:          C.Encoder_Interface_init(0), // no DTX
		octetAligned: octetAligned,
		encMode:      amrModeFromInt(ParseHighestAMRMode(fmtp)),
	}
}

func (c *AMRCodec) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dec != nil {
		C.Decoder_Interface_exit(c.dec)
		c.dec = nil
	}
	if c.enc != nil {
		C.Encoder_Interface_exit(c.enc)
		c.enc = nil
	}
}

// AMRPayloadToPCMU decodes an RFC 4867 AMR RTP payload into 160 bytes (20ms) of G.711 PCMU!
func (c *AMRCodec) AMRPayloadToPCMU(rtpPayload []byte) ([]byte, error) {
	pcm, err := c.AMRPayloadToPCM16(rtpPayload)
	if err != nil {
		return nil, err
	}
	ulaw := make([]byte, 160)
	for i := 0; i < 160; i++ {
		ulaw[i] = linearToUlaw(int16(pcm[i]))
	}
	return ulaw, nil
}

// PCMUToAMRPayload encodes 160 bytes (20ms) of G.711 PCMU into an RFC 4867 AMR-NB 12.2kbps (mode MR122=7) RTP payload!
func (c *AMRCodec) PCMUToAMRPayload(ulaw []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.enc == nil || len(ulaw) < 160 {
		return nil, fmt.Errorf("amr: expected 160-byte 20ms G.711 frame")
	}

	var pcm [160]C.short
	for i := 0; i < 160; i++ {
		pcm[i] = C.short(ulawToLinear(ulaw[i]))
	}

	var rawAMR [32]byte // MR122 produces 32 bytes (1 TOC byte + 31 speech bytes)
	n := int(C.Encoder_Interface_Encode(c.enc, c.encMode, &pcm[0], (*C.uchar)(unsafe.Pointer(&rawAMR[0])), 0))
	if n <= 1 {
		return nil, fmt.Errorf("amr: encode failed")
	}

	if c.octetAligned {
		// Prepend CMR=15 (0xF0 = no mode request) + TOC + speech
		out := make([]byte, 1+n)
		out[0] = 0xF0
		copy(out[1:], rawAMR[:n])
		return out, nil
	}
	return packBandwidthEfficientAMR(rawAMR[:n]), nil
}

// PCM16ToAMRPayload encodes 160 16-bit PCM samples (8kHz) into an RFC 4867 AMR RTP payload (used by WebRTC audio bridge).
func (c *AMRCodec) PCM16ToAMRPayload(samples []int16) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.enc == nil || len(samples) < 160 {
		return nil, fmt.Errorf("amr: expected 160 PCM samples")
	}
	var rawAMR [32]byte
	n := int(C.Encoder_Interface_Encode(c.enc, c.encMode, (*C.short)(unsafe.Pointer(&samples[0])), (*C.uchar)(unsafe.Pointer(&rawAMR[0])), 0))
	if n <= 1 {
		return nil, fmt.Errorf("amr: encode failed")
	}
	if c.octetAligned {
		out := make([]byte, 1+n)
		out[0] = 0xF0
		copy(out[1:], rawAMR[:n])
		return out, nil
	}
	return packBandwidthEfficientAMR(rawAMR[:n]), nil
}

// AMRPayloadToPCM16 decodes an RFC 4867 AMR RTP payload into 160 16-bit PCM samples (8kHz).
func (c *AMRCodec) AMRPayloadToPCM16(rtpPayload []byte) ([]int16, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dec == nil || len(rtpPayload) < 2 {
		return nil, fmt.Errorf("amr: invalid payload")
	}
	ft, bad, err := checkAMRFrame(rtpPayload, c.octetAligned, &nbBits)
	if err != nil {
		return nil, err
	}
	if ft == 15 {
		return make([]int16, 160), nil
	}
	var amrFrame []byte
	if c.octetAligned {
		amrFrame = make([]byte, 1+len(rtpPayload)-2)
		amrFrame[0] = rtpPayload[1] & 0x7C
		copy(amrFrame[1:], rtpPayload[2:])
	} else {
		amrFrame = unpackBandwidthEfficientAMR(rtpPayload)
	}
	if len(amrFrame) < 1 {
		return nil, fmt.Errorf("amr: empty unpacked frame")
	}
	out := make([]int16, 160)
	C.Decoder_Interface_Decode(c.dec, (*C.uchar)(unsafe.Pointer(&amrFrame[0])), (*C.short)(unsafe.Pointer(&out[0])), C.int(bad))
	return out, nil
}

func unpackBandwidthEfficientAMR(b []byte) []byte {
	if len(b) < 2 {
		return nil
	}
	// Bit 0..3: CMR, Bit 4: F, Bit 5..8: FT, Bit 9: Q, Bit 10..end: speech bits
	f := (b[0] >> 3) & 0x01
	ft := ((b[0] & 0x07) << 1) | ((b[1] >> 7) & 0x01)
	q := (b[1] >> 6) & 0x01
	toc := (f << 7) | (ft << 3) | (q << 2)

	speechBitCount := len(b)*8 - 10
	if speechBitCount <= 0 {
		return []byte{toc}
	}
	speechBytes := (speechBitCount + 7) / 8
	out := make([]byte, 1+speechBytes)
	out[0] = toc
	for bitIdx := 0; bitIdx < speechBitCount; bitIdx++ {
		srcBit := 10 + bitIdx
		srcByte := srcBit / 8
		srcShift := uint(7 - (srcBit % 8))
		val := (b[srcByte] >> srcShift) & 1
		dstByte := 1 + (bitIdx / 8)
		dstShift := uint(7 - (bitIdx % 8))
		out[dstByte] |= val << dstShift
	}
	return out
}

func packBandwidthEfficientAMR(raw []byte) []byte {
	// raw[0] is TOC: bit7=F, bit6..3=FT, bit2=Q
	toc := raw[0]
	f := (toc >> 7) & 1
	ft := (toc >> 3) & 0x0F
	q := (toc >> 2) & 1
	speech := raw[1:]
	totalBits := 10 + nbBits[ft]
	out := make([]byte, (totalBits+7)/8)
	// CMR = 15 (1111)
	out[0] = 0xF0 | (f << 3) | (ft >> 1)
	out[1] = ((ft & 1) << 7) | (q << 6)

	for bitIdx := 0; bitIdx < nbBits[ft] && bitIdx < len(speech)*8; bitIdx++ {
		val := (speech[bitIdx/8] >> uint(7-(bitIdx%8))) & 1
		dstBit := 10 + bitIdx
		out[dstBit/8] |= val << uint(7-(dstBit%8))
	}
	return out
}

// SDPInfo holds parsed RTP media endpoint details from an IMS or local SIP SDP body.
type SDPInfo struct {
	Addr              netip.Addr
	Port              uint16
	AMRPayload        uint8
	OctetAligned      bool
	AMRFmtp           string
	AMRWBPayload      uint8
	AMRWBOctetAligned bool
	AMRWBFmtp         string
	UseAMRWB          bool
	PCMUPayload       uint8
	OpusPayload       uint8
	OpusFmtp          string
	UseOpus           bool
	G722Payload       uint8
	UseG722           bool
	DTMFPayload       uint8 // 0 when telephone-event/8000 is not present in SDP
	DTMFFmtp          string
	DTMF16kPayload    uint8 // 0 when telephone-event/16000 is not present in SDP
	DTMF16kFmtp       string
	PTime             int
	MaxPTime          int
}

func fmtpHasOctetAlign1(fmtp string) bool {
	for _, tok := range strings.Split(fmtp, ";") {
		norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(tok)), " ", "")
		if norm == "octet-align=1" {
			return true
		}
	}
	return false
}

func fmtpHasMode(fmtp string, want int) bool {
	for _, rawTok := range strings.Split(fmtp, ";") {
		tok := strings.TrimSpace(rawTok)
		if !strings.HasPrefix(strings.ToLower(tok), "mode-set=") {
			continue
		}
		val := strings.TrimSpace(tok[len("mode-set="):])
		for _, item := range strings.Split(val, ",") {
			if n, err := strconv.Atoi(strings.TrimSpace(item)); err == nil && n == want {
				return true
			}
		}
		return false
	}
	return true
}

// ParseSDP extracts media connection IP, audio port, and negotiated AMR / PCMU / DTMF payload types from an SDP offer/answer.
func ParseSDP(sdp string) (SDPInfo, error) {
	info := SDPInfo{

		PCMUPayload: 0,
		DTMFPayload: 0,
	}
	var mediaPTs []uint8
	rtpmaps := make(map[uint8]string)
	fmtps := make(map[uint8]string)

	lines := strings.Split(strings.ReplaceAll(sdp, "\r\n", "\n"), "\n")
	for _, raw := range lines {
		l := strings.TrimSpace(raw)
		if strings.HasPrefix(l, "c=IN IP4 ") || strings.HasPrefix(l, "c=IN IP6 ") {
			ipStr := strings.TrimSpace(l[9:])
			if slash := strings.IndexByte(ipStr, '/'); slash > 0 {
				ipStr = ipStr[:slash]
			}
			if ip, err := netip.ParseAddr(ipStr); err == nil {
				info.Addr = ip
			}
		} else if strings.HasPrefix(l, "m=audio ") {
			fields := strings.Fields(l[8:])
			if len(fields) >= 1 {
				if p, err := strconv.ParseUint(fields[0], 10, 16); err == nil {
					info.Port = uint16(p)
				}
			}
			if len(fields) >= 3 {
				for _, ptStr := range fields[2:] {
					if pt, err := strconv.ParseUint(ptStr, 10, 8); err == nil {
						mediaPTs = append(mediaPTs, uint8(pt))
					}
				}
			}
		} else if strings.HasPrefix(l, "a=rtpmap:") {
			rest := l[9:]
			sp := strings.IndexAny(rest, " \t")
			if sp > 0 {
				pt, err := strconv.ParseUint(rest[:sp], 10, 8)
				if err == nil {
					rtpmaps[uint8(pt)] = strings.ToUpper(strings.TrimSpace(rest[sp+1:]))
				}
			}
		} else if strings.HasPrefix(l, "a=fmtp:") {
			rest := l[7:]
			sp := strings.IndexAny(rest, " \t")
			if sp > 0 {
				pt, err := strconv.ParseUint(rest[:sp], 10, 8)
				if err == nil {
					fmtps[uint8(pt)] = strings.TrimSpace(rest[sp+1:])
				}
			}
		} else if strings.HasPrefix(l, "a=ptime:") {
			if n, err := strconv.Atoi(strings.TrimSpace(l[8:])); err == nil && n > 0 {
				info.PTime = n
			}
		} else if strings.HasPrefix(l, "a=maxptime:") {
			if n, err := strconv.Atoi(strings.TrimSpace(l[11:])); err == nil && n > 0 {
				info.MaxPTime = n
			}
		}
	}
	if !info.Addr.IsValid() || info.Port == 0 {
		return info, fmt.Errorf("sdp: missing c= IP or m=audio port")
	}

	// Only payloads listed on the audio m-line can be selected.
	orderedPTs := mediaPTs

	// Prefer AMR-WB/16000 when offered (prioritizing mode 8 = 23.85 kbps).
	var amrWBCandidates []uint8
	for _, pt := range orderedPTs {
		if strings.HasPrefix(rtpmaps[pt], "AMR-WB/16000") {
			amrWBCandidates = append(amrWBCandidates, pt)
		}
	}
	if len(amrWBCandidates) > 0 {
		chosen := amrWBCandidates[0]
		for _, pt := range amrWBCandidates {
			if fmtpHasMode(fmtps[pt], 8) {
				chosen = pt
				break
			}
		}
		info.AMRWBPayload = chosen
		info.AMRWBFmtp = fmtps[chosen]
		info.AMRWBOctetAligned = fmtpHasOctetAlign1(info.AMRWBFmtp)
		info.UseAMRWB = true
	}

	// Prefer AMR/8000 candidates in offer order, prioritizing those without mode-set or allowing mode 7 (MR122).
	var amrCandidates []uint8
	for _, pt := range orderedPTs {
		codec := rtpmaps[pt]
		if strings.HasPrefix(codec, "AMR/8000") {
			amrCandidates = append(amrCandidates, pt)
		}
	}
	if len(amrCandidates) > 0 {
		chosen := amrCandidates[0]
		for _, pt := range amrCandidates {
			if fmtpHasMode(fmtps[pt], 7) {
				chosen = pt
				break
			}
		}
		info.AMRPayload = chosen
		info.AMRFmtp = fmtps[chosen]
		info.OctetAligned = fmtpHasOctetAlign1(info.AMRFmtp)
	}

	for _, pt := range orderedPTs {
		if strings.HasPrefix(rtpmaps[pt], "OPUS/48000") {
			info.OpusPayload = pt
			info.OpusFmtp = fmtps[pt]
			info.UseOpus = true
			break
		}
	}

	for _, pt := range orderedPTs {
		if strings.HasPrefix(rtpmaps[pt], "G722/8000") || strings.HasPrefix(rtpmaps[pt], "G722/16000") || (pt == 9 && rtpmaps[pt] == "") {
			info.G722Payload = pt
			info.UseG722 = true
			break
		}
	}

	for _, pt := range orderedPTs {
		if strings.HasPrefix(rtpmaps[pt], "PCMU/8000") || pt == 0 {
			info.PCMUPayload = pt
			break
		}
	}

	for _, pt := range orderedPTs {
		if strings.HasPrefix(rtpmaps[pt], "TELEPHONE-EVENT/16000") {
			info.DTMF16kPayload = pt
			info.DTMF16kFmtp = fmtps[pt]
			break
		}
	}
	for _, pt := range orderedPTs {
		if strings.HasPrefix(rtpmaps[pt], "TELEPHONE-EVENT/8000") {
			info.DTMFPayload = pt
			info.DTMFFmtp = fmtps[pt]
			break
		}
	}
	return info, nil
}

// BuildIMSSDP constructs a 3GPP VoWiFi compliant AMR-WB + AMR-NB SDP offer bound to the SIM's VirtualNIC IP.
func BuildIMSSDP(localIP netip.Addr, rtpPort uint16, amrPT uint8, octetAligned bool) string {
	ipVer := "IP4"
	if localIP.Is6() {
		ipVer = "IP6"
	}
	oa := 0
	if octetAligned {
		oa = 1
	}
	if amrPT == 0 {
		amrPT = 96
	}
	amrWBPT := uint8(97)
	if amrPT == amrWBPT {
		amrWBPT = 98
	}
	var b strings.Builder
	fmt.Fprintf(&b, "v=0\r\n")
	fmt.Fprintf(&b, "o=- 39001 39001 IN %s %s\r\n", ipVer, localIP.String())
	fmt.Fprintf(&b, "s=-\r\n")
	fmt.Fprintf(&b, "c=IN %s %s\r\n", ipVer, localIP.String())
	fmt.Fprintf(&b, "b=AS:64\r\n")
	fmt.Fprintf(&b, "t=0 0\r\n")
	// Offer both RFC 4867 wideband layouts before narrowband fallback.
	alt := uint8(99)
	if alt == amrPT {
		alt = 100
	}
	fmt.Fprintf(&b, "m=audio %d RTP/AVP %d %d %d 102 101\r\n", rtpPort, amrWBPT, alt, amrPT)
	for i, pt := range []uint8{amrWBPT, alt} {
		fmt.Fprintf(&b, "a=rtpmap:%d AMR-WB/16000/1\r\n", pt)
		fmt.Fprintf(&b, "a=fmtp:%d mode-change-capability=2;max-red=0;octet-align=%d\r\n", pt, oa^i)
	}
	fmt.Fprintf(&b, "a=rtpmap:%d AMR/8000/1\r\n", amrPT)
	fmt.Fprintf(&b, "a=fmtp:%d mode-change-capability=2;max-red=0;octet-align=%d\r\n", amrPT, oa)
	fmt.Fprintf(&b, "a=rtpmap:102 telephone-event/16000\r\n")
	fmt.Fprintf(&b, "a=fmtp:102 0-15\r\n")
	fmt.Fprintf(&b, "a=rtpmap:101 telephone-event/8000\r\n")
	fmt.Fprintf(&b, "a=fmtp:101 0-15\r\n")
	fmt.Fprintf(&b, "a=ptime:20\r\n")
	fmt.Fprintf(&b, "a=maxptime:20\r\n")
	fmt.Fprintf(&b, "a=sendrecv\r\n")
	// Offer 3GPP resource-reservation preconditions. Real VoWiFi UEs include
	// these for calls that break out to the CS/PSTN network; carriers such as
	// O2 UK otherwise terminate the INVITE before early media is established.
	fmt.Fprintf(&b, "a=curr:qos local sendrecv\r\n")
	fmt.Fprintf(&b, "a=curr:qos remote none\r\n")
	fmt.Fprintf(&b, "a=des:qos mandatory local sendrecv\r\n")
	fmt.Fprintf(&b, "a=des:qos optional remote sendrecv\r\n")
	return b.String()
}

// BuildIMSSDPAnswer constructs an RFC 3264 compliant AMR-WB or AMR-NB SDP answer matching the carrier's incoming INVITE offer.
func BuildIMSSDPAnswer(localIP netip.Addr, rtpPort uint16, offer SDPInfo) string {
	ipVer := "IP4"
	if localIP.Is6() {
		ipVer = "IP6"
	}
	// Both codec loops consume a single 20 ms frame per RTP packet.
	const ptime, maxptime = 20, 20

	var b strings.Builder
	fmt.Fprintf(&b, "v=0\r\n")
	fmt.Fprintf(&b, "o=- 39001 39001 IN %s %s\r\n", ipVer, localIP.String())
	fmt.Fprintf(&b, "s=-\r\n")
	fmt.Fprintf(&b, "c=IN %s %s\r\n", ipVer, localIP.String())

	if offer.UseAMRWB && offer.AMRWBPayload > 0 {
		wbPT := offer.AMRWBPayload
		oa := 0
		if offer.AMRWBOctetAligned {
			oa = 1
		}
		dtmfPT := offer.DTMF16kPayload
		dtmfRate := 16000
		dtmfFmtp := strings.TrimSpace(offer.DTMF16kFmtp)
		if dtmfPT == 0 && offer.DTMFPayload > 0 {
			dtmfPT = offer.DTMFPayload
			dtmfRate = 8000
			dtmfFmtp = strings.TrimSpace(offer.DTMFFmtp)
		}
		fmt.Fprintf(&b, "b=AS:64\r\n")
		fmt.Fprintf(&b, "t=0 0\r\n")
		if dtmfPT > 0 {
			fmt.Fprintf(&b, "m=audio %d RTP/AVP %d %d\r\n", rtpPort, wbPT, dtmfPT)
		} else {
			fmt.Fprintf(&b, "m=audio %d RTP/AVP %d\r\n", rtpPort, wbPT)
		}
		fmt.Fprintf(&b, "a=rtpmap:%d AMR-WB/16000/1\r\n", wbPT)
		if strings.TrimSpace(offer.AMRWBFmtp) != "" {
			fmt.Fprintf(&b, "a=fmtp:%d %s\r\n", wbPT, strings.TrimSpace(offer.AMRWBFmtp))
		} else {
			fmt.Fprintf(&b, "a=fmtp:%d mode-change-capability=2;max-red=0;octet-align=%d\r\n", wbPT, oa)
		}
		if dtmfPT > 0 {
			if dtmfFmtp == "" {
				dtmfFmtp = "0-15"
			}
			fmt.Fprintf(&b, "a=rtpmap:%d telephone-event/%d\r\n", dtmfPT, dtmfRate)
			fmt.Fprintf(&b, "a=fmtp:%d %s\r\n", dtmfPT, dtmfFmtp)
		}
		fmt.Fprintf(&b, "a=ptime:%d\r\n", ptime)
		fmt.Fprintf(&b, "a=maxptime:%d\r\n", maxptime)
		fmt.Fprintf(&b, "a=sendrecv\r\n")
		return b.String()
	}

	amrPT := offer.AMRPayload
	if amrPT == 0 {
		amrPT = 96
	}
	oa := 0
	if offer.OctetAligned {
		oa = 1
	}
	fmt.Fprintf(&b, "b=AS:41\r\n")
	fmt.Fprintf(&b, "t=0 0\r\n")
	if offer.DTMFPayload > 0 {
		fmt.Fprintf(&b, "m=audio %d RTP/AVP %d %d\r\n", rtpPort, amrPT, offer.DTMFPayload)
	} else {
		fmt.Fprintf(&b, "m=audio %d RTP/AVP %d\r\n", rtpPort, amrPT)
	}
	fmt.Fprintf(&b, "a=rtpmap:%d AMR/8000/1\r\n", amrPT)
	if strings.TrimSpace(offer.AMRFmtp) != "" {
		fmt.Fprintf(&b, "a=fmtp:%d %s\r\n", amrPT, strings.TrimSpace(offer.AMRFmtp))
	} else {
		fmt.Fprintf(&b, "a=fmtp:%d mode-change-capability=2;max-red=0;octet-align=%d\r\n", amrPT, oa)
	}
	if offer.DTMFPayload > 0 {
		dtmfFmtp := strings.TrimSpace(offer.DTMFFmtp)
		if dtmfFmtp == "" {
			dtmfFmtp = "0-15"
		}
		fmt.Fprintf(&b, "a=rtpmap:%d telephone-event/8000\r\n", offer.DTMFPayload)
		fmt.Fprintf(&b, "a=fmtp:%d %s\r\n", offer.DTMFPayload, dtmfFmtp)
	}
	fmt.Fprintf(&b, "a=ptime:%d\r\n", ptime)
	fmt.Fprintf(&b, "a=maxptime:%d\r\n", maxptime)
	fmt.Fprintf(&b, "a=sendrecv\r\n")
	return b.String()
}

// BuildLocalSIPSDP constructs a LAN SIP client SDP offer (Opus 16 kHz HD Voice + G.711 PCMU + RFC4733 DTMF).
func BuildLocalSIPSDP(advertiseIP string, hostRTPPort uint16) string {
	return BuildLocalSIPSDPForOffer(advertiseIP, hostRTPPort, SDPInfo{UseOpus: true, OpusPayload: 111, DTMFPayload: 101}, "sendrecv")
}

// BuildLocalSIPSDPForOffer constructs a LAN SIP SDP matching the peer's offered Opus PT (or PCMU fallback) and direction.
func BuildLocalSIPSDPForOffer(advertiseIP string, hostRTPPort uint16, offer SDPInfo, dir string) string {
	if dir == "" {
		dir = "sendrecv"
	}
	dtmfPT := offer.DTMFPayload
	if dtmfPT == 0 {
		dtmfPT = 101
	}
	var b strings.Builder
	fmt.Fprintf(&b, "v=0\r\n")
	fmt.Fprintf(&b, "o=vowifigw 20001 20001 IN IP4 %s\r\n", advertiseIP)
	fmt.Fprintf(&b, "s=VoWiFi Gateway\r\n")
	fmt.Fprintf(&b, "c=IN IP4 %s\r\n", advertiseIP)
	fmt.Fprintf(&b, "t=0 0\r\n")
	if offer.UseOpus && offer.OpusPayload > 0 {
		fmt.Fprintf(&b, "m=audio %d RTP/AVP %d 0 %d\r\n", hostRTPPort, offer.OpusPayload, dtmfPT)
		fmt.Fprintf(&b, "a=rtpmap:%d opus/48000/2\r\n", offer.OpusPayload)
		fmt.Fprintf(&b, "a=fmtp:%d minptime=10;useinbandfec=1\r\n", offer.OpusPayload)
	} else {
		fmt.Fprintf(&b, "m=audio %d RTP/AVP 0 %d\r\n", hostRTPPort, dtmfPT)
	}
	fmt.Fprintf(&b, "a=rtpmap:0 PCMU/8000\r\n")
	fmt.Fprintf(&b, "a=rtpmap:%d telephone-event/8000\r\n", dtmfPT)
	fmt.Fprintf(&b, "a=fmtp:%d 0-15\r\n", dtmfPT)
	fmt.Fprintf(&b, "a=ptime:20\r\n")
	fmt.Fprintf(&b, "a=%s\r\n", dir)
	return b.String()
}

// ParseRTPPacket validates an RTPv2 header, payload type, and returns the
// payload and SSRC for source-policy checks. Only the explicitly allowed
// payload types are accepted.
func ParseRTPPacket(pkt []byte, allowedPTs ...uint8) (pt byte, payload []byte, ssrc uint32, ok bool) {
	if len(pkt) < 12 || pkt[0]>>6 != 2 {
		return 0, nil, 0, false
	}
	headerLen := 12 + 4*int(pkt[0]&0x0F)
	if len(pkt) <= headerLen {
		return 0, nil, 0, false
	}
	pt = pkt[1] & 0x7F
	allowed := false
	for _, candidate := range allowedPTs {
		if candidate == pt {
			allowed = true
			break
		}
	}
	if !allowed {
		return 0, nil, 0, false
	}
	ssrc = binary.BigEndian.Uint32(pkt[8:12])
	// RTP extension length is in 32-bit words following its four-byte header.
	if pkt[0]&0x10 != 0 {
		if len(pkt)-headerLen < 4 {
			return 0, nil, 0, false
		}
		headerLen += 4 + 4*int(binary.BigEndian.Uint16(pkt[headerLen+2:headerLen+4]))
	}
	end := len(pkt)
	if pkt[0]&0x20 != 0 {
		pad := int(pkt[end-1])
		if pad == 0 {
			return 0, nil, 0, false
		}
		end -= pad
	}
	if headerLen >= end {
		return 0, nil, 0, false
	}
	return pt, pkt[headerLen:end], ssrc, true
}

// RTPBridge bridges two-way real-time voice RTP between a SIM's inner VirtualNIC UDP socket
// (IMS AMR-WB 16 kHz or AMR-NB 8 kHz) and a host LAN UDP socket (Opus 16 kHz or G.711 PCMU 8 kHz).
type RTPBridge struct {
	imsConn    net.PacketConn
	imsTarget  *net.UDPAddr
	lanConn    *net.UDPConn
	codec      *AMRCodec
	wbCodec    *AMRWBCodec
	opus       *OpusCodec
	useAMRWB   bool
	useOpus    bool
	imsAMRPT   uint8
	imsDTMFPT  uint8
	lanAudioPT uint8
	lanDTMFPT  uint8
	logger     *slog.Logger

	targetMu        sync.RWMutex
	lanTarget       *net.UDPAddr
	lanAllowedIPs   map[netip.Addr]struct{}
	lanSourceLocked bool
	lanSourceIP     netip.Addr
	lanSSRC         uint32

	imsSSRCLocked bool
	imsSSRC       uint32

	imsRxPkts atomic.Uint64
	imsTxPkts atomic.Uint64
	lanRxPkts atomic.Uint64
	lanTxPkts atomic.Uint64
	codecErrs atomic.Uint64
	held      atomic.Bool
	unholdIMS atomic.Bool
	unholdLAN atomic.Bool
	stopOnce  sync.Once
	stopCh    chan struct{}
}

// SetHeld pauses or resumes media forwarding for SIP Hold/Unhold re-INVITEs.
func (b *RTPBridge) SetHeld(h bool) {
	if b == nil {
		return
	}
	wasHeld := b.held.Swap(h)
	if wasHeld && !h {
		b.unholdIMS.Store(true)
		b.unholdLAN.Store(true)
	}
}

// UseOpus reports whether the LAN leg negotiated Opus wideband audio.
func (b *RTPBridge) UseOpus() bool {
	return b != nil && b.useOpus
}

// LANPayload returns the negotiated LAN audio payload type (Opus PT or 0 for PCMU).
func (b *RTPBridge) LANPayload() uint8 {
	if b == nil {
		return 0
	}
	return b.lanAudioPT
}

// LANDTMFPayload returns the negotiated LAN telephone-event payload type.
func (b *RTPBridge) LANDTMFPayload() uint8 {
	if b == nil {
		return 101
	}
	return b.lanDTMFPT
}

// LANPort returns the local UDP port bound for LAN RTP.
func (b *RTPBridge) LANPort() uint16 {
	if b == nil || b.lanConn == nil {
		return 0
	}
	if ua, ok := b.lanConn.LocalAddr().(*net.UDPAddr); ok {
		return uint16(ua.Port)
	}
	return 0
}

func StartRTPBridge(
	vnic *netstack.VirtualNIC,
	imsLocalPort uint16,
	imsRemote SDPInfo,
	lanConn *net.UDPConn,
	lanRemote SDPInfo,
	lanPeerIP netip.Addr,
	logger *slog.Logger,
) (*RTPBridge, error) {
	if logger == nil {
		logger = slog.Default()
	}
	imsUDP, err := vnic.ListenUDP(imsLocalPort, imsRemote.Addr.Is6())
	if err != nil {
		return nil, fmt.Errorf("media: bind inner VirtualNIC RTP port %d: %w", imsLocalPort, err)
	}
	if !imsRemote.Addr.IsValid() {
		_ = imsUDP.Close()
		return nil, fmt.Errorf("media: invalid IMS RTP address")
	}

	allowedLANIPs := make(map[netip.Addr]struct{}, 2)
	if lanRemote.Addr.IsValid() && !lanRemote.Addr.IsUnspecified() {
		allowedLANIPs[lanRemote.Addr.Unmap()] = struct{}{}
	}
	if lanPeerIP.IsValid() && !lanPeerIP.IsUnspecified() {
		allowedLANIPs[lanPeerIP.Unmap()] = struct{}{}
	}
	if len(allowedLANIPs) == 0 {
		_ = imsUDP.Close()
		return nil, fmt.Errorf("media: no allowed LAN RTP source address")
	}
	var initialLANTarget *net.UDPAddr
	if lanRemote.Addr.IsValid() {
		initialLANTarget = &net.UDPAddr{IP: net.IP(lanRemote.Addr.AsSlice()), Port: int(lanRemote.Port)}
	}

	lanDTMFPT := lanRemote.DTMFPayload
	if lanDTMFPT == 0 {
		lanDTMFPT = 101
	}
	imsAudioPT := imsRemote.AMRPayload
	imsDTMFPT := imsRemote.DTMFPayload
	var codecNB *AMRCodec
	var codecWB *AMRWBCodec
	if imsRemote.UseAMRWB && imsRemote.AMRWBPayload > 0 {
		imsAudioPT = imsRemote.AMRWBPayload
		if imsRemote.DTMF16kPayload > 0 {
			imsDTMFPT = imsRemote.DTMF16kPayload
		}
		codecWB = NewAMRWBCodec(imsRemote.AMRWBOctetAligned, imsRemote.AMRWBFmtp)
	} else {
		codecNB = NewAMRCodecWithFmtp(imsRemote.OctetAligned, imsRemote.AMRFmtp)
	}
	var opusCodec *OpusCodec
	lanAudioPT := uint8(0)
	useOpus := lanRemote.UseOpus && lanRemote.OpusPayload > 0
	if useOpus {
		var oerr error
		opusCodec, oerr = NewOpusCodec()
		if oerr != nil {
			logger.Warn("Opus init failed, falling back to PCMU", slog.String("err", oerr.Error()))
			useOpus = false
		} else {
			lanAudioPT = lanRemote.OpusPayload
		}
	}
	b := &RTPBridge{
		imsConn:       imsUDP,
		imsTarget:     &net.UDPAddr{IP: net.IP(imsRemote.Addr.AsSlice()), Port: int(imsRemote.Port)},
		lanConn:       lanConn,
		lanTarget:     initialLANTarget,
		codec:         codecNB,
		wbCodec:       codecWB,
		opus:          opusCodec,
		useAMRWB:      imsRemote.UseAMRWB && imsRemote.AMRWBPayload > 0,
		useOpus:       useOpus,
		imsAMRPT:      imsAudioPT,
		imsDTMFPT:     imsDTMFPT,
		lanAudioPT:    lanAudioPT,
		lanDTMFPT:     lanDTMFPT,
		lanAllowedIPs: allowedLANIPs,
		logger:        logger,
		stopCh:        make(chan struct{}),
	}
	fmt.Printf("RTP negotiation IMS codec=%s (pt=%d dtmf=%d) LAN codec=%s (pt=%d dtmf=%d)\n",
		map[bool]string{true: "AMR-WB/16k", false: "AMR-NB/8k"}[b.useAMRWB], imsAudioPT, imsDTMFPT,
		map[bool]string{true: "Opus/16k", false: "PCMU/8k"}[b.useOpus], lanAudioPT, lanDTMFPT)
	b.logger.Debug("RTP media bridge started",
		slog.Int("ims_local_port", int(imsLocalPort)),
		slog.String("ims_remote", b.imsTarget.String()),
		slog.Int("amr_pt", int(imsRemote.AMRPayload)),
		slog.Int("ims_dtmf_pt", int(imsRemote.DTMFPayload)),
		slog.Int("lan_dtmf_pt", int(lanDTMFPT)),
		slog.Bool("octet_aligned", imsRemote.OctetAligned),
		slog.String("lan_local", lanConn.LocalAddr().String()),
		slog.String("lan_remote", fmt.Sprint(b.lanTarget)),
	)
	if rawConn, rerr := lanConn.SyscallConn(); rerr == nil {
		_ = rawConn.Control(func(fd uintptr) {
			// DSCP EF (46 << 2 = 0xB8) for low-latency VoIP WMM/Tailscale queuing.
			_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_TOS, 0xB8)
		})
	}
	go b.imsToLANLoop()
	go b.lanToIMSLoop()
	return b, nil
}

// rtpTimestampMapper keeps outgoing RTP timestamps RFC 4733 compliant:
// audio packets advance by 160 (20 ms at 8 kHz), while all packets belonging
// to the same telephone-event share a single timestamp even if audio is
// interleaved between them.
type rtpTimestampMapper struct {
	step         uint32
	nextAudioTS  uint32
	hasDTMF      bool
	lastDTMFInTS uint32
	dtmfOutTS    uint32
}

func (m *rtpTimestampMapper) next(isDTMF bool, marker bool, inTS uint32) uint32 {
	step := m.step
	if step == 0 {
		step = 160
	}
	if isDTMF {
		if !m.hasDTMF || marker || inTS != m.lastDTMFInTS {
			m.hasDTMF = true
			m.lastDTMFInTS = inTS
			m.dtmfOutTS = m.nextAudioTS
		}
		return m.dtmfOutTS
	}
	out := m.nextAudioTS
	m.nextAudioTS += step
	return out
}

func (b *RTPBridge) imsToLANLoop() {
	buf := make([]byte, 2048)
	var rtpBuf [512]byte
	var opusBuf [256]byte
	var ulawBuf [160]byte
	var filter voiceDecimator
	var interp voiceInterpolator
	var clock audioClock
	var seq uint16 = 1
	lanStep := uint32(160)
	if b.useOpus {
		lanStep = 960 // RFC 7587 Opus RTP clock is 48000 Hz (20ms = 960 ticks)
	}
	tsMap := rtpTimestampMapper{step: lanStep, nextAudioTS: lanStep}
	const ssrc uint32 = 0x564F5749

	for {
		n, src, err := b.imsConn.ReadFrom(buf)
		if err != nil {
			return
		}
		pt, payload, ok := b.acceptIMSPacket(src, buf[:n])
		if !ok {
			continue
		}
		if b.imsRxPkts.Add(1) == 1 {
			b.logger.Debug("RTP bridge received first downlink IMS RTP packet",
				slog.Int("pt", int(pt)),
				slog.Int("bytes", n),
				slog.String("src", fmt.Sprint(src)),
			)
		}
		if b.held.Load() {
			continue
		}

		isDTMF := b.imsDTMFPT > 0 && pt == b.imsDTMFPT
		frames := [][]byte{payload}
		inputStep := uint32(160)
		if b.useAMRWB {
			inputStep = 320
		}
		if !isDTMF {
			aligned := false
			if b.useAMRWB {
				aligned = b.wbCodec.octetAligned
			} else {
				aligned = b.codec.octetAligned
			}
			frames, err = splitAMR(payload, aligned, b.useAMRWB)
			if err != nil {
				b.codecErrs.Add(1)
				continue
			}
		}
		for i, payload := range frames {
			inTS := binary.BigEndian.Uint32(buf[4:8]) + uint32(i)*inputStep
			inMarker := i == 0 && buf[1]&128 != 0
			var outTS uint32
			if isDTMF {
				outTS = tsMap.next(true, inMarker, inTS)
			} else {
				var fresh bool
				outTS, fresh = clock.mapFrame(inTS, inputStep, lanStep)
				if !fresh {
					continue
				}
				tsMap.nextAudioTS = outTS + lanStep
			}
			var outPayload []byte
			outPT := b.lanAudioPT
			if isDTMF {
				// Pass through RFC 4733 DTMF telephone-event mapped to LAN PT!
				outPT = b.lanDTMFPT
				outPayload = payload
			} else if b.useAMRWB {
				pcm16, derr := b.wbCodec.DecodePCM16(payload)
				if derr != nil {
					if b.codecErrs.Add(1) == 1 {
						b.logger.Warn("RTP bridge AMR-WB decode error",
							slog.Int("pt", int(pt)),
							slog.Int("bytes", len(payload)),
							slog.String("err", derr.Error()),
						)
					}
					continue
				}
				if b.useOpus {
					enc, oerr := b.opus.Encode16k(pcm16, opusBuf[:])
					if oerr != nil {
						b.codecErrs.Add(1)
						continue
					}
					outPayload = enc
				} else {
					pcm8 := filter.downsample16to8(pcm16)
					for i, s := range pcm8 {
						ulawBuf[i] = linearToUlaw(s)
					}
					outPayload = ulawBuf[:len(pcm8)]
				}
			} else if b.useOpus {
				pcm8, derr := b.codec.AMRPayloadToPCM16(payload)
				if derr != nil {
					if b.codecErrs.Add(1) == 1 {
						b.logger.Warn("RTP bridge AMR decode error",
							slog.Int("pt", int(pt)),
							slog.Int("bytes", len(payload)),
							slog.String("err", derr.Error()),
						)
					}
					continue
				}
				enc, oerr := b.opus.Encode16k(interp.upsample8to16(pcm8), opusBuf[:])
				if oerr != nil {
					b.codecErrs.Add(1)
					continue
				}
				outPayload = enc
			} else {
				ulaw, derr := b.codec.AMRPayloadToPCMU(payload)
				if derr != nil {
					if b.codecErrs.Add(1) == 1 {
						b.logger.Warn("RTP bridge AMR decode error",
							slog.Int("pt", int(pt)),
							slog.Int("bytes", len(payload)),
							slog.String("err", derr.Error()),
						)
					}
					continue
				}
				outPayload = ulaw
			}

			if 12+len(outPayload) > len(rtpBuf) {
				continue
			}
			rtp := rtpBuf[:12+len(outPayload)]
			rtp[0] = 0x80
			rtp[1] = outPT
			if inMarker {
				rtp[1] |= 128
			}
			binary.BigEndian.PutUint16(rtp[2:4], seq)
			binary.BigEndian.PutUint32(rtp[4:8], outTS)
			binary.BigEndian.PutUint32(rtp[8:12], ssrc)
			copy(rtp[12:], outPayload)
			seq++

			target := b.currentLANTarget()
			if target == nil {
				continue
			}
			if _, err := b.lanConn.WriteToUDP(rtp, target); err == nil {
				b.lanTxPkts.Add(1)
			}
		}
	}
}

func (b *RTPBridge) lanToIMSLoop() {
	buf := make([]byte, 2048)
	var rtpBuf [512]byte
	var pending speechBuffer
	var pcm16Buf [1920]int16
	var pcm8Buf [960]int16
	var filter voiceDecimator
	var interp voiceInterpolator
	var clock audioClock
	var seq uint16 = 1
	imsStep := uint32(160)
	if b.useAMRWB {
		imsStep = 320
	}
	tsMap := rtpTimestampMapper{step: imsStep, nextAudioTS: imsStep}
	const ssrc uint32 = 0x494D5332

	for {
		n, raddr, err := b.lanConn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		pt, payload, ok := b.acceptLANPacket(raddr, buf[:n])
		if !ok {
			continue
		}
		if b.lanRxPkts.Add(1) == 1 {
			b.logger.Debug("RTP bridge received first uplink LAN RTP packet",
				slog.Int("pt", int(pt)),
				slog.Int("bytes", n),
				slog.String("src", fmt.Sprint(raddr)),
			)
		}
		if b.held.Load() {
			continue
		}

		inMarker := buf[1]&128 != 0
		inTS := binary.BigEndian.Uint32(buf[4:8])
		isDTMF := b.lanDTMFPT > 0 && pt == b.lanDTMFPT
		send := func(outPT byte, outPayload []byte, outTS uint32, inMarker bool) {
			if 12+len(outPayload) > len(rtpBuf) {
				return
			}
			rtp := rtpBuf[:12+len(outPayload)]
			rtp[0] = 0x80
			rtp[1] = outPT
			if inMarker {
				rtp[1] |= 128
			}
			binary.BigEndian.PutUint16(rtp[2:4], seq)
			binary.BigEndian.PutUint32(rtp[4:8], outTS)
			binary.BigEndian.PutUint32(rtp[8:12], ssrc)
			copy(rtp[12:], outPayload)
			seq++

			if _, err := b.imsConn.WriteTo(rtp, b.imsTarget); err == nil {
				b.imsTxPkts.Add(1)
			}
		}
		if isDTMF {
			if b.imsDTMFPT != 0 {
				send(b.imsDTMFPT, payload, tsMap.next(true, inMarker, inTS), inMarker)
			}
			continue
		}
		var pcm []int16
		step := uint32(160)
		opus := pt == b.lanAudioPT && b.useOpus
		if opus {
			step = 960
			pcm, err = b.opus.Decode16k(payload, pcm16Buf[:])
			if err != nil {
				b.codecErrs.Add(1)
				continue
			}
		} else {
			if len(payload) > len(pcm8Buf) {
				b.codecErrs.Add(1)
				continue
			}
			for i, v := range payload {
				pcm8Buf[i] = ulawToLinear(v)
			}
			if b.useAMRWB {
				pcm = interp.upsample8to16(pcm8Buf[:len(payload)])
			} else {
				// Keep PCMU to AMR-NB at its native rate in the shared frame buffer.
				pcm = pcm16Buf[:2*len(payload)]
				for i, v := range pcm8Buf[:len(payload)] {
					pcm[2*i], pcm[2*i+1] = v, v
				}
			}
		}
		pending.push(pcm, inTS, step, inMarker, func(samples []int16, ts uint32, mark bool) {
			outTS, fresh := clock.mapFrame(ts, step, imsStep)
			if !fresh {
				return
			}
			tsMap.nextAudioTS = outTS + imsStep
			var amr []byte
			if b.useAMRWB {
				amr, err = b.wbCodec.EncodePCM16(samples)
			} else {
				var narrow [160]int16
				if opus {
					copy(narrow[:], filter.downsample16to8(samples))
				} else {
					for i := range narrow {
						narrow[i] = samples[2*i]
					}
				}
				amr, err = b.codec.PCM16ToAMRPayload(narrow[:])
			}
			if err != nil {
				b.codecErrs.Add(1)
				return
			}
			send(b.imsAMRPT, amr, outTS, mark)
		})
	}
}

func (b *RTPBridge) currentLANTarget() *net.UDPAddr {
	b.targetMu.RLock()
	defer b.targetMu.RUnlock()
	return b.lanTarget
}

func (b *RTPBridge) acceptIMSPacket(src net.Addr, pkt []byte) (pt byte, payload []byte, ok bool) {
	if !RTPPeerAllowed(src, b.imsTarget) {
		return 0, nil, false
	}
	allowed := []uint8{b.imsAMRPT}
	if b.imsDTMFPT > 0 {
		allowed = append(allowed, b.imsDTMFPT)
	}
	pt, payload, ssrc, ok := ParseRTPPacket(pkt, allowed...)
	if !ok {
		return 0, nil, false
	}
	if b.unholdIMS.Swap(false) {
		b.imsSSRCLocked = false
	}
	if !b.imsSSRCLocked {
		b.imsSSRC = ssrc
		b.imsSSRCLocked = true
	} else if b.imsSSRC != ssrc {
		return 0, nil, false
	}
	return pt, payload, true
}

func udpAddrFromNetAddr(addr net.Addr) (*net.UDPAddr, bool) {
	if addr == nil {
		return nil, false
	}
	if udpAddr, ok := addr.(*net.UDPAddr); ok && udpAddr != nil {
		return udpAddr, true
	}
	host, portStr, err := net.SplitHostPort(addr.String())
	if err != nil {
		return nil, false
	}
	ip := net.ParseIP(host)
	port, err := strconv.Atoi(portStr)
	if ip == nil || err != nil {
		return nil, false
	}
	return &net.UDPAddr{IP: ip, Port: port}, true
}

// RTPPeerAllowed reports whether src exactly matches the expected media peer
// IP address and UDP port.
func RTPPeerAllowed(src net.Addr, target *net.UDPAddr) bool {
	if target == nil {
		return false
	}
	srcUDP, ok := udpAddrFromNetAddr(src)
	if !ok {
		return false
	}
	return srcUDP.IP.Equal(target.IP) && srcUDP.Port == target.Port
}

func (b *RTPBridge) acceptLANPacket(raddr *net.UDPAddr, pkt []byte) (pt byte, payload []byte, ok bool) {
	if raddr == nil {
		return 0, nil, false
	}
	allowed := []uint8{0} // PCMU
	if b.useOpus && b.lanAudioPT != 0 {
		allowed = append(allowed, b.lanAudioPT)
	}
	if b.lanDTMFPT > 0 {
		allowed = append(allowed, b.lanDTMFPT)
	}
	pt, payload, ssrc, ok := ParseRTPPacket(pkt, allowed...)
	if !ok {
		return 0, nil, false
	}
	srcIP, ok := netip.AddrFromSlice(raddr.IP)
	if !ok {
		return 0, nil, false
	}
	srcIP = srcIP.Unmap()
	newTarget := &net.UDPAddr{IP: append(net.IP(nil), raddr.IP...), Port: raddr.Port}

	b.targetMu.Lock()
	if b.unholdLAN.Swap(false) && b.lanSourceLocked && srcIP == b.lanSourceIP {
		b.lanSSRC = ssrc
	}
	if b.lanSourceLocked {
		if srcIP != b.lanSourceIP || ssrc != b.lanSSRC {
			b.targetMu.Unlock()
			return 0, nil, false
		}
	} else {
		if _, allowed := b.lanAllowedIPs[srcIP]; !allowed {
			b.targetMu.Unlock()
			return 0, nil, false
		}
		b.lanSourceLocked = true
		b.lanSourceIP = srcIP
		b.lanSSRC = ssrc
	}
	oldTarget := fmt.Sprint(b.lanTarget)
	if b.lanTarget == nil || b.lanTarget.String() != newTarget.String() {
		b.lanTarget = newTarget
	}
	b.targetMu.Unlock()

	if oldTarget != newTarget.String() {
		b.logger.Debug("RTP bridge learned new LAN RTP source address",
			slog.String("old_target", oldTarget),
			slog.String("new_target", newTarget.String()),
		)
	}
	return pt, payload, true
}

func (b *RTPBridge) Close() {
	b.stopOnce.Do(func() {
		close(b.stopCh)
		_ = b.imsConn.Close()
		_ = b.lanConn.Close()
		if b.codec != nil {
			b.codec.Close()
		}
		if b.wbCodec != nil {
			b.wbCodec.Close()
		}
		if b.opus != nil {
			b.opus.Close()
		}
		if b.logger != nil {
			b.logger.Debug("RTP media bridge closed",
				slog.Uint64("ims_rx_pkts", b.imsRxPkts.Load()),
				slog.Uint64("ims_tx_pkts", b.imsTxPkts.Load()),
				slog.Uint64("lan_rx_pkts", b.lanRxPkts.Load()),
				slog.Uint64("lan_tx_pkts", b.lanTxPkts.Load()),
				slog.Uint64("codec_errs", b.codecErrs.Load()),
			)
		}
	})
}
