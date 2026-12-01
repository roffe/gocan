package cansub

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"

	gocan "github.com/roffe/gocan/v2"
)

// WebSocket frame format: HDLC frames (0x7E boundaries, 0x7D byte stuffing,
// big-endian IEEE CRC32) carrying one or more serialized CAN frames:
// 6-byte timestamp, flags (FDF, RTR/BRS, ESI, TX, 4-bit DLC), a 2- or 4-byte
// big-endian ID (bit 31 set for 29-bit IDs) and the payload.
const (
	boundary = 0x7E
	escape   = 0x7D

	flagFDF       = 0x80
	flagRTR       = 0x40
	flagTX        = 0x10
	flagErrorMask = 0xE0
	flagError     = 0x20
	idExtended    = 0x80000000

	headerSize = 7 // timestamp + flags
)

var dlcToLen = [16]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 12, 16, 20, 24, 32, 48, 64}

// appendHDLC appends f, framed as one HDLC frame, to dst. The device sets
// the timestamp, so it is sent as zero.
func appendHDLC(dst []byte, f gocan.Frame) []byte {
	return appendHDLCFlags(dst, f, 0)
}

// appendHDLCFlags is appendHDLC with extra flag bits (flagTX for a transmit
// acknowledgement, as the device sends them).
func appendHDLCFlags(dst []byte, f gocan.Frame, extra byte) []byte {
	var rec [headerSize + 4 + 8]byte
	length := min(f.Length, 8)
	flags := length | extra
	if f.Remote {
		flags |= flagRTR
	}
	rec[6] = flags
	n := headerSize
	if f.Extended {
		binary.BigEndian.PutUint32(rec[n:], f.ID&0x1FFFFFFF|idExtended)
		n += 4
	} else {
		binary.BigEndian.PutUint16(rec[n:], uint16(f.ID&0x7FF))
		n += 2
	}
	if !f.Remote {
		n += copy(rec[n:], f.Data[:length])
	}
	var crc [4]byte
	binary.BigEndian.PutUint32(crc[:], crc32.ChecksumIEEE(rec[:n]))

	dst = append(dst, boundary)
	dst = appendStuffed(dst, rec[:n])
	dst = appendStuffed(dst, crc[:])
	return append(dst, boundary)
}

func appendStuffed(dst, src []byte) []byte {
	for _, b := range src {
		if b == boundary || b == escape {
			dst = append(dst, escape, b^0x20)
		} else {
			dst = append(dst, b)
		}
	}
	return dst
}

// decoder reassembles HDLC frames that may span several WebSocket messages.
type decoder struct {
	buf     []byte
	payload []byte
}

// decode feeds data to the decoder and calls deliver for every classic CAN
// frame received from the bus, and ack (if not nil) for every transmit
// acknowledgement. Frames with an invalid CRC are skipped, as are error
// frames and CAN FD frames, which a gocan.Frame cannot carry.
//
// The closing flag stays in the buffer as the next opening flag, so a stray
// or shared flag costs at most one frame; empty bodies are skipped.
func (d *decoder) decode(data []byte, deliver func(gocan.Frame), ack func()) error {
	d.buf = append(d.buf, data...)
	var err error
	for {
		start := bytes.IndexByte(d.buf, boundary)
		if start < 0 {
			d.buf = d.buf[:0] // bytes outside a frame are noise
			return err
		}
		end := bytes.IndexByte(d.buf[start+1:], boundary)
		if end < 0 {
			d.buf = append(d.buf[:0], d.buf[start:]...)
			return err
		}
		if end > 0 {
			if e := d.frame(d.buf[start+1:start+1+end], deliver, ack); e != nil {
				err = e
			}
		}
		d.buf = d.buf[start+1+end:]
	}
}

var errCRC = errors.New("cansub: frame CRC mismatch")

func (d *decoder) frame(body []byte, deliver func(gocan.Frame), ack func()) error {
	p := d.payload[:0]
	for i := 0; i < len(body); i++ {
		b := body[i]
		if b == escape {
			if i++; i == len(body) {
				return errors.New("cansub: truncated escape sequence")
			}
			b = body[i] ^ 0x20
		}
		p = append(p, b)
	}
	d.payload = p
	if len(p) < 4 {
		return errCRC
	}
	if crc32.ChecksumIEEE(p[:len(p)-4]) != binary.BigEndian.Uint32(p[len(p)-4:]) {
		return errCRC
	}
	p = p[:len(p)-4]
	for len(p) > 0 {
		n, err := record(p, deliver, ack)
		if err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

// record decodes one serialized CAN frame and returns its size.
func record(p []byte, deliver func(gocan.Frame), ack func()) (int, error) {
	if len(p) < headerSize {
		return 0, fmt.Errorf("cansub: short frame record (%d bytes)", len(p))
	}
	flags := p[6]
	if flags&flagErrorMask == flagError {
		return headerSize, nil
	}
	if len(p) < headerSize+2 {
		return 0, fmt.Errorf("cansub: short frame record (%d bytes)", len(p))
	}
	fd := flags&flagFDF != 0
	remote := !fd && flags&flagRTR != 0
	dlc := int(flags & 0x0F)
	f := gocan.Frame{Remote: remote, Extended: p[headerSize]&0x80 != 0}
	n := headerSize + 2
	if f.Extended {
		if len(p) < headerSize+4 {
			return 0, errors.New("cansub: short extended ID")
		}
		f.ID = binary.BigEndian.Uint32(p[headerSize:]) & 0x1FFFFFFF
		n = headerSize + 4
	} else {
		f.ID = uint32(binary.BigEndian.Uint16(p[headerSize:])) & 0x7FF
	}
	length := min(dlc, 8)
	switch {
	case fd:
		length = dlcToLen[dlc]
	case remote:
		length = 0
	}
	if len(p) < n+length {
		return 0, errors.New("cansub: truncated payload")
	}
	switch {
	case flags&flagTX != 0:
		if ack != nil {
			ack()
		}
	case !fd:
		f.Length = uint8(min(dlc, 8))
		copy(f.Data[:], p[n:n+length])
		deliver(f)
	}
	return n + length, nil
}

// timing is one bit-timing configuration of the device's 80 MHz CAN clock.
type timing struct {
	BRP  int `json:"brp"`
	Seg1 int `json:"seg1"`
	Seg2 int `json:"seg2"`
	SJW  int `json:"sjw"`
}

// dataTiming is the device default data phase timing (1 Mbit/s). The
// device needs one, but classic CAN frames never use it.
var dataTiming = timing{BRP: 4, Seg1: 15, Seg2: 4, SJW: 4}

// nominalTiming finds the lowest prescaler giving 8-80 time quanta per bit
// within 0.5% of rate (bit/s), with an 80% sample point.
func nominalTiming(rate float64) (timing, error) {
	const clock = 80e6
	for brp := 1; brp <= 512; brp++ {
		tq := math.Round(clock / (rate * float64(brp)))
		if tq < 8 {
			break
		}
		if tq > 80 || math.Abs(clock/(tq*float64(brp))-rate) > rate*0.005 {
			continue
		}
		seg1 := int(math.Round(tq*0.8)) - 1
		seg2 := int(tq) - 1 - seg1
		return timing{BRP: brp, Seg1: seg1, Seg2: seg2, SJW: min(seg2, 4)}, nil
	}
	return timing{}, fmt.Errorf("cansub: unsupported CAN rate %v kbit/s", rate/1000)
}
