// SPDX-License-Identifier: BSD-3-Clause

// Command simulated plays a tone to a simulated speaker and reports what
// it heard.
//
//	go run ./simulated
package main

import (
	"fmt"
	"log"
	"math"
	"time"

	"github.com/wieoapps/tinygo-bluetooth-classic/a2dp"
	"github.com/wieoapps/tinygo-bluetooth-classic/avdtp"
	"github.com/wieoapps/tinygo-bluetooth-classic/hci"
	"github.com/wieoapps/tinygo-bluetooth-classic/sbc"
	"github.com/wieoapps/tinygo-bluetooth-classic/sim"
	"github.com/wieoapps/tinygo-bluetooth-classic/sim/speaker"
)

const (
	toneHz  = 440
	seconds = 3
)

func main() {
	air := sim.NewAir()
	spk, err := speaker.New(air, hci.Addr{6, 5, 4, 3, 2, 1}, "Test speaker")
	if err != nil {
		log.Fatal(err)
	}
	defer spk.Close()

	h := hci.New(air.Controller(hci.Addr{1, 2, 3, 4, 5, 6}), hci.MemKeys{})
	h.Name = "Example source"
	src := a2dp.NewSource(h)
	if err := h.Init(); err != nil {
		log.Fatal(err)
	}

	found, err := src.Speakers(2 * time.Second)
	if err != nil {
		log.Fatal(err)
	}
	for _, d := range found {
		fmt.Println("found", d.Addr, d.Name)
	}
	if len(found) == 0 {
		log.Fatal("no speaker found")
	}
	st, err := src.Connect(found[0].Addr) // pairs the first time
	if err != nil {
		log.Fatal(err)
	}
	cfg := st.Config.Codec(a2dp.MaxBitpool)
	fmt.Printf("streaming SBC: %d Hz, %d blocks, %d subbands, bitpool %d\n",
		cfg.SampleRate, cfg.Blocks, cfg.Subbands, cfg.Bitpool)

	if err := play(st, cfg); err != nil {
		log.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // the last packets land
	st.Close()

	s := spk.Stats()
	fmt.Printf("speaker got %d packets, %d frames; lost %d, ran dry %d times\n",
		s.Packets, s.Frames, s.Lost, s.Underruns)
	hz, level, err := listen(spk.SBC())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("speaker heard %.0f Hz at %.1f dBFS (sent %d Hz)\n", hz, level, toneHz)
}

// play streams a sine as SBC in real time.
func play(st *avdtp.Stream, cfg sbc.Config) error {
	enc, err := sbc.NewEncoder(cfg)
	if err != nil {
		return err
	}
	ch, fs := cfg.Channels(), cfg.FrameSamples()
	per := st.MediaRoom() / cfg.FrameLen() // frames to a packet
	if per > 15 {
		per = 15
	}
	pcm := make([]int16, fs*ch)
	pkt := make([]byte, per*cfg.FrameLen())
	start := time.Now()
	var ts uint32 // in samples
	for i := 0; i < seconds*cfg.SampleRate; {
		n := 0
		for ; n < per; n++ {
			for k := 0; k < fs; k++ {
				v := int16(12000 * math.Sin(2*math.Pi*toneHz*float64(i+k)/float64(cfg.SampleRate)))
				for c := 0; c < ch; c++ {
					pcm[k*ch+c] = v
				}
			}
			i += fs
			if _, err := enc.Encode(pcm, pkt[n*cfg.FrameLen():]); err != nil {
				return err
			}
		}
		due := start.Add(time.Duration(ts)*time.Second/time.Duration(cfg.SampleRate) - 50*time.Millisecond)
		time.Sleep(time.Until(due))
		if err := st.Send(pkt[:n*cfg.FrameLen()], n, ts); err != nil {
			return err
		}
		ts += uint32(n * fs)
	}
	return nil
}

// listen decodes the frames and measures frequency and level.
func listen(frames []byte) (hz, dBFS float64, err error) {
	d := sbc.NewDecoder()
	pcm := make([]int16, 2*16*8)
	var crossings, samples int
	var sum float64
	var last int16
	rate := 0
	for len(frames) > 0 {
		c, used, err := d.Decode(frames, pcm)
		if err != nil {
			return 0, 0, err
		}
		frames = frames[used:]
		rate = c.SampleRate
		ch := c.Channels()
		for k := 0; k < c.FrameSamples(); k++ {
			v := pcm[k*ch]
			if (last < 0) != (v < 0) {
				crossings++
			}
			last = v
			sum += float64(v) * float64(v)
			samples++
		}
	}
	if samples == 0 {
		return 0, 0, fmt.Errorf("the speaker got nothing")
	}
	hz = float64(crossings) / 2 / (float64(samples) / float64(rate))
	rms := math.Sqrt(sum / float64(samples))
	return hz, 20 * math.Log10(rms/32768), nil
}
