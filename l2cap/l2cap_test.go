// SPDX-License-Identifier: BSD-3-Clause

package l2cap

import (
	"bytes"
	"testing"
	"time"

	"github.com/wieoapps/tinygo-bluetooth-classic/hci"
	"github.com/wieoapps/tinygo-bluetooth-classic/sim"
)

func TestChannel(t *testing.T) {
	air := sim.NewAir()
	pc := air.Controller(hci.Addr{1, 2, 3, 4, 5, 6})
	sc := air.Controller(hci.Addr{6, 5, 4, 3, 2, 1})
	defer pc.Close()
	defer sc.Close()
	pico, spk := hci.New(pc, hci.MemKeys{}), hci.New(sc, hci.MemKeys{})
	pm, sm := New(pico), New(spk)
	sm.MTU = 895
	spk.Discoverable = true
	for _, h := range []*hci.Host{pico, spk} {
		if err := h.Init(); err != nil {
			t.Fatal(err)
		}
	}
	// The speaker echoes what comes in.
	sm.Listen(PSMAVDTP, func(ch *Channel) {
		for {
			p, err := ch.Read(0)
			if err != nil {
				return
			}
			_ = ch.Send(p)
		}
	})
	c, err := pico.Connect(spk.Addr())
	if err != nil {
		t.Fatal(err)
	}
	l := pm.Link(c)
	ch, err := l.Open(PSMAVDTP)
	if err != nil {
		t.Fatal(err)
	}
	if ch.RemoteMTU != 895 {
		t.Fatalf("remote MTU %d", ch.RemoteMTU)
	}
	if _, err := l.Open(0x1001); err != ConnError(2) {
		t.Fatalf("unknown PSM: %v", err)
	}
	msg := bytes.Repeat([]byte("echo me "), 80) // 640 bytes
	for i := 0; i < 50; i++ {
		if err := ch.Send(msg); err != nil {
			t.Fatal(err)
		}
		p, err := ch.Read(5 * time.Second)
		if err != nil || !bytes.Equal(p, msg) {
			t.Fatalf("echo %d: %v", i, err)
		}
	}
	if err := ch.Send(make([]byte, 900)); err != ErrTooBig {
		t.Fatalf("too big: %v", err)
	}
	if err := ch.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch.Closed():
	default:
		t.Fatal("not closed")
	}
	// Channels close with the link.
	ch, err = l.Open(PSMAVDTP)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	select {
	case <-ch.Closed():
	case <-time.After(2 * time.Second):
		t.Fatal("channel stayed open without its link")
	}
}

// An MTU under BR/EDR's least (48) is refused, not taken.
func TestTinyMTU(t *testing.T) {
	air := sim.NewAir()
	pc := air.Controller(hci.Addr{1, 2, 3, 4, 5, 6})
	sc := air.Controller(hci.Addr{6, 5, 4, 3, 2, 1})
	defer pc.Close()
	defer sc.Close()
	pico, spk := hci.New(pc, hci.MemKeys{}), hci.New(sc, hci.MemKeys{})
	pm, sm := New(pico), New(spk)
	pm.MTU = 8
	spk.Discoverable = true
	for _, h := range []*hci.Host{pico, spk} {
		if err := h.Init(); err != nil {
			t.Fatal(err)
		}
	}
	got := make(chan *Channel, 1)
	sm.Listen(PSMAVDTP, func(ch *Channel) { got <- ch })
	c, err := pico.Connect(spk.Addr())
	if err != nil {
		t.Fatal(err)
	}
	if ch, err := pm.Link(c).Open(PSMAVDTP); err == nil {
		t.Fatalf("a channel with MTU 8 opened (remote MTU %d)", ch.RemoteMTU)
	}
	select {
	case ch := <-got:
		t.Fatalf("the speaker took MTU %d", ch.RemoteMTU)
	case <-time.After(200 * time.Millisecond):
	}
}

// pair is a link from a Pico to a speaker, and the speaker's mux.
func pair(t *testing.T) (*Link, *Mux) {
	t.Helper()
	air := sim.NewAir()
	pc := air.Controller(hci.Addr{1, 2, 3, 4, 5, 6})
	sc := air.Controller(hci.Addr{6, 5, 4, 3, 2, 1})
	t.Cleanup(func() { pc.Close(); sc.Close() })
	pico, spk := hci.New(pc, hci.MemKeys{}), hci.New(sc, hci.MemKeys{})
	pm, sm := New(pico), New(spk)
	spk.Discoverable = true
	for _, h := range []*hci.Host{pico, spk} {
		if err := h.Init(); err != nil {
			t.Fatal(err)
		}
	}
	c, err := pico.Connect(spk.Addr())
	if err != nil {
		t.Fatal(err)
	}
	return pm.Link(c), sm
}

// A channel nobody reads loses packets, and doesn't stop the link: its
// other channels, its signaling and its close go on.
func TestUnreadChannel(t *testing.T) {
	l, sm := pair(t)
	sm.Listen(PSMAVDTP, func(ch *Channel) {
		for i := 0; i < 3*sm.Queue; i++ {
			_ = ch.Send([]byte{byte(i)})
		}
	})
	sm.Listen(PSMSDP, func(ch *Channel) {
		for {
			p, err := ch.Read(0)
			if err != nil {
				return
			}
			_ = ch.Send(p)
		}
	})
	unread, err := l.Open(PSMAVDTP)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	echo, err := l.Open(PSMSDP)
	if err != nil {
		t.Fatal(err)
	}
	if err := echo.Send([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	if p, err := echo.Read(5 * time.Second); err != nil || string(p) != "hi" {
		t.Fatalf("echo: %q %v", p, err)
	}
	if unread.Dropped == 0 {
		t.Fatal("nothing dropped")
	}
	l.Conn().Close()
	select {
	case <-echo.Closed():
	case <-time.After(2 * time.Second):
		t.Fatal("channel stayed open without its link")
	}
}
