// SPDX-License-Identifier: BSD-3-Clause

package aac

import (
	"errors"
	"math"
	"math/bits"
)

// Config is a stream's format.
type Config struct {
	SampleRate int // 44100 or 48000
	Channels   int // 1 or 2
}

var (
	// ErrUnsupported means a stream this decoder can't decode: not AAC LC,
	// not 44.1 or 48 kHz, more than two channels, or LATM features A2DP
	// doesn't use.
	ErrUnsupported = errors.New("aac: not AAC LC at 44.1 or 48 kHz in one or two channels")

	errSyntax   = errors.New("aac: bad raw_data_block")
	errTool     = errors.New("aac: a tool AAC LC doesn't have (prediction, gain control or coupling)")
	errShortOut = errors.New("aac: output too short")
)

// Decoder decodes AAC LC in integers only, so it runs in real time on a
// processor without floating point (a Cortex-M0+), and allocates nothing
// per frame. Its output is within a couple of steps of a floating-point
// decoder's.
//
// Numbers: the spectrum is kept as int32 in units of 2^-fxF (it peaks
// around 2^25 in music); the transform normalises each block so its
// largest value is near 2^28 and halves at every FFT stage (block
// floating point), so nothing overflows and small blocks keep their
// precision; time-domain samples are int32 in units of 2^-fxT of an
// output step. Tables are Q31 (|x| < 1), Q28 or Q16; see fixed_tables.go.
type Decoder struct {
	cfg    Config
	tnsMax int // TNS_MAX_BANDS for long blocks at cfg.SampleRate
	latm   latm

	ch [2]decChannel
	// Each channel's quantized values, then, in place, its spectrum.
	q [2][FrameSamples]int32
	// The frame's channel pair, if it shares a window: its M/S bands.
	common    bool
	ms        [maxBands]bool
	msPresent bool
	noise     uint32 // PNS's random numbers

	overlap [2][FrameSamples]int32
	buf     [longWindowLength]int32
	re, im  [FrameSamples / 2]int32
}

// decChannel is one channel's state across frames.
type decChannel struct {
	prevShape int
	// this frame
	seq      int
	shape    int
	lay      *layout
	maxSFB   int
	cb       [maxBands]uint8
	sf       [maxBands]int
	tns      tnsData
	hasTNS   bool
	globalGn int
	short    shortSpace
}

// tnsData is one channel's TNS filters for one frame: up to 8 windows,
// each up to 3 filters (long) or 1 (short).
type tnsData struct {
	nFilt [shortWindows]int
	filt  [shortWindows][3]tnsFilt
}

type tnsFilt struct {
	length, order int
	down          bool
	half          int      // 1 << (coef_res + 2): 4 or 8
	coef          [20]int8 // quantized reflection coefficients
}

const (
	sfOffset         = 100 // a scalefactor of 100 is a gain of 1
	tnsMaxBandsShort = 14
)

// raw_data_block element IDs.
const (
	idSCE = 0
	idCPE = 1
	idLFE = 3
	idDSE = 4
	idFIL = 6
	idEnd = 7
)

const (
	fxF        = 3 // the spectrum's fraction bits
	fxT        = 8 // the time domain's
	fxLimit    = 1 << 30
	fxPow43Len = 1027 // up to 8206/8+1, for escaped values
)

// NewDecoder makes a decoder for 44.1 kHz until Configure, or an LATM
// element's StreamMuxConfig, says otherwise.
func NewDecoder() *Decoder {
	d := &Decoder{}
	d.noise = 1
	d.Configure(Config{SampleRate: 44100, Channels: 2})
	return d
}

// Configure sets the stream's format, for Decode. DecodeLATM sets it from
// the stream itself.
func (d *Decoder) Configure(c Config) error {
	switch {
	case c.Channels != 1 && c.Channels != 2:
		return ErrUnsupported
	case c.SampleRate == 44100:
		d.tnsMax = 42
	case c.SampleRate == 48000:
		d.tnsMax = 40
	default:
		return ErrUnsupported
	}
	d.cfg = c
	return nil
}

// Config is the stream's format: as configured, or as the last LATM
// element's StreamMuxConfig gave it.
func (d *Decoder) Config() Config { return d.cfg }

