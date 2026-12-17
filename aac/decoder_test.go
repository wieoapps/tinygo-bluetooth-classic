// SPDX-License-Identifier: BSD-3-Clause

package aac

import (
	"encoding/binary"
	"math"
	"os"
	"runtime"
	"testing"
	"time"
)

// The test vectors in testdata: synthetic signals (tones, an attack,
// clicks, noise) encoded as LATM AudioMuxElements, each after its 2-byte
// big-endian length (name.latm), and ffmpeg's decoding of the same frames,
// 16-bit little-endian, interleaved (name.pcm):
//
//   - enc44, enc48: another AAC LC encoder at 44.1 and 48 kHz stereo, 256
//     kbit/s: short blocks, TNS, M/S. At 48 kHz its TNS filters reach past
//     the bands a decoder filters there, so only the right limit matches.
//   - ff48: ffmpeg's encoder, 48 kHz stereo, 160 kbit/s: short blocks,
//     intensity stereo, M/S.
//   - ff44mono: ffmpeg's encoder, 44.1 kHz mono, 96 kbit/s: SCE, TNS.
//   - ff44pns: ffmpeg's encoder, 44.1 kHz stereo, 64 kbit/s, with noise
//     substitution (random, so compared by level; no .pcm).

func elements(t testing.TB, name string) [][]byte {
	data, err := os.ReadFile("testdata/" + name + ".latm")
	if err != nil {
		t.Skip(err)
	}
	var els [][]byte
	for len(data) >= 2 {
		n := int(binary.BigEndian.Uint16(data))
		if len(data) < 2+n {
			t.Fatalf("%s: cut short", name)
		}
		els = append(els, data[2:2+n])
		data = data[2+n:]
	}
	return els
}

