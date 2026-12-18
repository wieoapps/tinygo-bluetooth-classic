// SPDX-License-Identifier: BSD-3-Clause

package a2dp_test

import (
	"bytes"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/wieoapps/tinygo-bluetooth-classic/a2dp"
	"github.com/wieoapps/tinygo-bluetooth-classic/avdtp"
	"github.com/wieoapps/tinygo-bluetooth-classic/avrcp"
	"github.com/wieoapps/tinygo-bluetooth-classic/hci"
	"github.com/wieoapps/tinygo-bluetooth-classic/sim"
)

var phoneAddr = hci.Addr{0x99, 0x88, 0x77, 0x66, 0x55, 0x44}

// sinkSetup is a sink (microcontroller settings) and a phone to play to it.
func sinkSetup(t *testing.T, pairable func() bool) (*a2dp.Sink, *a2dp.Source, hci.MemKeys) {
	t.Helper()
	air := sim.NewAir()
	sc := air.Controller(picoAddr)
	keys := hci.MemKeys{}
	h := hci.New(sc, keys)
	h.Name = "Test sink"
	h.Pairable = func(hci.Addr) bool { return pairable() }
	sink := a2dp.NewSink(h)
	sink.Mux.Queue = 4
	sink.Mux.RxSlots = 12
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	if err := h.SetScan(true, true); err != nil {
		t.Fatal(err)
	}
	pc := air.Controller(phoneAddr)
	ph := hci.New(pc, hci.MemKeys{})
	ph.Name = "Test phone"
	phone := a2dp.NewSource(ph)
	if err := ph.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close(); sc.Close() })
	return sink, phone, keys
}

// A phone pairs and plays; the sink hands on every frame undecoded.
func TestSinkTakesAStream(t *testing.T) {
	sink, phone, keys := sinkSetup(t, func() bool { return true })
	var mu sync.Mutex
	var got []byte
	var frames, packets int
	var cfg avdtp.SBC
	started := make(chan struct{}, 1)
	sink.OnStream = func(st *avdtp.Stream) {
		cfg = st.Config
		started <- struct{}{}
		for st.Streaming() {
			m, err := st.Read(200 * time.Millisecond)
			if err != nil {
				continue
			}
			mu.Lock()
			got = append(got, m.Frames...)
			frames += m.N
			packets++
			mu.Unlock()
		}
	}
	ds, err := phone.Speakers(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 || ds[0].Name != "Test sink" || ds[0].Class != hci.ClassLoudspeaker {
		t.Fatalf("found %+v", ds)
	}
	st, err := phone.Connect(ds[0].Addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := keys.Key(phoneAddr); !ok {
		t.Error("the sink kept no key for the phone")
	}
	pcm := tone(2 * time.Second)
	play(t, st, pcm, nil)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("no stream started")
	}
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if cfg.Freqs != avdtp.Freq44100 {
		t.Errorf("configured %+v", cfg)
	}
	want := len(pcm) / 2 / cfg.Codec(a2dp.MaxBitpool).FrameSamples()
	if frames < want-15 || packets == 0 {
		t.Errorf("got %d frames in %d packets, want about %d", frames, packets, want)
	}
	if fl := cfg.Codec(int(cfg.MaxBitpool)).FrameLen(); len(got) != frames*fl {
		t.Errorf("%d bytes for %d frames of %d", len(got), frames, fl)
	}
}

// Not pairable: a new phone can't pair, a known one connects.
func TestSinkPairsOnlyWhenAsked(t *testing.T) {
	open := false
	var mu sync.Mutex
	sink, phone, keys := sinkSetup(t, func() bool { mu.Lock(); defer mu.Unlock(); return open })
	_ = sink
	if _, err := phone.Connect(picoAddr); err == nil {
		t.Fatal("paired while not pairable")
	}
	if _, ok := keys.Key(phoneAddr); ok {
		t.Fatal("kept a key while not pairable")
	}
	mu.Lock()
	open = true
	mu.Unlock()
	st, err := phone.Connect(picoAddr)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	phone.Host.DisconnectAll()
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	open = false
	mu.Unlock()
	st, err = phone.Connect(picoAddr)
	if err != nil {
		t.Fatalf("a known phone couldn't connect: %v", err)
	}
	st.Close()
}

// A PIN device retries until the sink answers its PIN.
func TestSinkPairsWithAPIN(t *testing.T) {
	air := sim.NewAir()
	sc := air.Controller(picoAddr)
	keys := hci.MemKeys{}
	h := hci.New(sc, keys)
	h.Name = "Test sink"
	open := true
	h.Pairable = func(hci.Addr) bool { return open }
	a2dp.NewSink(h)
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	tc := air.Controller(phoneAddr)
	tc.Legacy = true
	th := hci.New(tc, hci.MemKeys{})
	th.Name = "Turntable"
	th.PINs = []string{"1234"} // its fixed PIN
	turntable := a2dp.NewSource(th)
	if err := th.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tc.Close(); sc.Close() })
	var st *avdtp.Stream
	var err error
	for try := 0; try < 4 && st == nil; try++ {
		st, err = turntable.Connect(picoAddr)
	}
	if err != nil || st == nil {
		t.Fatalf("never paired: %v", err)
	}
	if _, ok := keys.Key(phoneAddr); !ok {
		t.Error("no key kept")
	}
	st.Close()
}