// Reset forgets the previous frame, as at the start of a stream.
func (d *Decoder) Reset() {
	d.overlap = [2][FrameSamples]int32{}
	d.ch[0].prevShape, d.ch[1].prevShape = 0, 0
}

// Decode decodes one raw_data_block (a frame with no transport around it)
// into out: FrameSamples interleaved stereo 16-bit samples (a mono stream
// goes to both channels). It returns the samples per channel written
// (FrameSamples), or an error, after which out holds silence.
func (d *Decoder) Decode(block []byte, out []int16) (int, error) {
	return d.decode(block, 0, 8*len(block), out)
}

// DecodeLATM decodes one LATM AudioMuxElement with muxConfigPresent = 1,
// as A2DP carries AAC (one frame an element, its StreamMuxConfig in it or
// in an earlier one), into out as Decode does.
func (d *Decoder) DecodeLATM(element []byte, out []int16) (int, error) {
	if len(out) < 2*FrameSamples {
		return 0, errShortOut
	}
	start, end, cfg, err := d.latm.payload(element)
	if err == nil && cfg != d.cfg {
		err = d.Configure(cfg)
	}
	if err != nil {
		clear(out[:2*FrameSamples])
		return FrameSamples, err
	}
	return d.decode(element, start, end, out)
}

// decode decodes the raw_data_block in bits start to end of b.
func (d *Decoder) decode(b []byte, start, end int, out []int16) (int, error) {
	if len(out) < 2*FrameSamples {
		return 0, errShortOut
	}
	n, err := d.parse(&bitReader{buf: b, pos: start, base: start, end: end})
	if err != nil {
		clear(out[:2*FrameSamples])
		return FrameSamples, err
	}
	for c := 0; c < n; c++ {
		d.dequant(c)
	}
	if d.common {
		d.stereo()
	}
	for c := 0; c < n; c++ {
		d.applyTNS(c)
	}
	d.synthesize(0, 0, out)
	if n == 1 {
		for i := 0; i < FrameSamples; i++ {
			out[2*i+1] = out[2*i]
		}
	} else {
		d.synthesize(1, 1, out)
	}
	return FrameSamples, nil
}

// parse reads the frame into d.ch and d.q. It returns the number of
// channels.
func (d *Decoder) parse(r *bitReader) (int, error) {
	channels := 0
	d.common = false
	for {
		id := r.bits(3)
		if r.over() {
			return 0, errSyntax
		}
		switch id {
		case idSCE, idLFE:
			if channels >= 2 {
				return 0, errSyntax
			}
			r.bits(4)
			if err := d.ics(r, channels, false); err != nil {
				return 0, err
			}
			channels++
		case idCPE:
			if channels != 0 {
				return 0, errSyntax
			}
			if err := d.cpe(r); err != nil {
				return 0, err
			}
			channels = 2
		case idDSE:
			r.bits(4)
			align := r.bits(1)
			n := r.bits(8)
			if n == 255 {
				n += r.bits(8)
			}
			if align == 1 {
				r.align()
			}
			r.skip(8 * int(n))
		case idFIL:
			n := r.bits(4)
			if n == 15 {
				n += r.bits(8) - 1
			}
			r.skip(8 * int(n))
		case idEnd:
			if channels == 0 || r.over() {
				return 0, errSyntax
			}
			return channels, nil
		default: // coupling, program config
			return 0, errTool
		}
		if r.over() {
			return 0, errSyntax
		}
	}
}

// icsInfo reads ics_info() into ch.
func (d *Decoder) icsInfo(r *bitReader, ch *decChannel) error {
	if r.bits(1) != 0 {
		return errSyntax
	}
	ch.seq = int(r.bits(2))
	ch.shape = int(r.bits(1))
	if ch.seq == eightShortSequence {
		ch.maxSFB = int(r.bits(4))
		if ch.maxSFB > numShortSWB {
			return errSyntax
		}
		ch.lay = ch.short.set(r.bits(7))
		return nil
	}
	ch.maxSFB = int(r.bits(6))
	if ch.maxSFB > numLongSWB {
		return errSyntax
	}
	if r.bits(1) != 0 {
		return errTool
	}
	ch.lay = longLayouts[ch.seq]
	return nil
}