func reference(t testing.TB, name string) []int16 {
	raw, err := os.ReadFile("testdata/" + name + ".pcm")
	if err != nil {
		t.Skip(err)
	}
	ref := make([]int16, len(raw)/2)
	for i := range ref {
		ref[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
	}
	return ref
}

// decodeAll decodes els and counts the tools the frames used.
func decodeAll(t testing.TB, els [][]byte) (pcm []int16, tools map[string]int) {
	d := NewDecoder()
	out := make([]int16, 2*FrameSamples)
	tools = map[string]int{}
	for i, el := range els {
		n, err := d.DecodeLATM(el, out)
		if err != nil || n != FrameSamples {
			t.Fatalf("frame %d: %d, %v", i, n, err)
		}
		pcm = append(pcm, out...)
		chans := d.Config().Channels
		if d.msPresent {
			tools["M/S"]++
		}
		for c := 0; c < chans; c++ {
			ch := &d.ch[c]
			if ch.lay.short() {
				tools["short"]++
			}
			if ch.hasTNS {
				tools["TNS"]++
			}
			for _, cb := range ch.cb[:ch.lay.n] {
				if cb == hcbIntensity || cb == hcbIntensity2 {
					tools["intensity"]++
					break
				}
			}
			for _, cb := range ch.cb[:ch.lay.n] {
				if cb == hcbNoise {
					tools["noise"]++
					break
				}
			}
		}
	}
	return pcm, tools
}

// The decoder against ffmpeg's: within rounding.
func TestDecodeVectors(t *testing.T) {
	for _, v := range []struct {
		name  string
		cfg   Config
		tools []string
	}{
		{"enc44", Config{44100, 2}, []string{"short", "TNS", "M/S"}},
		{"enc48", Config{48000, 2}, []string{"short", "TNS", "M/S"}},
		{"ff48", Config{48000, 2}, []string{"short", "intensity", "M/S"}},
		{"ff44mono", Config{44100, 1}, []string{"TNS"}},
	} {
		t.Run(v.name, func(t *testing.T) {
			els := elements(t, v.name)
			ref := reference(t, v.name)
			pcm, tools := decodeAll(t, els)
			for _, tool := range v.tools {
				if tools[tool] == 0 {
					t.Errorf("the vector has no %s: %v", tool, tools)
				}
			}
			var sig, noise float64
			worst := 0
			for i := 0; i < len(pcm)/2; i++ {
				for c := 0; c < 2; c++ {
					var r int16
					if v.cfg.Channels == 1 {
						r = ref[i]
					} else {
						r = ref[2*i+c]
					}
					d := int(pcm[2*i+c]) - int(r)
					sig += float64(r) * float64(r)
					noise += float64(d * d)
					worst = max(worst, d, -d)
				}
			}
			snr := 10 * math.Log10(sig/max(noise, 1))
			t.Logf("%d frames, tools %v: %.1f dB against ffmpeg, worst %d steps", len(els), tools, snr, worst)
			if snr < 70 || worst > 8 {
				t.Errorf("differs from ffmpeg: %.1f dB, worst %d steps", snr, worst)
			}
		})
	}
}

// Noise substitution: random, so each frame's level against ffmpeg's.
func TestDecodeNoise(t *testing.T) {
	// ffmpeg's decoding: each frame's RMS, per channel.
	want := [][2]float64{{348, 233}, {5381, 4573}, {5491, 5188}, {5951, 4461}, {5772, 4398}, {7665, 5787}, {5729, 5275}, {5794, 4639}, {4821, 4412}, {5737, 4873}, {5548, 4892}, {5451, 4582}}
	pcm, tools := decodeAll(t, elements(t, "ff44pns"))
	if tools["noise"] == 0 {
		t.Fatalf("no noise bands: %v", tools)
	}
	for f := 1; f < len(want); f++ {
		for c := 0; c < 2; c++ {
			var e float64
			for i := 0; i < FrameSamples; i++ {
				v := float64(pcm[2*(f*FrameSamples+i)+c])
				e += v * v
			}
			got := math.Sqrt(e / FrameSamples)
			if db := 20 * math.Log10(got/want[f][c]); db > 1 || db < -1 {
				t.Errorf("frame %d channel %d: RMS %.0f, ffmpeg %.0f (%.1f dB)", f, c, got, want[f][c], db)
			}
		}
	}
}

// bits copies bits start to end of b into a byte-aligned block.
func bitsOf(b []byte, start, end int) []byte {
	var w bitWriter
	r := &bitReader{buf: b, pos: start, end: end}
	for n := end - start; n > 0; n -= min(n, 16) {
		w.put(r.bits(min(n, 16)), min(n, 16))
	}
	return w.buf
}

// Decode on bare raw_data_blocks gives what DecodeLATM gives.
func TestDecodeRaw(t *testing.T) {
	els := elements(t, "enc48")
	want, _ := decodeAll(t, els)
	var l latm
	d := NewDecoder()
	if err := d.Configure(Config{48000, 2}); err != nil {
		t.Fatal(err)
	}
	out := make([]int16, 2*FrameSamples)
	for i, el := range els {
		start, end, _, err := l.payload(el)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Decode(bitsOf(el, start, end), out); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		for k := range out {
			if out[k] != want[i*2*FrameSamples+k] {
				t.Fatalf("frame %d differs at %d", i, k)
			}
		}
	}
}

// latmElement writes an AudioMuxElement around a raw_data_block: with a
// StreamMuxConfig of version 0 or 1 (and other data and a CRC in it), or
// with useSameStreamMux if version < 0.
func latmElement(block []byte, rate, channels, version int) []byte {
	var w bitWriter
	if version < 0 {
		w.put(1, 1) // useSameStreamMux
	} else {
		latmValue := func(v uint32) {
			w.put(1, 2) // two bytes
			w.put(v, 16)
		}
		w.put(0, 1)
		w.put(uint32(version), 1)
		if version == 1 {
			w.put(0, 1)     // audioMuxVersionA
			latmValue(0xFF) // taraBufferFullness
		}
		w.put(1, 1) // allStreamsSameTimeFraming
		w.put(0, 6) // numSubFrames
		w.put(0, 4) // numProgram
		w.put(0, 3) // numLayer
		if version == 1 {
			latmValue(16 + 5) // ascLen: the config, and 5 fill bits
		}
		sfi := map[int]uint32{44100: 4, 48000: 3}[rate]
		w.put(2, 5) // AAC LC
		w.put(sfi, 4)
		w.put(uint32(channels), 4)
		w.put(0, 3) // frameLengthFlag, dependsOnCoreCoder, extensionFlag
		if version == 1 {
			w.put(0x15, 5)
		}
		w.put(0, 3)    // frameLengthType
		w.put(0xFF, 8) // latmBufferFullness
		w.put(1, 1)    // otherDataPresent
		if version == 1 {
			latmValue(8)
		} else {
			w.put(0, 1) // otherDataLenEsc
			w.put(8, 8)
		}
		w.put(1, 1)    // crcCheckPresent
		w.put(0x5A, 8) // crcCheckSum
	}
	n := len(block)
	for ; n >= 255; n -= 255 {
		w.put(255, 8)
	}
	w.put(uint32(n), 8)
	for _, b := range block {
		w.put(uint32(b), 8)
	}
	if version >= 0 {
		w.put(0xA5, 8) // the other data
	}
	return w.buf
}

// The other forms of AudioMuxElement A2DP allows decode alike: a
// StreamMuxConfig only in the first, and version 1.
func TestLATMForms(t *testing.T) {
	els := elements(t, "enc44")
	want, _ := decodeAll(t, els)
	var l latm
	var blocks [][]byte
	for _, el := range els {
		start, end, _, err := l.payload(el)
		if err != nil {
			t.Fatal(err)
		}
		blocks = append(blocks, bitsOf(el, start, end))
	}
	for _, version := range []int{0, 1} {
		d := NewDecoder()
		d.Configure(Config{48000, 1}) // the stream says otherwise
		out := make([]int16, 2*FrameSamples)
		for i, b := range blocks {
			v := version
			if i%3 != 0 {
				v = -1
			}
			if _, err := d.DecodeLATM(latmElement(b, 44100, 2, v), out); err != nil {
				t.Fatalf("version %d frame %d: %v", version, i, err)
			}
			for k := range out {
				if out[k] != want[i*2*FrameSamples+k] {
					t.Fatalf("version %d frame %d differs at %d", version, i, k)
				}
			}
		}
		if c := d.Config(); c != (Config{44100, 2}) {
			t.Errorf("config %+v", c)
		}
	}
}

// What isn't AAC LC at 44.1 or 48 kHz, or isn't LATM, is refused, with
// silence out.
func TestLATMRefused(t *testing.T) {
	var l latm
	el := elements(t, "enc44")[3]
	start, end, _, _ := l.payload(el)
	block := bitsOf(el, start, end)
	edit := func(f func(w *bitWriter)) []byte {
		var w bitWriter
		f(&w)
		n := len(block)
		for ; n >= 255; n -= 255 {
			w.put(255, 8)
		}
		w.put(uint32(n), 8)
		for _, b := range block {
			w.put(uint32(b), 8)
		}
		return w.buf
	}
	config := func(w *bitWriter, aot, sfi, channels, subFrames uint32) {
		w.put(0, 2)
		w.put(1, 1)
		w.put(subFrames, 6)
		w.put(0, 7)
		w.put(aot, 5)
		w.put(sfi, 4)
		w.put(channels, 4)
		w.put(0, 3+3+8+1+1)
	}
	for _, c := range []struct {
		name string
		el   []byte
		err  error
	}{
		{"no config yet", latmElement(block, 44100, 2, -1), errLATM},
		{"HE-AAC", edit(func(w *bitWriter) { config(w, 5, 4, 2, 0) }), ErrUnsupported},
		{"32 kHz", edit(func(w *bitWriter) { config(w, 2, 5, 2, 0) }), ErrUnsupported},
		{"5.1", edit(func(w *bitWriter) { config(w, 2, 4, 6, 0) }), ErrUnsupported},
		{"two frames", edit(func(w *bitWriter) { config(w, 2, 4, 2, 1) }), ErrUnsupported},
		{"cut short", latmElement(block, 44100, 2, 0)[:len(block)/2], errLATM},
		{"empty", nil, errLATM},
	} {
		d := NewDecoder()
		out := make([]int16, 2*FrameSamples)
		for i := range out {
			out[i] = 1
		}
		if _, err := d.DecodeLATM(c.el, out); err != c.err {
			t.Errorf("%s: %v, want %v", c.name, err, c.err)
		}
		for _, v := range out {
			if v != 0 {
				t.Errorf("%s: not silence", c.name)
				break
			}
		}
	}
	d := NewDecoder()
	if err := d.Configure(Config{32000, 2}); err != ErrUnsupported {
		t.Errorf("32 kHz configured: %v", err)
	}
	if _, err := d.Decode(block, make([]int16, 100)); err == nil {
		t.Error("short output taken")
	}
}

// Decoding allocates nothing.
func TestDecodeAllocs(t *testing.T) {
	if runtime.Compiler == "tinygo" {
		t.Skip("AllocsPerRun is Go's")
	}
	els := elements(t, "ff48")
	d := NewDecoder()
	out := make([]int16, 2*FrameSamples)
	i := 0
	if n := testing.AllocsPerRun(50, func() {
		d.DecodeLATM(els[i%len(els)], out)
		i++
	}); n != 0 {
		t.Errorf("%v allocations a frame", n)
	}
}

// BenchmarkDecode decodes stereo 44.1 kHz frames (long and short blocks,
// TNS, M/S); x-realtime is how many times faster than they play.
func BenchmarkDecode(b *testing.B) {
	els := elements(b, "enc44")
	d := NewDecoder()
	out := make([]int16, 2*FrameSamples)
	b.ReportAllocs()
	b.ResetTimer()
	start := time.Now()
	for i := 0; i < b.N; i++ {
		d.DecodeLATM(els[i%len(els)], out)
	}
	perFrame := time.Since(start).Seconds() / float64(b.N)
	b.ReportMetric(float64(FrameSamples)/44100/perFrame, "x-realtime")
}
