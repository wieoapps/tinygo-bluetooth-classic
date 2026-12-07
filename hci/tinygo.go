package hci

import (
	"errors"
	"time"
)

// TinyGoTransport matches tinygo.org/x/bluetooth's hci.Transport (without importing it).
// Packet transports return a whole packet per Read, given room rounded up to 4.
type TinyGoTransport interface {
	StartRead()
	EndRead()
	Buffered() int
	Read(buf []byte) (int, error)
	Write(buf []byte) (int, error)
}

// FromTinyGo adapts a tinygo.org/x/bluetooth board transport. poll is the idle wait (0: 1 ms).
func FromTinyGo(t TinyGoTransport, poll time.Duration) Transport {
	if poll <= 0 {
		poll = time.Millisecond
	}
	return &tinygoTransport{t: t, poll: poll}
}

// tinygoBuf fits the largest ACL packet twice, plus rounding.
const tinygoBuf = 2*(1+4+1021) + 8

type tinygoTransport struct {
	t          TinyGoTransport
	poll       time.Duration
	buf        [tinygoBuf]byte
	start, end int // buf[start:end] is read, not yet handed on
}

var errTinyGoPacket = errors.New("hci: a packet of an unknown type from the transport")

func (x *tinygoTransport) Send(pkt []byte) error {
	n, err := x.t.Write(pkt)
	if err == nil && n != len(pkt) {
		err = errors.New("hci: the transport took part of a packet")
	}
	return err
}

func (x *tinygoTransport) Recv(out []byte) (int, error) {
	for {
		if n, err := x.next(out); n > 0 || err != nil {
			return n, err
		}
		x.t.StartRead()
		waiting := x.t.Buffered()
		var err error
		if waiting > 0 {
			err = x.fill((waiting + 3) &^ 3)
		}
		x.t.EndRead()
		if err != nil {
			return 0, err
		}
		if waiting == 0 {
			time.Sleep(x.poll)
		}
	}
}

// fill reads n more bytes, compacting the buffer first if needed.
func (x *tinygoTransport) fill(n int) error {
	if x.end+n > len(x.buf) {
		copy(x.buf[:], x.buf[x.start:x.end])
		x.end -= x.start
		x.start = 0
		if x.end+n > len(x.buf) {
			return errors.New("hci: a packet bigger than the transport's buffer")
		}
	}
	got, err := x.t.Read(x.buf[x.end : x.end+n])
	x.end += got
	return err
}

// next returns the first whole buffered packet, type byte first (0: none yet).
func (x *tinygoTransport) next(out []byte) (int, error) {
	b := x.buf[x.start:x.end]
	n, ok := packetLen(b)
	if !ok {
		if len(b) > 0 && n < 0 {
			x.start, x.end = 0, 0 // can't tell where a packet ends: drop it all
			return 0, errTinyGoPacket
		}
		return 0, nil
	}
	if n > len(out) {
		x.start += n
		return 0, errors.New("hci: a packet bigger than the reader's buffer")
	}
	copy(out, b[:n])
	x.start += n
	if x.start == x.end {
		x.start, x.end = 0, 0
	}
	return n, nil
}

// packetLen is the length of the packet at b, if b holds all of it; -1 for an unknown type.
func packetLen(b []byte) (n int, ok bool) {
	if len(b) == 0 {
		return 0, false
	}
	switch b[0] {
	case 0x04: // event: code, length
		if len(b) < 3 {
			return 0, false
		}
		n = 3 + int(b[2])
	case 0x02: // ACL: handle (2), length (2)
		if len(b) < 5 {
			return 0, false
		}
		n = 5 + (int(b[3]) | int(b[4])<<8)
	case 0x03: // SCO: handle (2), length
		if len(b) < 4 {
			return 0, false
		}
		n = 4 + int(b[3])
	case 0x05: // ISO: handle (2), length (14 bits)
		if len(b) < 5 {
			return 0, false
		}
		n = 5 + (int(b[3])|int(b[4])<<8)&0x3FFF
	default:
		return -1, false
	}
	return n, len(b) >= n
}