func (d *Decoder) cpe(r *bitReader) error {
	r.bits(4)
	common := r.bits(1) == 1
	ms := &d.ms
	*ms = [maxBands]bool{}
	msMask := uint32(0)
	if common {
		if err := d.icsInfo(r, &d.ch[0]); err != nil {
			return err
		}
		c0 := &d.ch[0]
		d.ch[1].seq, d.ch[1].shape, d.ch[1].maxSFB, d.ch[1].lay = c0.seq, c0.shape, c0.maxSFB, c0.lay
		msMask = r.bits(2)
		switch msMask {
		case 1:
			for g := range c0.lay.groups {
				for b := 0; b < c0.maxSFB; b++ {
					ms[g*c0.lay.perGroup+b] = r.bits(1) == 1
				}
			}
		case 2:
			for i := range ms {
				ms[i] = true
			}
		case 3:
			return errSyntax
		}
	}
	for c := 0; c < 2; c++ {
		if err := d.ics(r, c, common); err != nil {
			return err
		}
	}
	d.common, d.msPresent = common, msMask != 0
	return nil
}

// ics reads individual_channel_stream() for channel c, leaving its
// quantized spectrum in d.q[c] and its side info in d.ch[c].
func (d *Decoder) ics(r *bitReader, c int, common bool) error {
	ch := &d.ch[c]
	ch.globalGn = int(r.bits(8))
	if !common {
		if err := d.icsInfo(r, ch); err != nil {
			return err
		}
	}
	lay := ch.lay
	// section_data()
	for g := range lay.groups {
		k := 0
		for k < ch.maxSFB {
			cb := uint8(r.bits(4))
			if cb == 12 {
				return errSyntax
			}
			n := 0
			for {
				inc := int(r.bits(lay.sectLenBits))
				n += inc
				if inc != lay.sectLenEsc || r.over() {
					break
				}
			}
			if n == 0 || k+n > ch.maxSFB {
				return errSyntax
			}
			for ; n > 0; n-- {
				ch.cb[g*lay.perGroup+k] = cb
				k++
			}
		}
		for b := ch.maxSFB; b < lay.perGroup; b++ {
			ch.cb[g*lay.perGroup+b] = hcbZero
		}
	}
	// scale_factor_data()
	sf, is, noise := ch.globalGn, 0, ch.globalGn-90
	firstNoise := true
	for g := range lay.groups {
		for b := 0; b < ch.maxSFB; b++ {
			i := g*lay.perGroup + b
			switch ch.cb[i] {
			case hcbZero:
				ch.sf[i] = 0
			case hcbIntensity, hcbIntensity2:
				is += sfDecode(r) - 60
				ch.sf[i] = is
			case hcbNoise:
				if firstNoise {
					noise += int(r.bits(9)) - 256
					firstNoise = false
				} else {
					noise += sfDecode(r) - 60
				}
				ch.sf[i] = noise
			default:
				sf += sfDecode(r) - 60
				if sf < 0 || sf > 255 {
					return errSyntax
				}
				ch.sf[i] = sf
			}
		}
	}
	// pulse_data()
	type pulse struct{ off, amp int }
	var pulses [4]pulse
	npulse, pulseStart := 0, 0
	if r.bits(1) == 1 {
		if lay.short() {
			return errSyntax
		}
		npulse = int(r.bits(2)) + 1
		pulseStart = int(r.bits(6))
		if pulseStart >= numLongSWB {
			return errSyntax
		}
		for p := 0; p < npulse; p++ {
			pulses[p] = pulse{int(r.bits(5)), int(r.bits(4))}
		}
	}
	// tns_data()
	ch.hasTNS = r.bits(1) == 1
	if ch.hasTNS {
		if err := d.tnsData(r, ch); err != nil {
			return err
		}
	}
	if r.bits(1) != 0 { // gain_control_data_present
		return errTool
	}
	// spectral_data()
	q := &d.q[c]
	*q = [FrameSamples]int32{}
	for g := range lay.groups {
		for b := 0; b < ch.maxSFB; b++ {
			i := g*lay.perGroup + b
			cb := ch.cb[i]
			lo, hi := lay.offsets[i], lay.offsets[i+1]
			if cb == hcbZero || cb >= hcbNoise {
				continue
			}
			if err := spectralDecode(r, int(cb), q[lo:hi]); err != nil {
				return err
			}
		}
	}
	if r.over() {
		return errSyntax
	}
	if npulse > 0 {
		k := longSWBOffsets[pulseStart]
		for p := 0; p < npulse; p++ {
			k += pulses[p].off
			if k >= FrameSamples {
				return errSyntax
			}
			if q[k] > 0 {
				q[k] += int32(pulses[p].amp)
			} else {
				q[k] -= int32(pulses[p].amp)
			}
		}
	}
	return nil
}

