// SPDX-License-Identifier: BSD-3-Clause

package avdtp

import (
	"testing"
	"time"

	"github.com/wieoapps/tinygo-bluetooth-classic/hci"
	"github.com/wieoapps/tinygo-bluetooth-classic/l2cap"
	"github.com/wieoapps/tinygo-bluetooth-classic/sim"
)

// A Start that comes while the sink is still handing the new media
// channel to its stream waits for it instead of getting BAD_STATE.
func TestStartBeforeMediaHandedOver(t *testing.T) {
	testMediaDelay = 300 * time.Millisecond
	defer func() { testMediaDelay = 0 }()

	air := sim.NewAir()
	sc := air.Controller(hci.Addr{1, 2, 3, 4, 5, 6})
	pc := air.Controller(hci.Addr{6, 5, 4, 3, 2, 1})
	defer sc.Close()
	defer pc.Close()
	sh, ph := hci.New(sc, hci.MemKeys{}), hci.New(pc, hci.MemKeys{})
	sh.Discoverable = true
	sm, pm := l2cap.New(sh), l2cap.New(ph)
	New(sm, &Endpoint{SEID: 1, Sink: true, Caps: Caps{SBC: AllSBC}})
	srcEP := &Endpoint{SEID: 1, Caps: Caps{SBC: AllSBC}}
	src := New(pm, srcEP)
	for _, h := range []*hci.Host{sh, ph} {
		if err := h.Init(); err != nil {
			t.Fatal(err)
		}
	}
	c, err := ph.Connect(sh.Addr())
	if err != nil {
		t.Fatal(err)
	}
	s, err := src.Connect(pm.Link(c))
	if err != nil {
		t.Fatal(err)
	}
	rs, err := s.Discover()
	if err != nil || len(rs) == 0 {
		t.Fatalf("discover: %v, %d", err, len(rs))
	}
	cfg, err := Choose(AllSBC, 53)
	if err != nil {
		t.Fatal(err)
	}
	st, err := s.Configure(srcEP, rs[0].SEID, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
}
