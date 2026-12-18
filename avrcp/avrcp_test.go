// SPDX-License-Identifier: BSD-3-Clause

package avrcp

import (
	"sync"
	"testing"
	"time"

	"github.com/wieoapps/tinygo-bluetooth-classic/hci"
	"github.com/wieoapps/tinygo-bluetooth-classic/l2cap"
	"github.com/wieoapps/tinygo-bluetooth-classic/sim"
)

// A phone sets a speaker's volume many times quickly: the speaker hears
// them in order, ending with the last.
func TestSetVolumeOrder(t *testing.T) {
	air := sim.NewAir()
	pc := air.Controller(hci.Addr{1, 2, 3, 4, 5, 6})
	sc := air.Controller(hci.Addr{6, 5, 4, 3, 2, 1})
	t.Cleanup(func() { pc.Close(); sc.Close() })
	ph, sh := hci.New(pc, hci.MemKeys{}), hci.New(sc, hci.MemKeys{})
	pm := l2cap.New(ph)
	phone, spk := New(pm), New(l2cap.New(sh))
	sh.Discoverable = true
	var mu sync.Mutex
	var got []byte
	// The first volume is slow to apply, so the others come meanwhile.
	gate := make(chan struct{})
	spk.OnSetVolume = func(v byte) {
		if v == 1 {
			<-gate
		}
		mu.Lock()
		got = append(got, v)
		mu.Unlock()
	}
	for _, h := range []*hci.Host{ph, sh} {
		if err := h.Init(); err != nil {
			t.Fatal(err)
		}
	}
	c, err := ph.Connect(sh.Addr())
	if err != nil {
		t.Fatal(err)
	}
	s, err := phone.Connect(pm.Link(c))
	if err != nil {
		t.Fatal(err)
	}
	for v := byte(1); v <= 40; v++ {
		if _, err := s.SetVolume(v); err != nil {
			t.Fatal(err)
		}
	}
	close(gate)
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	for i := 1; i < len(got); i++ {
		if got[i] <= got[i-1] {
			t.Fatalf("out of order: %v", got)
		}
	}
	if len(got) == 0 || got[len(got)-1] != 40 {
		t.Fatalf("last volume: %v", got)
	}
}
