// SPDX-License-Identifier: BSD-3-Clause

package l2cap

import "testing"

// Local CIDs wrap past 0xFFFF to cidFirst, never into the signaling and
// reserved ones below it, and skip those still in use.
func TestCIDWraps(t *testing.T) {
	l := &Link{m: &Mux{Queue: 1}, chans: map[uint16]*Channel{}, next: 0xFFFE}
	l.chans[cidFirst] = &Channel{} // still open
	var got []uint16
	for i := 0; i < 3; i++ {
		got = append(got, l.newChannel(PSMSDP).local)
	}
	want := []uint16{0xFFFE, 0xFFFF, cidFirst + 1}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("CIDs %#x, want %#x", got, want)
		}
	}
}
