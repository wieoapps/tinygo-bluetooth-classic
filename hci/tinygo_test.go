package hci

import (
	"bytes"
	"testing"
)

// fakeTG is a tinygo.org/x/bluetooth style transport: chunked stream (UART) or whole packets (SPI/SDIO).
type fakeTG struct {
	in      []byte
	chunk   int
	packets [][]byte
	reading bool
	wrote   []byte
}

func (f *fakeTG) StartRead() { f.reading = true }
func (f *fakeTG) EndRead()   { f.reading = false }
func (f *fakeTG) Buffered() int {
	if f.packets != nil {
		if len(f.packets) == 0 {
			return 0
		}
		return len(f.packets[0])
	}
	return min(len(f.in), f.chunk)
}
func (f *fakeTG) Read(b []byte) (int, error) {
	if !f.reading {
		panic("Read outside StartRead/EndRead")
	}
	if f.packets != nil {
		n := copy(b, f.packets[0])
		f.packets = f.packets[1:]
		return n, nil
	}
	n := copy(b, f.in[:min(len(f.in), f.chunk, len(b))])
	f.in = f.in[n:]
	return n, nil
}
func (f *fakeTG) Write(b []byte) (int, error) { f.wrote = append(f.wrote, b...); return len(b), nil }

// Packets come out whole and in order however the transport splits them.
func TestFromTinyGo(t *testing.T) {
	ev := []byte{0x04, 0x0E, 0x04, 0x01, 0x03, 0x0C, 0x00}
	acl := append([]byte{0x02, 0x01, 0x20, 0x2C, 0x01}, bytes.Repeat([]byte{7}, 300)...)
	want := [][]byte{ev, acl, ev}
	for _, chunk := range []int{1, 3, 64, 1000} {
		f := &fakeTG{in: bytes.Join(want, nil), chunk: chunk}
		tr := FromTinyGo(f, 1)
		buf := make([]byte, 1100)
		for i, w := range want {
			n, err := tr.Recv(buf)
			if err != nil || !bytes.Equal(buf[:n], w) {
				t.Fatalf("chunk %d, packet %d: %v %x", chunk, i, err, buf[:min(n, 16)])
			}
		}
	}
	f := &fakeTG{packets: want}
	tr := FromTinyGo(f, 1)
	buf := make([]byte, 1100)
	for i, w := range want {
		if n, err := tr.Recv(buf); err != nil || !bytes.Equal(buf[:n], w) {
			t.Fatalf("whole packets, packet %d: %v", i, err)
		}
	}
	if err := tr.Send(ev); err != nil || !bytes.Equal(f.wrote, ev) {
		t.Fatalf("send: %v %x", err, f.wrote)
	}
}
