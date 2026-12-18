// SPDX-License-Identifier: BSD-3-Clause

package l2cap

import (
	"testing"
	"time"
)

func slotLink(rx, slots int) *Link {
	l := &Link{m: &Mux{Queue: 2}, chans: map[uint16]*Channel{}, next: cidFirst,
		rx: make(chan rxPacket, rx), slots: make([][]byte, slots), busy: make([]bool, slots)}
	for i := range l.slots {
		l.slots[i] = make([]byte, 0, 8)
	}
	return l
}

// A packet that comes while the link's queue is full is dropped before
// it takes a slot: it must not overwrite a packet still queued or read.
func TestFullQueueDropsBeforeCopying(t *testing.T) {
	l := slotLink(2, 3)
	l.data([]byte{1, 1, 1})
	l.data([]byte{2, 2, 2})
	first := (<-l.rx).b // the reader has it
	l.data([]byte{3, 3, 3})
	l.data([]byte{4, 4, 4}) // queue full: dropped
	if l.Dropped != 1 {
		t.Fatalf("dropped %d, want 1", l.Dropped)
	}
	if first[0] != 1 {
		t.Fatalf("the packet being read was overwritten: %v", first)
	}
}

// A reader that keeps up has its packets in the slots, used again and
// again: no new buffers.
func TestSlotsReused(t *testing.T) {
	l := slotLink(1, 2)
	ch := l.newChannel(PSMAVDTP)
	for i := 0; i < 10; i++ {
		l.data([]byte{3, 0, byte(ch.local), 0, byte(i), byte(i), byte(i)})
		if pk := <-l.rx; !l.packet(pk) {
			t.Fatal("not taken")
		}
		p, err := ch.Read(time.Second)
		if err != nil || p[0] != byte(i) {
			t.Fatalf("read %v %v", p, err)
		}
		if &p[0] != &l.slots[0][:5][4] && &p[0] != &l.slots[1][:5][4] {
			t.Fatalf("packet %d not in a slot", i)
		}
	}
}