// A called-back source that sets up no stream gets one from the sink.
func TestSinkStartsACalledSource(t *testing.T) {
	sink, phone, _ := sinkSetup(t, func() bool { return true })
	started := make(chan *avdtp.Stream, 2)
	sink.OnStream = func(st *avdtp.Stream) { started <- st }
	ds, err := phone.Speakers(2 * time.Second)
	if err != nil || len(ds) != 1 {
		t.Fatalf("found %v, %v", ds, err)
	}
	st, err := phone.Connect(ds[0].Addr) // pairs
	if err != nil {
		t.Fatal(err)
	}
	<-started
	st.Link().Conn().Close()
	time.Sleep(500 * time.Millisecond)
	if err := phone.Host.SetScan(true, false); err != nil {
		t.Fatal(err)
	}
	got, err := sink.Connect(phoneAddr)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || !got.Streaming() {
		t.Fatalf("stream %v, not streaming", got)
	}
	select {
	case s := <-started:
		if s != got {
			t.Error("told of another stream")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnStream not told")
	}
}

// With two end points a second source gets its own stream.
func TestSinkTakesASecondSource(t *testing.T) {
	air := sim.NewAir()
	sc := air.Controller(picoAddr)
	h := hci.New(sc, hci.MemKeys{})
	h.Name = "Test sink"
	h.Pairable = func(hci.Addr) bool { return true }
	sink := a2dp.NewSinkFor(h, 2)
	sink.Mux.Queue = 4
	sink.Mux.RxSlots = 12
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	if err := h.SetScan(true, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sc.Close() })
	started := make(chan hci.Addr, 2)
	sink.OnStream = func(st *avdtp.Stream) {
		started <- st.Link().Conn().Addr
		for st.Streaming() {
			st.Read(200 * time.Millisecond)
		}
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for i, a := range []hci.Addr{phoneAddr, {0x11, 0x22, 0x33, 0x44, 0x55, 0x66}} {
		pc := air.Controller(a)
		t.Cleanup(func() { pc.Close() })
		ph := hci.New(pc, hci.MemKeys{})
		ph.Name = "Test source"
		src := a2dp.NewSource(ph)
		if err := ph.Init(); err != nil {
			t.Fatal(err)
		}
		st, err := src.Connect(picoAddr)
		if err != nil {
			t.Fatalf("source %d: %v", i+1, err)
		}
		wg.Add(1)
		go func() { defer wg.Done(); play(t, st, tone(time.Second), nil) }()
		select {
		case got := <-started:
			if got != a {
				t.Errorf("source %d: started %s", i+1, got)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("source %d: no stream started", i+1)
		}
	}
}

// The sink follows a phone's tracks: told of each change, and of the
// next one too (it asks again after each).
func TestSinkFollowsTracks(t *testing.T) {
	sink, phone, _ := sinkSetup(t, func() bool { return true })
	phone.RC.Tracks = true
	changes := make(chan struct{}, 8)
	sink.RC.OnTrackChanged = func(*avrcp.Session) { changes <- struct{}{} }
	watching := make(chan error, 1)
	sink.RC.OnSession = func(rs *avrcp.Session) {
		ev, err := rs.Events()
		if err == nil && !bytes.Contains(ev, []byte{avrcp.EventTrackChanged}) {
			err = errors.New("the phone doesn't list track changes")
		}
		if err == nil {
			err = rs.WatchTrack()
		}
		watching <- err
	}
	if _, err := phone.Connect(picoAddr); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-watching:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no remote control session")
	}
	for i := 0; i < 3; i++ {
		// It asks again after each change: tell until it hears.
		deadline := time.Now().Add(3 * time.Second)
		heard := false
		for !heard && time.Now().Before(deadline) {
			phone.RC.TrackChanged()
			select {
			case <-changes:
				heard = true
			case <-time.After(100 * time.Millisecond):
			}
		}
		if !heard {
			t.Fatalf("change %d not heard", i+1)
		}
	}
}

// A phone that can't tell of tracks says so.
func TestSinkTracksNotTold(t *testing.T) {
	sink, phone, _ := sinkSetup(t, func() bool { return true })
	watching := make(chan error, 1)
	sink.RC.OnSession = func(rs *avrcp.Session) { watching <- rs.WatchTrack() }
	if _, err := phone.Connect(picoAddr); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-watching:
		if err != avrcp.ErrRejected {
			t.Fatalf("watching a phone without tracks: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no remote control session")
	}
}

// Both sides start the stream at once: both succeed, and OnStream is
// told once per start.
func TestBothStartAtOnce(t *testing.T) {
	sink, phone, _ := sinkSetup(t, func() bool { return true })
	var mu sync.Mutex
	var sst *avdtp.Stream
	streams := 0
	sink.OnStream = func(st *avdtp.Stream) {
		mu.Lock()
		sst = st
		streams++
		mu.Unlock()
	}
	ds, err := phone.Speakers(2 * time.Second)
	if err != nil || len(ds) != 1 {
		t.Fatalf("found %+v %v", ds, err)
	}
	st, err := phone.Connect(ds[0].Addr)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		time.Sleep(100 * time.Millisecond)
		if err := st.Suspend(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		other := sst
		mu.Unlock()
		errs := make(chan error, 2)
		go func() { errs <- st.Start() }()
		go func() { errs <- other.Start() }()
		for k := 0; k < 2; k++ {
			if err := <-errs; err != nil {
				t.Fatalf("start %d: %v", i, err)
			}
		}
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if streams != 11 {
		t.Fatalf("OnStream told %d times for 11 starts", streams)
	}
}

// Close and stop callbacks share one goroutine. A sink's OnStop that
// calls back into the stack, closing the stream and waiting for it to
// end, holds none of them up: the phone's stream ends, and the phone
// plays again.
func TestSinkClosesFromOnStop(t *testing.T) {
	sink, phone, _ := sinkSetup(t, func() bool { return true })
	started := make(chan *avdtp.Stream, 4)
	stopped := make(chan error, 4)
	sink.OnStream = func(st *avdtp.Stream) { started <- st }
	sink.OnStop = func(st *avdtp.Stream) {
		err := st.Close()
		select {
		case <-st.Done():
		case <-time.After(2 * time.Second):
			err = errors.New("the stream closed in OnStop never ended")
		}
		stopped <- err
	}
	ds, err := phone.Speakers(2 * time.Second)
	if err != nil || len(ds) != 1 {
		t.Fatalf("found %+v %v", ds, err)
	}
	for i := 0; i < 3; i++ {
		st, err := phone.Connect(ds[0].Addr)
		if err != nil {
			t.Fatalf("connect %d: %v", i, err)
		}
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("play %d: OnStream not told", i)
		}
		if err := st.Suspend(); err != nil {
			t.Fatalf("suspend %d: %v", i, err)
		}
		select {
		case err := <-stopped:
			if err != nil {
				t.Fatalf("play %d: %v", i, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("play %d: OnStop not told", i)
		}
		select {
		case <-st.Done():
		case <-time.After(3 * time.Second):
			t.Fatalf("play %d: the phone's stream never ended", i)
		}
	}
}
