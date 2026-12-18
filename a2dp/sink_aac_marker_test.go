// SPDX-License-Identifier: BSD-3-Clause

package a2dp_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/wieoapps/tinygo-bluetooth-classic/avdtp"
)

// iPhones send AAC with no RTP marker bit: a frame ends where the next
// one's timestamp begins. The sink still gets every frame whole, but the
// last (nothing comes after it), whether a frame fits one packet or is
// split over several.
func TestSinkAACWithoutMarker(t *testing.T) {
	for _, c := range []struct {
		name string
		big  bool // frames bigger than a media packet
	}{
		{"one packet a frame", false},
		{"frames in two packets", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			sink, phone, _ := sinkSetup(t, func() bool { return true })
			sink.OfferAAC(true)
			rec := recordStreams(sink)
			phone.AAC = true
			st, err := phone.Connect(picoAddr)
			if err != nil {
				t.Fatal(err)
			}
			if st.Codec != avdtp.CodecAAC {
				t.Fatalf("phone streams codec %d", st.Codec)
			}
			rec.next(t)
			st.NoMarker = true
			els := aacElements(t)
			for len(els) < 40 {
				els = append(els, els[:min(12, 40-len(els))]...)
			}
			if c.big {
				room := st.MediaRoomAAC()
				for i := range els {
					el := make([]byte, room+100+i)
					copy(el, els[i%12])
					el[len(el)-1] = byte(i)
					els[i] = el
				}
			}
			sendAAC(t, st, els)
			time.Sleep(300 * time.Millisecond)

			rec.mu.Lock()
			frames := rec.frames
			rec.mu.Unlock()
			if len(frames) < len(els)-1 {
				t.Fatalf("got %d frames, sent %d", len(frames), len(els))
			}
			for i := range frames {
				if !bytes.Equal(frames[i], els[i]) {
					t.Fatalf("frame %d arrived as %d bytes, sent %d", i, len(frames[i]), len(els[i]))
				}
			}
			st.Close()
		})
	}
}

// A frame that never ends (no marker, and the timestamp stays) is
// dropped once it outgrows any AAC frame, not kept growing; the frames
// around it come through whole.
func TestSinkAACRunawayFrame(t *testing.T) {
	sink, phone, _ := sinkSetup(t, func() bool { return true })
	sink.OfferAAC(true)
	rec := recordStreams(sink)
	phone.AAC = true
	st, err := phone.Connect(picoAddr)
	if err != nil {
		t.Fatal(err)
	}
	rec.next(t)
	st.NoMarker = true
	els := aacElements(t)[:6]
	huge := make([]byte, 10000)
	sent := append([][]byte{els[0], els[1], huge}, els[2:]...)
	sendAAC(t, st, sent)
	time.Sleep(300 * time.Millisecond)

	rec.mu.Lock()
	frames := rec.frames
	rec.mu.Unlock()
	var want [][]byte
	want = append(want, els[:5]...) // the last has nothing after it
	if len(frames) != len(want) {
		t.Fatalf("got %d frames, want %d", len(frames), len(want))
	}
	for i := range want {
		if !bytes.Equal(frames[i], want[i]) {
			t.Fatalf("frame %d: %d bytes, want %d", i, len(frames[i]), len(want[i]))
		}
	}
	st.Close()
}
