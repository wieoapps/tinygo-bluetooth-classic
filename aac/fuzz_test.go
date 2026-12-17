// SPDX-License-Identifier: BSD-3-Clause

package aac

import "testing"

// FuzzDecodeLATM feeds mutated elements to the decoder: it may refuse
// them, but mustn't panic, and always fills the output.
func FuzzDecodeLATM(f *testing.F) {
	for _, name := range []string{"enc44", "ff48", "ff44mono", "ff44pns"} {
		for i, el := range elements(f, name) {
			if i%4 == 1 {
				f.Add(el)
			}
		}
	}
	d := NewDecoder()
	out := make([]int16, 2*FrameSamples)
	f.Fuzz(func(t *testing.T, el []byte) {
		if n, _ := d.DecodeLATM(el, out); n != FrameSamples {
			t.Fatalf("%d samples", n)
		}
		if n, _ := d.Decode(el, out); n != FrameSamples {
			t.Fatalf("%d samples", n)
		}
	})
}
