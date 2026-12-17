// SPDX-License-Identifier: BSD-3-Clause

package aac

// The frame's shape (ISO/IEC 14496-3): a frame is one long block of 1024
// coefficients or eight short ones of 128, which keeps an attack's
// quantization noise in the few milliseconds around it.

// FrameSamples is how many samples per channel one frame decodes to.
const FrameSamples = 1024

const (
	longWindowLength  = 2 * FrameSamples
	shortWindowLength = 256
	shortCoefs        = shortWindowLength / 2
	shortWindows      = 8
	// shortStart is where the eight half-overlapped short windows begin in
	// the 2048-sample block: they span its middle 1152 samples.
	shortStart = (longWindowLength - (shortWindows+1)*shortCoefs) / 2 // 448
)

// window_sequence values.
const (
	onlyLongSequence   = 0
	longStartSequence  = 1
	eightShortSequence = 2
	longStopSequence   = 3
)

// longSWBOffsets are the long block's scalefactor bands at 44.1 and 48
// kHz (one table for both): 49 bands, band i from longSWBOffsets[i] up to
// longSWBOffsets[i+1].
var longSWBOffsets = []int{
	0, 4, 8, 12, 16, 20, 24, 28,
	32, 36, 40, 48, 56, 64, 72, 80,
	88, 96, 108, 120, 132, 144, 160, 176,
	196, 216, 240, 264, 292, 320, 352, 384,
	416, 448, 480, 512, 544, 576, 608, 640,
	672, 704, 736, 768, 800, 832, 864, 896,
	928, 1024,
}

const numLongSWB = 49

// shortSWBOffsets are the short window's 14 bands at 44.1 and 48 kHz.
var shortSWBOffsets = []int{0, 4, 8, 12, 16, 20, 28, 36, 44, 56, 68, 80, 96, 112, 128}

const numShortSWB = 14

// maxBands is the most bands a channel's layout has: eight groups of the
// short bands.
const maxBands = shortWindows * numShortSWB

// layout is how one channel's coefficients are laid out in a frame: its
// bands, as spans of one flat spectrum in the order the bitstream codes
// them. A long block's are its 49 scalefactor bands. A short block's
// windows are coded in groups sharing scalefactors: for each group, for
// each of the 14 bands, that band's coefficients in each of the group's
// windows in turn, so each (group, band) is one span too.
type layout struct {
	seq      int
	offsets  []int // len n+1
	n        int   // bands
	perGroup int   // bands per group
	groups   []int // windows in each group
	// sectLenBits, sectLenEsc: section_data()'s length field.
	sectLenBits, sectLenEsc int
}

func (l *layout) short() bool { return l.seq == eightShortSequence }

var oneGroup = []int{1}

var longLayouts = [4]*layout{
	onlyLongSequence:  {seq: onlyLongSequence, offsets: longSWBOffsets, n: numLongSWB, perGroup: numLongSWB, groups: oneGroup, sectLenBits: 5, sectLenEsc: 31},
	longStartSequence: {seq: longStartSequence, offsets: longSWBOffsets, n: numLongSWB, perGroup: numLongSWB, groups: oneGroup, sectLenBits: 5, sectLenEsc: 31},
	longStopSequence:  {seq: longStopSequence, offsets: longSWBOffsets, n: numLongSWB, perGroup: numLongSWB, groups: oneGroup, sectLenBits: 5, sectLenEsc: 31},
}

// shortSpace holds a short block's layout: each channel keeps its own, so
// nothing is allocated or shared between decoders.
type shortSpace struct {
	lay  layout
	offs [maxBands + 1]int
	grp  [shortWindows]int
}

// set makes sp's layout the short block's for grouping (bit 6-i set when
// window i+1 is in the same group as window i, scale_factor_grouping's
// order) and returns it.
func (sp *shortSpace) set(grouping uint32) *layout {
	l := &sp.lay
	l.seq, l.perGroup, l.sectLenBits, l.sectLenEsc = eightShortSequence, numShortSWB, 3, 7
	sp.grp[0] = 1
	ng := 1
	for i := 0; i < shortWindows-1; i++ {
		if grouping&(1<<(shortWindows-2-i)) != 0 {
			sp.grp[ng-1]++
		} else {
			sp.grp[ng] = 1
			ng++
		}
	}
	l.groups = sp.grp[:ng]
	n := 0
	sp.offs[0] = 0
	for _, wins := range l.groups {
		for b := 0; b < numShortSWB; b++ {
			sp.offs[n+1] = sp.offs[n] + (shortSWBOffsets[b+1]-shortSWBOffsets[b])*wins
			n++
		}
	}
	l.n = n
	l.offsets = sp.offs[:n+1]
	return l
}
