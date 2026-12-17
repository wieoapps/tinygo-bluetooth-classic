// SPDX-License-Identifier: BSD-3-Clause

package aac

import "errors"

// A2DP carries AAC as LATM (ISO/IEC 14496-3, 1.7.3; RFC 3016): each RTP
// payload one AudioMuxElement with muxConfigPresent = 1, whose
// StreamMuxConfig says what the frames are, either in that element or
// in an earlier one (useSameStreamMux). The elements here have one
// program, one layer and one frame each, of variable length: what A2DP
// sources send.

var errLATM = errors.New("aac: bad LATM AudioMuxElement")

// latm is what an AudioMuxElement needs from the last StreamMuxConfig.
type latm struct {
	have bool
	cfg  Config
}

// payload reads one AudioMuxElement and returns where its frame (a
// raw_data_block) lies in element, in bits, and the stream's format.
func (l *latm) payload(element []byte) (start, end int, cfg Config, err error) {
	r := &bitReader{buf: element, end: 8 * len(element)}
	if r.bits(1) == 0 { // useSameStreamMux
		if err := l.streamMuxConfig(r); err != nil {
			l.have = false
			return 0, 0, Config{}, err
		}
	} else if !l.have {
		return 0, 0, Config{}, errLATM // no config yet
	}
	// PayloadLengthInfo: frameLengthType 0, so bytes as 255s and a rest.
	n := 0
	for {
		b := int(r.bits(8))
		n += b
		if b != 255 || r.over() {
			break
		}
	}
	start = r.pos
	end = start + 8*n
	if r.over() || n == 0 || end > 8*len(element) {
		return 0, 0, Config{}, errLATM
	}
	return start, end, l.cfg, nil
}

// streamMuxConfig reads a StreamMuxConfig.
func (l *latm) streamMuxConfig(r *bitReader) error {
	version := r.bits(1)
	if version == 1 && r.bits(1) != 0 { // audioMuxVersionA
		return ErrUnsupported
	}
	if version == 1 {
		latmValue(r) // taraBufferFullness
	}
	r.bits(1)           // allStreamsSameTimeFraming
	if r.bits(6) != 0 { // numSubFrames
		return ErrUnsupported // more than one frame an element
	}
	if r.bits(4) != 0 || r.bits(3) != 0 { // numProgram, numLayer
		return ErrUnsupported
	}
	if version == 0 {
		cfg, err := audioSpecificConfig(r)
		if err != nil {
			return err
		}
		l.cfg = cfg
	} else {
		// ascLen, then the AudioSpecificConfig and fill bits up to it.
		n := int(latmValue(r))
		at := r.pos
		cfg, err := audioSpecificConfig(r)
		if err != nil {
			return err
		}
		used := r.pos - at
		if used > n {
			return errLATM
		}
		r.skip(n - used)
		l.cfg = cfg
	}
	if r.bits(3) != 0 { // frameLengthType: 0, lengths in each element
		return ErrUnsupported
	}
	r.bits(8) // latmBufferFullness
	// The other data, if any, follows the frame: its length isn't needed.
	if r.bits(1) == 1 { // otherDataPresent
		if version == 1 {
			latmValue(r) // otherDataLenBits
		} else {
			for r.bits(1) == 1 && !r.over() { // otherDataLenEsc
				r.bits(8)
			}
			r.bits(8)
		}
	}
	if r.bits(1) == 1 { // crcCheckPresent
		r.bits(8) // crcCheckSum
	}
	if r.over() {
		return errLATM
	}
	l.have = true
	return nil
}

// latmValue reads LatmGetValue(): a byte count less one, then the bytes.
func latmValue(r *bitReader) uint32 {
	n := r.bits(2)
	var v uint32
	for i := uint32(0); i <= n; i++ {
		v = v<<8 | r.bits(8)
	}
	return v
}

// sampleRates are samplingFrequencyIndex's rates.
var sampleRates = [13]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

// audioSpecificConfig reads an AudioSpecificConfig for AAC LC with its
// GASpecificConfig.
func audioSpecificConfig(r *bitReader) (Config, error) {
	aot := r.bits(5)
	if aot == 31 {
		aot = 32 + r.bits(6)
	}
	var rate int
	if i := r.bits(4); i == 15 {
		rate = int(r.bits(24))
	} else if int(i) < len(sampleRates) {
		rate = sampleRates[i]
	}
	channels := int(r.bits(4))
	if r.over() {
		return Config{}, errLATM
	}
	if aot != 2 || (rate != 44100 && rate != 48000) || channels < 1 || channels > 2 {
		return Config{}, ErrUnsupported
	}
	// GASpecificConfig
	if r.bits(1) != 0 { // frameLengthFlag: 960-sample frames
		return Config{}, ErrUnsupported
	}
	if r.bits(1) == 1 { // dependsOnCoreCoder
		r.bits(14) // coreCoderDelay
	}
	if r.bits(1) == 1 { // extensionFlag (extensionFlag3 for AAC LC)
		r.bits(1)
	}
	return Config{SampleRate: rate, Channels: channels}, nil
}
