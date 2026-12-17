// SPDX-License-Identifier: BSD-3-Clause

package aac

// Huffman decoding. Each codebook is a lookup table on its next
// primaryBits bits, every entry holding the index and length of the
// codeword those bits start with; codewords longer than that go through a
// small second table for their prefix. The tables are generated
// (huffman_tables.go, from the codebooks in huffman_books_test.go) as one
// string, so a microcontroller keeps them in flash.

const primaryBits = 9

// An entry is index<<5 | length, in 16 bits (indexes go to 288, lengths to
// 19); length subMark points to a second table instead, its number in the
// index field. 0: no codeword starts with these bits.
const subMark = 31

type huffDecodeTable struct {
	maxLen  int
	primary int
	entry   string // little-endian uint16s
	sub     []huffSubTable
}

// huffSubTable decodes the codewords longer than primary that share one
// prefix, on their next bits bits.
type huffSubTable struct {
	bits  int
	entry string
}

// at is entry i of a table's string.
func at(s string, i uint32) uint16 { return uint16(s[2*i]) | uint16(s[2*i+1])<<8 }

// decode reads one codeword and returns its index, or -1.
func (t *huffDecodeTable) decode(r *bitReader) int {
	e := at(t.entry, r.peek(t.primary))
	if e&31 == subMark {
		sub := &t.sub[e>>5]
		bits := r.peek(t.primary + sub.bits)
		e = at(sub.entry, bits&(1<<sub.bits-1))
	}
	n := int(e & 31)
	if n == 0 {
		r.past = true
		return -1
	}
	r.skip(n)
	return int(e >> 5)
}

// huffTableFor is book bi's table over the generated literals: 0 the
// scalefactor codebook, 1-11 the spectral ones.
func huffTableFor(bi int) *huffDecodeTable {
	h := huffHeads[bi]
	t := &huffDecodeTable{maxLen: h[0], primary: h[1], entry: huffEntries[2*h[2] : 2*h[3]]}
	for _, s := range huffSubs[bi] {
		t.sub = append(t.sub, huffSubTable{bits: s[0], entry: huffEntries[2*s[1] : 2*s[2]]})
	}
	return t
}

var (
	sfTable       = huffTableFor(0)
	spectralTable = func() (t [12]*huffDecodeTable) {
		for i := 1; i <= 11; i++ {
			t[i] = huffTableFor(i)
		}
		return
	}()
)

// The spectral codebooks' shapes: values per codeword, signed or not, and
// the largest value a digit codes (LAV). A codeword's index counts the
// values' digits (value+LAV when signed) in mixed radix, the first value
// most significant. Codebook 11's digit 16 is an escape: the value is 16
// or more and follows as an escape_sequence.
type bookShape struct {
	dim    int
	signed bool
	lav    int
}

func (b bookShape) radix() int {
	if b.signed {
		return 2*b.lav + 1
	}
	return b.lav + 1
}

var bookShapes = [12]bookShape{
	1: {4, true, 1}, 2: {4, true, 1},
	3: {4, false, 2}, 4: {4, false, 2},
	5: {2, true, 4}, 6: {2, true, 4},
	7: {2, false, 7}, 8: {2, false, 7},
	9: {2, false, 12}, 10: {2, false, 12},
	11: {2, false, 16},
}

// Codebook numbers with a meaning of their own.
const (
	hcbZero       = 0  // all zeros
	hcbEsc        = 11 // escapes
	hcbNoise      = 13 // perceptual noise substitution
	hcbIntensity2 = 14 // intensity stereo, out of phase
	hcbIntensity  = 15 // intensity stereo, in phase
)

// sfDecode reads one scalefactor codeword: 0..120, 60 meaning no change.
func sfDecode(r *bitReader) int {
	if v := sfTable.decode(r); v >= 0 {
		return v
	}
	return 60
}

// spectralDecode reads the quantized values of one band (len(q) values)
// coded with codebook cb.
func spectralDecode(r *bitReader, cb int, q []int32) error {
	c := bookShapes[cb]
	t := spectralTable[cb]
	radix := c.radix()
	// Digits by a multiply with 2^20/radix instead of a division: a
	// Cortex-M0+ has no divide instruction. Exact for indexes up to 289
	// (codebook 11's largest) with every radix here (3 to 17).
	inv := uint32((1<<20 + radix - 1) / radix)
	dim := c.dim
	var vals [4]int32
	for i := 0; i+dim <= len(q); i += dim {
		idx := t.decode(r)
		if idx < 0 {
			return errSyntax
		}
		for k := dim - 1; k >= 0; k-- {
			quo := int(uint32(idx) * inv >> 20)
			digit := int32(idx - quo*radix)
			idx = quo
			if c.signed {
				digit -= int32(c.lav)
			}
			vals[k] = digit
		}
		if !c.signed {
			for k := 0; k < dim; k++ {
				if vals[k] != 0 && r.bits(1) == 1 {
					vals[k] = -vals[k]
				}
			}
		}
		if cb == hcbEsc {
			for k := 0; k < dim; k++ {
				a := vals[k]
				if a != 16 && a != -16 {
					continue
				}
				// escape_sequence: N ones, a zero, then N+4 bits; the
				// value is 2^(N+4) plus those bits.
				n := 0
				for r.bits(1) == 1 {
					if n++; n > 8 || r.over() {
						return errSyntax
					}
				}
				m := int32(1)<<(n+4) + int32(r.bits(n+4))
				if a < 0 {
					m = -m
				}
				vals[k] = m
			}
		}
		copy(q[i:i+dim], vals[:dim])
	}
	return nil
}
