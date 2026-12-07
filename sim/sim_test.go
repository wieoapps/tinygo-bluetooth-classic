// SPDX-License-Identifier: BSD-3-Clause

package sim

import (
	"bytes"
	"testing"
	"time"

	"github.com/wieoapps/tinygo-bluetooth-classic/hci"
)

var (
	picoAddr    = hci.Addr{0x01, 0x00, 0x00, 0x43, 0xCC, 0x28}
	speakerAddr = hci.Addr{0x66, 0x55, 0x44, 0x33, 0x22, 0x11}
)

// pair makes a source host and a speaker host on one air.
func pair(t *testing.T) (*Air, *hci.Host, *hci.Host, *Controller, hci.MemKeys) {
	t.Helper()
	air := NewAir()
	pc := air.Controller(picoAddr)
	sc := air.Controller(speakerAddr)
	pico := hci.New(pc, hci.MemKeys{})
	spkKeys := hci.MemKeys{}
	spk := hci.New(sc, spkKeys)
	spk.Name = "Portable speaker"
	spk.Class = 0x240414 // loudspeaker
	spk.Discoverable = true
	if err := pico.Init(); err != nil {
		t.Fatal(err)
	}
	if err := spk.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close(); sc.Close() })
	return air, pico, spk, pc, spkKeys
}

func TestFindConnectPair(t *testing.T) {
	_, pico, spk, pc, spkKeys := pair(t)
	if pico.Addr() != picoAddr {
		t.Fatalf("addr %s", pico.Addr())
	}
	got := make(chan []byte, 32)
	spk.OnConnect = func(c *hci.Conn) {
		c.Data = func(p []byte) { got <- append([]byte(nil), p...) }
	}
	ds, err := pico.Inquiry(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 || ds[0].Addr != speakerAddr || ds[0].Name != "Portable speaker" || !ds[0].Audio() {
		t.Fatalf("found %+v", ds)
	}
	c, err := pico.Connect(speakerAddr)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Secure(); err != nil {
		t.Fatal("pairing:", err)
	}

	// An L2CAP packet longer than an ACL packet arrives whole.
	pdu := make([]byte, 4+3000)
	pdu[0], pdu[1] = 3000&0xFF, 3000>>8
	pdu[2] = 0x40
	for i := 4; i < len(pdu); i++ {
		pdu[i] = byte(i)
	}
	for i := 0; i < 20; i++ {
		if err := c.Send(pdu); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 20; i++ {
		select {
		case p := <-got:
			if !bytes.Equal(p, pdu) {
				t.Fatalf("packet %d differs (%d bytes)", i, len(p))
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("packet %d didn't come", i)
		}
	}
	if pc.Overrun != 0 {
		t.Fatalf("%d ACL packets sent without a free buffer", pc.Overrun)
	}

	// Again with the key, then with a speaker that forgot it.
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	for _, forget := range []bool{false, true} {
		if forget {
			clear(spkKeys)
		}
		c, err = pico.Connect(speakerAddr)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Secure(); err != nil {
			t.Fatalf("again (speaker forgot: %v): %v", forget, err)
		}
		c.Close()
	}
}

func TestNoSpeaker(t *testing.T) {
	_, pico, _, _, _ := pair(t)
	_, err := pico.Connect(hci.Addr{9, 9, 9, 9, 9, 9})
	if err != hci.Status(0x04) {
		t.Fatalf("got %v, want page timeout", err)
	}
}

// Admit turns a device away and OnTurnedAway is told.
func TestAdmitTurnsAway(t *testing.T) {
	air, pico, spk, _, _ := pair(t)
	other := hci.Addr{0x66, 0x55, 0x44, 0x33, 0x22, 0x12}
	away := make(chan hci.Addr, 4)
	pico.Admit = func(a hci.Addr) bool { return a == speakerAddr }
	pico.OnTurnedAway = func(a hci.Addr) { away <- a }
	oc := air.Controller(other)
	t.Cleanup(func() { oc.Close() })
	oh := hci.New(oc, hci.MemKeys{})
	if err := oh.Init(); err != nil {
		t.Fatal(err)
	}
	if _, err := oh.Connect(picoAddr); err != hci.Status(0x0F) {
		t.Fatalf("turned-away device: %v, want rejected (0x0F)", err)
	}
	select {
	case a := <-away:
		if a != other {
			t.Fatalf("OnTurnedAway told %s", a)
		}
	case <-time.After(time.Second):
		t.Fatal("OnTurnedAway not told")
	}
	if pico.Connected(other) {
		t.Fatal("a link to the turned-away device is up")
	}
	if _, err := spk.Connect(picoAddr); err != nil {
		t.Fatalf("the admitted device couldn't connect: %v", err)
	}
}

// Crossing pages give one link; the loser's retry finds it.
func TestBothPageAtOnce(t *testing.T) {
	for i := 0; i < 10; i++ {
		_, pico, spk, pc, _ := pair(t)
		errs := make(chan error, 2)
		go func() { _, err := pico.Connect(speakerAddr); errs <- err }()
		go func() { _, err := spk.Connect(picoAddr); errs <- err }()
		<-errs
		<-errs
		pc.mu.Lock()
		n := len(pc.links)
		pc.mu.Unlock()
		if n != 1 {
			t.Fatalf("run %d: %d links between the two, want 1", i, n)
		}
		if _, err := pico.Connect(speakerAddr); err != nil {
			t.Fatalf("run %d: connecting again: %v", i, err)
		}
	}
}