func (d *Decoder) tnsData(r *bitReader, ch *decChannel) error {
	wins, nBits, lenBits, ordBits := 1, 2, 6, 5
	if ch.lay.short() {
		wins, nBits, lenBits, ordBits = shortWindows, 1, 4, 3
	}
	for w := 0; w < wins; w++ {
		n := int(r.bits(nBits))
		ch.tns.nFilt[w] = n
		if n == 0 {
			continue
		}
		res := int(r.bits(1)) + 3 // coef_res + 3
		half := 1 << (res - 1)
		for f := 0; f < n; f++ {
			t := &ch.tns.filt[w][f]
			t.length = int(r.bits(lenBits))
			t.order = int(r.bits(ordBits))
			if t.order == 0 {
				continue
			}
			if t.order > len(t.coef) {
				return errSyntax
			}
			t.down = r.bits(1) == 1
			t.half = half
			width := res - int(r.bits(1))
			for i := 0; i < t.order; i++ {
				v := int(r.bits(width))
				if v >= 1<<(width-1) {
					v -= 1 << width
				}
				t.coef[i] = int8(v)
			}
		}
	}
	return nil
}

// clamp keeps v within the spectrum's range.
func clamp(v int64) int32 {
	if v > fxLimit {
		return fxLimit
	}
	if v < -fxLimit {
		return -fxLimit
	}
	return int32(v)
}

// shiftRound is v * 2^-sh, rounded; sh may be negative.
func shiftRound(v int64, sh int) int64 {
	switch {
	case sh >= 63:
		return 0
	case sh > 0:
		return (v + 1<<(sh-1)) >> sh
	case sh < -32:
		if v > 0 {
			return math.MaxInt32
		} else if v < 0 {
			return math.MinInt32
		}
		return 0
	}
	return v << -sh
}

// fxPow43v is |q|^(4/3), Q16; past the table, it interpolates between
// entries for q/8 (times 16).
func fxPow43v(a int32) int64 {
	if a < FrameSamples+1 {
		return int64(fxPow43[a])
	}
	i, f := a>>3, int64(a&7)
	if int(i)+1 >= fxPow43Len {
		i, f = fxPow43Len-2, 8
	}
	return 2 * (int64(fxPow43[i])*(8-f) + int64(fxPow43[i+1])*f)
}

// scale is 2^(e4/4) as a Q28 mantissa and a shift to take off a product
// with it: v*2^(e4/4) = v*mant >> sh.
func scale(e4, sh int) (mant int64, shift int) {
	return int64(fxMant[e4&3]), sh + 28 - (e4 >> 2)
}

// dequant turns channel c's quantized values into its spectrum, in
// place: sign(q)*|q|^(4/3)*2^((sf-100)/4), in units of 2^-fxF. Noise
// bands get their noise; intensity bands are left for stereo.
func (d *Decoder) dequant(c int) {
	ch := &d.ch[c]
	lay := ch.lay
	spec := &d.q[c]
	for g := range lay.groups {
		for b := 0; b < lay.perGroup; b++ {
			i := g*lay.perGroup + b
			lo, hi := lay.offsets[i], lay.offsets[i+1]
			cb := ch.cb[i]
			switch {
			case b >= ch.maxSFB || cb == hcbZero:
				for k := lo; k < hi; k++ {
					spec[k] = 0
				}
			case cb == hcbIntensity || cb == hcbIntensity2:
				// Made from the other channel in stereo.
			case cb == hcbNoise:
				// Rare in music over Bluetooth: in floating point.
				var e float64
				for k := lo; k < hi; k++ {
					d.noise = d.noise*1664525 + 1013904223
					spec[k] = int32(d.noise)
					e += float64(spec[k]) * float64(spec[k])
				}
				var s float64
				if e > 0 {
					s = math.Pow(2, 0.25*float64(ch.sf[i])+fxF) / math.Sqrt(e)
				}
				for k := lo; k < hi; k++ {
					spec[k] = clamp(int64(math.Round(float64(spec[k]) * s)))
				}
			default:
				mant, sh := scale(ch.sf[i]-sfOffset, 16-fxF)
				for k := lo; k < hi; k++ {
					v := spec[k]
					if v == 0 {
						continue
					}
					a := v
					if a < 0 {
						a = -a
					}
					m := clamp(shiftRound(fxPow43v(a)*mant, sh))
					if v < 0 {
						m = -m
					}
					spec[k] = m
				}
			}
		}
	}
}

