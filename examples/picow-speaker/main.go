// SPDX-License-Identifier: BSD-3-Clause

//go:build tinygo

// Command picow-speaker plays a tone on a Bluetooth speaker from a Pico W
// or Pico 2 W. Set speakerAddr, put the speaker in pairing mode, then:
//
//	tinygo flash -target=pico-w -scheduler=tasks -monitor ./picow-speaker
package main

import (
	"math"
	"time"

	"github.com/soypat/cyw43439"

	"github.com/wieoapps/tinygo-bluetooth-classic/a2dp"
	"github.com/wieoapps/tinygo-bluetooth-classic/avdtp"
	"github.com/wieoapps/tinygo-bluetooth-classic/hci"
	"github.com/wieoapps/tinygo-bluetooth-classic/sbc"
)

// speakerAddr is your speaker's address.
const speakerAddr = "00:11:22:33:44:55"

const toneHz = 440

func main() {
	time.Sleep(2 * time.Second) // time to open the serial console
	addr, err := hci.ParseAddr(speakerAddr)
	if err != nil {
		fail("speakerAddr", err)
	}

	dev := cyw43439.NewPicoWDevice()
	if err := dev.Init(cyw43439.DefaultBluetoothConfig()); err != nil {
		fail("radio", err)
	}
	// Pairings live in memory only.
	h := hci.New(&transport{dev: dev}, hci.MemKeys{})
	h.Name = "Pico W"
	// The driver writes at most 256 bytes per HCI packet.
	h.ACLLimit = 247
	src := a2dp.NewSource(h)
	if err := h.Init(); err != nil {
		fail("bluetooth", err)
	}
	println("bluetooth up:", h.Addr().String())

	for {
		println("connecting to", addr.String())
		st, err := src.Connect(addr) // pairs the first time
		if err != nil {
			println("  failed:", err.Error())
			time.Sleep(5 * time.Second)
			continue
		}
		if err := play(st); err != nil {
			println("stream ended:", err.Error())
		}
		st.Close()
		time.Sleep(2 * time.Second)
	}
}

// play sends a pre-encoded tone loop in real time.
func play(st *avdtp.Stream) error {
	cfg := st.Config.Codec(a2dp.MaxBitpool)
	loop, err := toneLoop(cfg, 25)
	if err != nil {
		return err
	}
	fl, fs := cfg.FrameLen(), cfg.FrameSamples()
	frames := len(loop) / fl
	per := st.MediaRoom() / fl // frames to a packet
	if per > 15 {
		per = 15
	}
	pkt := make([]byte, per*fl)
	lead := 50 * time.Millisecond
	start := time.Now().Add(lead)
	var ts uint32 // in samples
	for f := 0; ; {
		for i := 0; i < per; i++ {
			copy(pkt[i*fl:], loop[f*fl:(f+1)*fl])
			f = (f + 1) % frames
		}
		due := start.Add(time.Duration(ts)*time.Second/time.Duration(cfg.SampleRate) - lead)
		time.Sleep(time.Until(due))
		if err := st.Send(pkt, per, ts); err != nil {
			return err
		}
		ts += uint32(per * fs)
	}
}

// toneLoop encodes n frames of a seamlessly looping sine near toneHz
// (encoded twice so the loop's start follows its end).
func toneLoop(cfg sbc.Config, n int) ([]byte, error) {
	enc, err := sbc.NewEncoder(cfg)
	if err != nil {
		return nil, err
	}
	ch, fs, fl := cfg.Channels(), cfg.FrameSamples(), cfg.FrameLen()
	total := n * fs
	periods := math.Round(float64(total) * toneHz / float64(cfg.SampleRate))
	pcm := make([]int16, fs*ch)
	out := make([]byte, n*fl)
	for pass := 0; pass < 2; pass++ {
		for f := 0; f < n; f++ {
			for k := 0; k < fs; k++ {
				v := int16(8000 * math.Sin(2*math.Pi*periods*float64(f*fs+k)/float64(total)))
				for c := 0; c < ch; c++ {
					pcm[k*ch+c] = v
				}
			}
			if _, err := enc.Encode(pcm, out[f*fl:]); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func fail(what string, err error) {
	for {
		println(what+":", err.Error())
		time.Sleep(5 * time.Second)
	}
}
