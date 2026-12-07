// SPDX-License-Identifier: BSD-3-Clause

package hci

import (
	"io"
	"sync"
	"time"
)

// Snoop wraps a transport and logs every packet to w in btsnoop format (Wireshark).
func Snoop(t Transport, w io.Writer) Transport {
	s := &snoop{t: t, w: w}
	// Magic, version 1, datalink 1002 (H4).
	s.write([]byte{'b', 't', 's', 'n', 'o', 'o', 'p', 0, 0, 0, 0, 1, 0, 0, 0x03, 0xEA})
	return s
}

type snoop struct {
	t   Transport
	w   io.Writer
	mu  sync.Mutex
	hdr [24]byte
}

func (s *snoop) Send(pkt []byte) error {
	s.record(pkt, false)
	return s.t.Send(pkt)
}

func (s *snoop) Recv(buf []byte) (int, error) {
	n, err := s.t.Recv(buf)
	if err == nil {
		s.record(buf[:n], true)
	}
	return n, err
}

func (s *snoop) write(b []byte) { _, _ = s.w.Write(b) }

func (s *snoop) record(pkt []byte, in bool) {
	if len(pkt) == 0 {
		return
	}
	var flags uint32
	if in {
		flags |= 1
	}
	if pkt[0] == PktCommand || pkt[0] == PktEvent {
		flags |= 2
	}
	// Microseconds since year 0.
	us := uint64(time.Now().UnixMicro()) + 0x00DCDDB30F2F8000
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hdr[:]
	be32(h[0:], uint32(len(pkt)))
	be32(h[4:], uint32(len(pkt)))
	be32(h[8:], flags)
	be32(h[12:], 0)
	be32(h[16:], uint32(us>>32))
	be32(h[20:], uint32(us))
	s.write(h)
	s.write(pkt)
}

func be32(b []byte, v uint32) { b[0], b[1], b[2], b[3] = byte(v>>24), byte(v>>16), byte(v>>8), byte(v) }