// stereo applies M/S and intensity stereo to a common-window pair.
func (d *Decoder) stereo() {
	l, r := &d.q[0], &d.q[1]
	c0, c1 := &d.ch[0], &d.ch[1]
	lay := c0.lay
	for g := range lay.groups {
		for b := 0; b < c0.maxSFB; b++ {
			i := g*lay.perGroup + b
			lo, hi := lay.offsets[i], lay.offsets[i+1]
			switch cb := c1.cb[i]; {
			case cb == hcbIntensity || cb == hcbIntensity2:
				mant, sh := scale(-c1.sf[i], 0)
				if cb == hcbIntensity2 != (d.msPresent && d.ms[i]) {
					mant = -mant
				}
				for k := lo; k < hi; k++ {
					r[k] = clamp(shiftRound(int64(l[k])*mant, sh))
				}
			case d.msPresent && d.ms[i] && cb != hcbNoise && c0.cb[i] != hcbNoise:
				for k := lo; k < hi; k++ {
					m, s := int64(l[k]), int64(r[k])
					l[k], r[k] = clamp(m+s), clamp(m-s)
				}
			}
		}
	}
}

// applyTNS runs channel c's TNS synthesis filters over its spectrum, up
// to TNS_MAX_BANDS.
func (d *Decoder) applyTNS(c int) {
	ch := &d.ch[c]
	if !ch.hasTNS {
		return
	}
	spec := d.q[c][:]
	if !ch.lay.short() {
		fxTNSWindow(ch, 0, spec, longSWBOffsets, numLongSWB, d.tnsMax)
		return
	}
	// Short windows: the spectrum is in grouped order; filter each
	// window's own coefficients, gathered.
	var win [shortCoefs]int32
	for w := 0; w < shortWindows; w++ {
		if ch.tns.nFilt[w] == 0 {
			continue
		}
		shortWindow(ch.lay, w, spec, &win, false)
		fxTNSWindow(ch, w, win[:], shortSWBOffsets, numShortSWB, tnsMaxBandsShort)
		shortWindow(ch.lay, w, spec, &win, true)
	}
}

func fxTNSWindow(ch *decChannel, w int, spec []int32, offsets []int, nSWB, maxBands int) {
	top := nSWB
	limit := min(maxBands, ch.maxSFB)
	for f := 0; f < ch.tns.nFilt[w]; f++ {
		t := &ch.tns.filt[w][f]
		bottom := max(top-t.length, 0)
		start, end := offsets[min(bottom, limit)], offsets[min(top, limit)]
		top = bottom
		if t.order == 0 || end <= start {
			continue
		}
		var k [20]int32
		row := 16 * (t.half / 8)
		for i, v := range t.coef[:t.order] {
			k[i] = fxTNS[row+int(v)+8]
		}
		fxTNSSynthesis(spec[start:end], k[:t.order], t.down)
	}
}

