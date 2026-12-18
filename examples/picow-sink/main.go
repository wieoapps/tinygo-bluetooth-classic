// SPDX-License-Identifier: BSD-3-Clause

//go:build tinygo

// Command picow-sink makes a Pico W or Pico 2 W a Bluetooth speaker that
// phones can find and play to. It offers AAC as well as SBC, decodes
// what comes in, and prints every few seconds what it got: the codec,
// how much audio, how long decoding took, and the loudest sample (it has
// no audio output of its own).
//
//	tinygo flash -target=pico2-w -scheduler=tasks -stack-size=32KB -monitor ./picow-sink
//
// (decoding AAC runs on the stream's goroutine and needs the larger stack).
// A Pico 2 W decodes 44.1 kHz stereo AAC from an iPhone in about half
// real time; on a Pico W, AAC is untested.
//
// Then pair a phone with "Pico sink" and play something.
package main

import (
	"time"

	"github.com/soypat/cyw43439"

	"github.com/wieoapps/tinygo-bluetooth-classic/a2dp"
	"github.com/wieoapps/tinygo-bluetooth-classic/aac"
	"github.com/wieoapps/tinygo-bluetooth-classic/avdtp"
	"github.com/wieoapps/tinygo-bluetooth-classic/hci"
	"github.com/wieoapps/tinygo-bluetooth-classic/sbc"
)

// report is how often the stream's numbers are printed.
const report = 5 * time.Second

// The decoders and their output, made once (an AAC decoder needs about
// 33 KB).
var (
	aacDec = aac.NewDecoder()
	sbcDec = sbc.NewDecoder()
	pcm    = make([]int16, 2*aac.FrameSamples)
)

func main() {
	time.Sleep(2 * time.Second) // time to open the serial console

	dev := cyw43439.NewPicoWDevice()
	if err := dev.Init(cyw43439.DefaultBluetoothConfig()); err != nil {
		fail("radio", err)
	}
	// Pairings live in memory only: after a restart, forget "Pico sink"
	// on the phone and pair again.
	h := hci.New(&transport{dev: dev}, hci.MemKeys{})
	h.Name = "Pico sink"
	h.Discoverable = true
	// The driver writes at most 256 bytes per HCI packet.
	h.ACLLimit = 247
	sink := a2dp.NewSink(h)
	sink.OfferAAC(true)
	sink.OnStream = play
	sink.OnStop = func(st *avdtp.Stream) { println("stream stopped") }
	sink.OnVolume = func(v byte) { println("volume", v, "/ 127") }
	if err := h.Init(); err != nil {
		fail("bluetooth", err)
	}
	println("bluetooth up:", h.Addr().String(), "as", h.Name)
	select {}
}

// stats are one report's numbers.
type stats struct {
	frames, packets, errors int
	samples                 int // per channel
	decode, decodeMax       time.Duration
	peak                    int
	lost                    int // packets missing by sequence number
}

// play reads and decodes a stream until it stops.
func play(st *avdtp.Stream) {
	if st.Codec == avdtp.CodecAAC {
		println("stream: AAC")
		aacDec.Reset()
	} else {
		println("stream: SBC")
	}
	var s stats
	next := time.Now().Add(report)
	var lastSeq uint16
	first := true
	for {
		m, err := st.Read(time.Second)
		if err == avdtp.ErrClosed {
			return
		}
		if err == nil {
			if !first && m.Seq != lastSeq+1 {
				s.lost += int(m.Seq - lastSeq - 1)
			}
			first = false
			lastSeq = m.Seq + uint16(m.Packets) - 1
			s.packets += m.Packets
			decode(st, m, &s)
		}
		if now := time.Now(); now.After(next) {
			show(&s, st)
			s = stats{}
			next = now.Add(report)
		}
	}
}

// decode decodes m's frames, counting into s.
func decode(st *avdtp.Stream, m avdtp.Media, s *stats) {
	if st.Codec == avdtp.CodecAAC {
		t := time.Now()
		n, err := aacDec.DecodeLATM(m.Frames, pcm)
		took(s, time.Since(t))
		if err != nil {
			s.errors++
			return
		}
		s.frames++
		s.samples += n
		peak(s, pcm[:2*n])
		return
	}
	frames := m.Frames
	for len(frames) > 0 {
		t := time.Now()
		cfg, used, err := sbcDec.Decode(frames, pcm)
		took(s, time.Since(t))
		if err != nil || used == 0 {
			s.errors++
			return
		}
		s.frames++
		fs := cfg.FrameSamples()
		s.samples += fs
		peak(s, pcm[:fs*cfg.Channels()])
		frames = frames[used:]
	}
}

func took(s *stats, d time.Duration) {
	s.decode += d
	if d > s.decodeMax {
		s.decodeMax = d
	}
}

func peak(s *stats, p []int16) {
	for _, v := range p {
		a := int(v)
		if a < 0 {
			a = -a
		}
		if a > s.peak {
			s.peak = a
		}
	}
}

func show(s *stats, st *avdtp.Stream) {
	rate := 44100
	if st.Codec == avdtp.CodecAAC {
		rate = aacDec.Config().SampleRate
	}
	audioMs := s.samples * 1000 / rate
	avgUs := 0
	if s.frames > 0 {
		avgUs = int(s.decode.Microseconds()) / s.frames
	}
	cpu := 0
	if audioMs > 0 {
		cpu = int(s.decode.Milliseconds()) * 100 / audioMs
	}
	codec := "SBC"
	if st.Codec == avdtp.CodecAAC {
		c := aacDec.Config()
		codec = "AAC"
		println("  aac:", c.SampleRate, "Hz,", c.Channels, "channels")
	}
	println(codec, "audio", audioMs, "ms in", report.Milliseconds(), "ms; frames", s.frames,
		"packets", s.packets, "lost", s.lost, "errors", s.errors,
		"; decode avg", avgUs, "us max", s.decodeMax.Microseconds(), "us, cpu", cpu, "%; peak", s.peak)
}

func fail(what string, err error) {
	for {
		println(what+":", err.Error())
		time.Sleep(5 * time.Second)
	}
}
