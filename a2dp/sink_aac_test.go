// SPDX-License-Identifier: BSD-3-Clause

package a2dp_test

import (
	"encoding/binary"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/wieoapps/tinygo-bluetooth-classic/a2dp"
	"github.com/wieoapps/tinygo-bluetooth-classic/aac"
	"github.com/wieoapps/tinygo-bluetooth-classic/avdtp"
	"github.com/wieoapps/tinygo-bluetooth-classic/hci"
	"github.com/wieoapps/tinygo-bluetooth-classic/sim"
)

// aacElements are the aac package's 44.1 kHz stereo test frames: LATM
// AudioMuxElements, as a phone sends them.
func aacElements(t *testing.T) [][]byte {
	data, err := os.ReadFile("../aac/testdata/enc44.latm")
	if err != nil {
		t.Skip(err)
	}
	var els [][]byte
	for len(data) >= 2 {
		n := int(binary.BigEndian.Uint16(data))
		els = append(els, data[2:2+n])
		data = data[2+n:]
	}
	return els
}

// sinkStreams records what a sink is told: each stream as it starts, and
// the frames it reads.
type sinkStreams struct {
	mu      sync.Mutex
	started chan *avdtp.Stream
	frames  [][]byte
}

func recordStreams(sink *a2dp.Sink) *sinkStreams {
	r := &sinkStreams{started: make(chan *avdtp.Stream, 4)}
	sink.OnStream = func(st *avdtp.Stream) {
		r.started <- st
		for st.Streaming() {
			m, err := st.Read(200 * time.Millisecond)
			if err != nil {
				continue
			}
			r.mu.Lock()
			r.frames = append(r.frames, append([]byte(nil), m.Frames...))
			r.mu.Unlock()
		}
	}
	return r
}

func (r *sinkStreams) next(t *testing.T) *avdtp.Stream {
	t.Helper()
	select {
	case st := <-r.started:
		return st
	case <-time.After(3 * time.Second):
		t.Fatal("no stream started")
		return nil
	}
}

// sendAAC sends els as they would play, 1024 samples each.
func sendAAC(t *testing.T, st *avdtp.Stream, els [][]byte) {
	t.Helper()
	start := time.Now()
	for i, el := range els {
		ts := uint32(i * aac.FrameSamples)
		time.Sleep(time.Until(start.Add(time.Duration(ts)*time.Second/44100 - 50*time.Millisecond)))
		if err := st.SendAAC(el, ts); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
}

// A phone that sends AAC to a sink that offers it streams AAC; the frames
// arrive whole and decode as they were sent.
func TestSinkTakesAAC(t *testing.T) {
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
	got := rec.next(t)
	want := avdtp.AAC{ObjectTypes: avdtp.AACMPEG2LC, Freqs: avdtp.AACFreq44100, Channels: avdtp.AACStereo, Bitrate: avdtp.AACBitrate}
	if got.Codec != avdtp.CodecAAC || got.AAC != want || got.Endpoint() != sink.EPsAAC[0] {
		t.Fatalf("sink's stream: codec %d %+v", got.Codec, got.AAC)
	}
	els := aacElements(t)
	for len(els) < 40 { // a second's worth, the elements again
		els = append(els, els[:min(12, 40-len(els))]...)
	}
	sendAAC(t, st, els)
	time.Sleep(300 * time.Millisecond)

	rec.mu.Lock()
	frames := rec.frames
	rec.mu.Unlock()
	if len(frames) != len(els) {
		t.Fatalf("got %d frames, sent %d", len(frames), len(els))
	}
	sent, rcvd := aac.NewDecoder(), aac.NewDecoder()
	a := make([]int16, 2*aac.FrameSamples)
	b := make([]int16, 2*aac.FrameSamples)
	for i := range els {
		if _, err := sent.DecodeLATM(els[i], a); err != nil {
			t.Fatal(err)
		}
		if _, err := rcvd.DecodeLATM(frames[i], b); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		for k := range a {
			if a[k] != b[k] {
				t.Fatalf("frame %d decodes differently", i)
			}
		}
	}
	if c := rcvd.Config(); c != (aac.Config{SampleRate: 44100, Channels: 2}) {
		t.Errorf("decoded as %+v", c)
	}
	st.Close()
}

// SBC as before: a sink that doesn't offer AAC, or a phone that doesn't
// send it.
func TestSinkAACOnlyWhenBothWant(t *testing.T) {
	for _, c := range []struct {
		name          string
		offer, phones bool
	}{
		{"not offered", false, true},
		{"phone sends SBC", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			sink, phone, _ := sinkSetup(t, func() bool { return true })
			sink.OfferAAC(c.offer)
			rec := recordStreams(sink)
			phone.AAC = c.phones
			st, err := phone.Connect(picoAddr)
			if err != nil {
				t.Fatal(err)
			}
			got := rec.next(t)
			if st.Codec != avdtp.CodecSBC || got.Codec != avdtp.CodecSBC || got.Endpoint() != sink.EP {
				t.Fatalf("codec %d at the phone, %d at the sink", st.Codec, got.Codec)
			}
			play(t, st, tone(300*time.Millisecond), nil)
			time.Sleep(100 * time.Millisecond)
			rec.mu.Lock()
			n := len(rec.frames)
			rec.mu.Unlock()
			if n == 0 {
				t.Error("no SBC packets")
			}
			st.Close()
		})
	}
}