// fxTNSSynthesis runs the all-pole lattice filter that undoes an
// encoder's TNS (prediction-error) filter, in place, down the band if
// down. k are the reflection coefficients, Q31.
func fxTNSSynthesis(x []int32, k []int32, down bool) {
	order := len(k)
	// The lattice works with 16-bit coefficients (each |k| < 1 still),
	// so its 2*order multiplies are m15s, not 64-bit ones.
	var k15 [20]int32
	for m := 0; m < order; m++ {
		k15[m] = q15(k[m])
	}
	var f, b [21]int32 // b: the previous sample's backward errors
	n := len(x)
	for j := 0; j < n; j++ {
		i := j
		if down {
			i = n - 1 - j
		}
		f[order] = x[i]
		for m := order; m >= 1; m-- {
			f[m-1] = f[m] - m15(b[m-1], k15[m-1])
		}
		for m := order; m >= 1; m-- {
			b[m] = m15(f[m-1], k15[m-1]) + b[m-1]
		}
		b[0] = f[0]
		x[i] = f[0]
	}
}

// imdct writes the IMDCT of X (n = 1024 or 128 values, units 2^-fxF)
// into out (2n), times 1/n as the filterbank wants it, in units of
// 2^-fxT.
//
// The transform: the IMDCT is the transpose of the MDCT, whose kernel
// cos((pi/n)(i+n0)(k+1/2)), n0 = (n+1)/2, folds the 2n inputs into a
// DCT-IV of length n; the DCT-IV is computed with an n/2-point complex
// FFT between a pre-twiddle exp(-i*pi*j/n) and a post-twiddle
// exp(-i*pi*(k+1/4)/n).
func (d *Decoder) imdct(out, X []int32) {
	n := len(X)
	m := n / 2
	pre, post, stride := fxPre1024[:], fxPost1024[:], 1
	if n == shortCoefs {
		pre, post, stride = fxPre128[:], fxPost128[:], FrameSamples/shortCoefs
	}
	var peak uint32
	for _, v := range X {
		if v < 0 {
			v = -v
		}
		peak |= uint32(v)
	}
	if peak == 0 {
		for i := range out[:2*n] {
			out[i] = 0
		}
		return
	}
	// Normalise so the largest value is below 2^28: the twiddles grow a
	// value by up to sqrt 2, and each FFT stage halves.
	s := 28 - bits.Len32(peak)
	re, im := d.re[:m], d.im[:m]
	logM := bits.TrailingZeros(uint(m))
	// Every multiply below is a Q31 factor taken at 16 bits (q15) times a
	// value below 2^30, done as two 32-bit multiplies (m15): a Cortex-M0+
	// has no 32x32->64 multiply.
	for j := 0; j < m; j++ {
		var tr, ti int32
		if s >= 0 {
			tr, ti = X[2*j]<<s, X[n-1-2*j]<<s
		} else { // values of 2^28 and more: bad input
			tr = int32(shiftRound(int64(X[2*j]), -s))
			ti = int32(shiftRound(int64(X[n-1-2*j]), -s))
		}
		cr, ci := q15(pre[2*j]), q15(pre[2*j+1])
		r := bits.Reverse16(uint16(j)) >> (16 - logM)
		re[r] = m15(tr, cr) - m15(ti, ci)
		im[r] = m15(tr, ci) + m15(ti, cr)
	}
	// FFT, radix 2, halving at each stage; the first butterfly of each
	// group has twiddle 1 and no multiplies.
	for size := 2; size <= m; size <<= 1 {
		half := size >> 1
		step := m / size * stride
		for start := 0; start < m; start += size {
			a, b := start, start+half
			ar, ai, tr, ti := re[a], im[a], re[b], im[b]
			re[b], im[b] = (ar-tr)>>1, (ai-ti)>>1
			re[a], im[a] = (ar+tr)>>1, (ai+ti)>>1
			for j := 1; j < half; j++ {
				wr, wi := int32(tw15[2*j*step]), int32(tw15[2*j*step+1])
				a, b := start+j, start+j+half
				xr, xi := re[b], im[b]
				tr := m15(xr, wr) - m15(xi, wi)
				ti := m15(xr, wi) + m15(xi, wr)
				ar, ai := re[a], im[a]
				re[b], im[b] = (ar-tr)>>1, (ai-ti)>>1
				re[a], im[a] = (ar+tr)>>1, (ai+ti)>>1
			}
		}
	}
	// The post-twiddle gives the DCT-IV u (over m, scaled by 2^s) at 2k
	// and n-1-2k; each goes straight to its places in out (the transpose
	// of the MDCT's folding): out = u*m/n * 2^(fxT-s-fxF).
	sh := s + fxF + 1 - fxT
	for k := 0; k < m; k++ {
		cr, ci := q15(post[2*k]), q15(post[2*k+1])
		zr, zi := re[k], im[k]
		fxPut(out, 2*k, m15(zr, cr)-m15(zi, ci), sh)
		fxPut(out, n-1-2*k, -(m15(zr, ci) + m15(zi, cr)), sh)
	}
}

// tw15 is fxTwiddle at Q15, in RAM: the FFT reads it with strides that
// miss a small flash cache (2 KB).
var tw15 = func() (t [len(fxTwiddle)]int16) {
	for i, w := range fxTwiddle {
		t[i] = int16(q15(w))
	}
	return
}()

// q15 is a Q31 factor rounded to 16 bits (Q15), clamped so that 1.0
// stays representable as 32767/32768.
func q15(w int32) int32 { return min(w>>16+(w>>15)&1, 32767) }

// m15 is x*w>>15 for |x| < 2^31 and a Q15 w, from two 32-bit multiplies:
// x = hi*2^16 + lo, lo unsigned. Both products fit 32 bits.
func m15(x, w int32) int32 {
	hi, lo := x>>16, x&0xffff
	return hi*w*2 + (lo*w+1<<14)>>15
}

// mulw is x times a Q31 w taken at Q15, by m15.
func mulw(x, w int32) int32 { return m15(x, q15(w)) }

// fxPut puts u[i] (v, before its shift) at its places in an IMDCT's
// output of len(out) = 2n.
func fxPut(out []int32, i int, v int32, sh int) {
	n := len(out) / 2
	h := n / 2
	var x int32
	switch {
	case sh > 0 && sh < 31 && v < 1<<30 && v > -(1<<30):
		x = (v + 1<<(sh-1)) >> sh
	case sh > 0:
		x = int32((int64(v) + 1<<(sh-1)) >> sh)
	case sh == 0:
		x = v
	default:
		x = int32(max(min(int64(v)<<-sh, math.MaxInt32), math.MinInt32))
	}
	if i < h {
		out[n+h-1-i] = -x
		out[n+h+i] = -x
	} else {
		j := i - h
		out[j] = x
		out[n-1-j] = -x
	}
}

// fxLong and fxShort are the long and short windows of a shape (0
// sine, 1 Kaiser-Bessel-derived) at i, from the tables of their rising
// halves. The tables are indexed directly, never sliced, so they stay in
// flash.
func fxLong(shape, i int) int32 {
	if i >= FrameSamples {
		i = longWindowLength - 1 - i
	}
	if shape&1 == 1 {
		return fxKBDLong[i]
	}
	return fxSineLong[i]
}

func fxShort(shape, i int) int32 {
	if i >= shortCoefs {
		i = shortWindowLength - 1 - i
	}
	if shape&1 == 1 {
		return fxKBDShort[i]
	}
	return fxSineShort[i]
}

// shortWindow copies short window w's 128 coefficients out of a short
// block's grouped spectrum into win, or back if back.
func shortWindow(l *layout, w int, spec []int32, win *[shortCoefs]int32, back bool) {
	pos, w0 := 0, 0
	for _, wins := range l.groups {
		if w < w0 || w >= w0+wins {
			pos += wins * shortCoefs
			w0 += wins
			continue
		}
		for b := 0; b < numShortSWB; b++ {
			lo, hi := shortSWBOffsets[b], shortSWBOffsets[b+1]
			at := pos + (w-w0)*(hi-lo)
			if back {
				copy(spec[at:at+hi-lo], win[lo:hi])
			} else {
				copy(win[lo:hi], spec[at:at+hi-lo])
			}
			pos += wins * (hi - lo)
		}
		return
	}
}