// One stream at a time: while a phone plays AAC, a second phone finds
// the sink's SBC end point in use too.
func TestSinkAACTakesItsSBCPlace(t *testing.T) {
	air := sim.NewAir()
	sc := air.Controller(picoAddr)
	h := hci.New(sc, hci.MemKeys{})
	h.Name = "Test sink"
	h.Pairable = func(hci.Addr) bool { return true }
	sink := a2dp.NewSink(h)
	sink.OfferAAC(true)
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sc.Close() })
	rec := recordStreams(sink)
	for i, a := range []hci.Addr{phoneAddr, {0x11, 0x22, 0x33, 0x44, 0x55, 0x66}} {
		pc := air.Controller(a)
		t.Cleanup(func() { pc.Close() })
		ph := hci.New(pc, hci.MemKeys{})
		ph.Name = "Test phone"
		phone := a2dp.NewSource(ph)
		phone.AAC = i == 0
		if err := ph.Init(); err != nil {
			t.Fatal(err)
		}
		st, err := phone.Connect(picoAddr)
		if i == 0 {
			if err != nil || st.Codec != avdtp.CodecAAC {
				t.Fatalf("first phone: %v", err)
			}
			defer st.Close()
			rec.next(t)
			continue
		}
		if err == nil {
			st.Close()
			t.Fatalf("a second phone got a stream (codec %d)", st.Codec)
		}
	}
}

// Called back, a phone that has offered AAC gets an AAC stream.
func TestSinkCallsBackWithAAC(t *testing.T) {
	sink, phone, _ := sinkSetup(t, func() bool { return true })
	sink.OfferAAC(true)
	rec := recordStreams(sink)
	phone.AAC = true
	st, err := phone.Connect(picoAddr) // pairs; the phone now offers AAC
	if err != nil {
		t.Fatal(err)
	}
	rec.next(t)
	st.Link().Conn().Close()
	time.Sleep(500 * time.Millisecond)
	if err := phone.Host.SetScan(true, false); err != nil {
		t.Fatal(err)
	}
	got, err := sink.Connect(phoneAddr)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Codec != avdtp.CodecAAC || got.Endpoint() != sink.EPsAAC[0] {
		t.Fatalf("stream %v", got)
	}
	if want := (avdtp.AAC{ObjectTypes: avdtp.AACMPEG2LC, Freqs: avdtp.AACFreq44100, Channels: avdtp.AACStereo, Bitrate: avdtp.AACBitrate}); got.AAC != want {
		t.Errorf("configured %+v", got.AAC)
	}
}