// synthesize runs channel src's filterbank (IMDCT, window, overlap-add)
// and writes it as output channel c of out.
func (d *Decoder) synthesize(src, c int, out []int16) {
	ch := &d.ch[src]
	buf := d.buf[:]
	prev, cur := ch.prevShape, ch.shape
	if ch.seq != eightShortSequence {
		d.imdct(buf, d.q[src][:])
		switch ch.seq {
		case onlyLongSequence:
			for i := 0; i < FrameSamples; i++ {
				buf[i] = mulw(buf[i], fxLong(prev, i))
				buf[FrameSamples+i] = mulw(buf[FrameSamples+i], fxLong(cur, FrameSamples+i))
			}
		case longStartSequence:
			for i := 0; i < FrameSamples; i++ {
				buf[i] = mulw(buf[i], fxLong(prev, i))
			}
			for i := 0; i < shortCoefs; i++ {
				buf[FrameSamples+shortStart+i] = mulw(buf[FrameSamples+shortStart+i], fxShort(cur, shortCoefs+i))
			}
			for i := FrameSamples + shortStart + shortCoefs; i < longWindowLength; i++ {
				buf[i] = 0
			}
		case longStopSequence:
			for i := 0; i < shortStart; i++ {
				buf[i] = 0
			}
			for i := 0; i < shortCoefs; i++ {
				buf[shortStart+i] = mulw(buf[shortStart+i], fxShort(prev, i))
			}
			for i := 0; i < FrameSamples; i++ {
				buf[FrameSamples+i] = mulw(buf[FrameSamples+i], fxLong(cur, FrameSamples+i))
			}
		}
	} else {
		for i := range buf {
			buf[i] = 0
		}
		var w256 [shortWindowLength]int32
		var coefs [shortCoefs]int32
		spec := d.q[src][:]
		for w := 0; w < shortWindows; w++ {
			shortWindow(ch.lay, w, spec, &coefs, false)
			d.imdct(w256[:], coefs[:])
			left := ch.shape
			if w == 0 {
				left = ch.prevShape
			}
			at := shortStart + w*shortCoefs
			for i := 0; i < shortCoefs; i++ {
				buf[at+i] += mulw(w256[i], fxShort(left, i))
				buf[at+shortCoefs+i] += mulw(w256[shortCoefs+i], fxShort(ch.shape, shortCoefs+i))
			}
		}
	}
	ov := &d.overlap[src]
	for i := 0; i < FrameSamples; i++ {
		v := (int64(buf[i]) + int64(ov[i]) + 1<<(fxT-1)) >> fxT
		ov[i] = buf[FrameSamples+i]
		switch {
		case v >= 32767:
			out[2*i+c] = 32767
		case v <= -32768:
			out[2*i+c] = -32768
		default:
			out[2*i+c] = int16(v)
		}
	}
	ch.prevShape = ch.shape
}

// bitReader reads bits most significant first, from bit base up to bit
// end of buf; reading past the end yields zeros and sets past.
type bitReader struct {
	buf       []byte
	pos       int // in bits
	base, end int
	past      bool
}

func (r *bitReader) bits(n int) uint32 {
	if n == 0 {
		return 0
	}
	byteAt := r.pos >> 3
	if n <= 25 && r.pos+n <= r.end && byteAt+4 <= len(r.buf) {
		// The 32 bits from byteAt hold all n (n + up to 7 used <= 32).
		w := uint32(r.buf[byteAt])<<24 | uint32(r.buf[byteAt+1])<<16 | uint32(r.buf[byteAt+2])<<8 | uint32(r.buf[byteAt+3])
		v := w << uint(r.pos&7) >> uint(32-n)
		r.pos += n
		return v
	}
	var v uint32
	for n > 0 {
		if r.pos >= r.end {
			r.past = true
			v <<= uint(n)
			r.pos += n
			return v
		}
		used := r.pos & 7
		take := min(8-used, n, r.end-r.pos)
		b := uint32(r.buf[r.pos>>3]>>(8-used-take)) & (1<<take - 1)
		v = v<<take | b
		n -= take
		r.pos += take
	}
	return v
}

func (r *bitReader) skip(n int) {
	r.pos += n
	if r.pos > r.end {
		r.past = true
	}
}

// align moves to the next byte boundary, counted from base.
func (r *bitReader) align() { r.pos = r.base + (r.pos-r.base+7)&^7 }

func (r *bitReader) over() bool { return r.past }

// peek returns the next n (<= 25) bits without moving.
func (r *bitReader) peek(n int) uint32 {
	save, past := r.pos, r.past
	v := r.bits(n)
	r.pos, r.past = save, past
	return v
}
