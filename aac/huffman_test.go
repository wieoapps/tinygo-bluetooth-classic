// SPDX-License-Identifier: BSD-3-Clause

package aac

import (
	"bytes"
	"fmt"
	"go/format"
	"os"
	"runtime"
	"strings"
	"testing"
)

// allBooks are the codebooks with a decode table: 0 is the scalefactor
// codebook, 1-11 the spectral ones.
func allBooks() []*codebook {
	books := []*codebook{scalefactorBook}
	for i := 1; i <= 11; i++ {
		books = append(books, spectralBooks[i])
	}
	return books
}

// Each codebook has radix^dim codewords.
func TestCodebookSizes(t *testing.T) {
	for bi, c := range allBooks() {
		want := 1
		for i := 0; i < c.dim; i++ {
			want *= c.radix()
		}
		if len(c.codes) != want || len(c.bits) != want {
			t.Errorf("book %d: %d codes, %d lengths, want %d", bi, len(c.codes), len(c.bits), want)
		}
	}
}

// Each codebook is a Huffman code: no codeword is a prefix of another, and
// the lengths fill the code space exactly (Kraft sum 1).
func TestCodebooksPrefixFreeAndComplete(t *testing.T) {
	for bi, c := range allBooks() {
		var kraft float64
		for i := range c.codes {
			if c.codes[i]>>c.bits[i] != 0 {
				t.Fatalf("book %d index %d: codeword wider than %d bits", bi, i, c.bits[i])
			}
			kraft += 1 / float64(uint64(1)<<c.bits[i])
			for j := range c.codes {
				if i == j || c.bits[j] < c.bits[i] {
					continue
				}
				if c.codes[j]>>(c.bits[j]-c.bits[i]) == c.codes[i] {
					t.Fatalf("book %d: codeword %d is a prefix of %d", bi, i, j)
				}
			}
		}
		if kraft != 1 {
			t.Errorf("book %d: Kraft sum %v", bi, kraft)
		}
	}
}

// bitWriter packs bits most significant first (tests only).
type bitWriter struct {
	buf []byte
	n   int // bits
}

func (w *bitWriter) put(v uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.buf = append(w.buf, 0)
		}
		if v>>i&1 == 1 {
			w.buf[len(w.buf)-1] |= 0x80 >> (w.n % 8)
		}
		w.n++
	}
}

// Every codeword of every book decodes to its index through the
// generated tables, and spectral codewords to their values.
func TestHuffmanRoundTrip(t *testing.T) {
	for bi, c := range allBooks() {
		var w bitWriter
		for i := range c.codes {
			w.put(c.codes[i], int(c.bits[i]))
		}
		w.put(0, 32) // padding for the lookahead
		r := &bitReader{buf: w.buf, end: w.n}
		table := huffTableFor(bi)
		for i := range c.codes {
			if got := table.decode(r); got != i {
				t.Fatalf("book %d: codeword %d decodes as %d", bi, i, got)
			}
		}
	}
	// Values: book 5 (signed pairs) and 11 (unsigned, with escapes).
	for _, cb := range []int{5, 11} {
		c := spectralBooks[cb]
		var w bitWriter
		vals := []int32{-4, 3, 0, -1}
		if cb == 11 {
			vals = []int32{15, -2, 16, -300, 8191, 0}
		}
		for i := 0; i < len(vals); i += 2 {
			idx, a, b := 0, vals[i], vals[i+1]
			digit := func(v int32) int {
				if c.signed {
					return int(v) + c.lav
				}
				return int(min(max(v, -v), 16))
			}
			idx = digit(a)*c.radix() + digit(b)
			w.put(c.codes[idx], int(c.bits[idx]))
			if !c.signed {
				for _, v := range []int32{a, b} {
					if v != 0 {
						w.put(uint32(boolBit(v < 0)), 1)
					}
				}
				for _, v := range []int32{a, b} {
					if v = max(v, -v); v >= 16 {
						// escape_sequence: N ones, a zero, N+4 bits.
						n := 0
						for v>>(n+5) != 0 {
							n++
						}
						w.put(1<<(n+1)-2, n+1)
						w.put(uint32(v-1<<(n+4)), n+4)
					}
				}
			}
		}
		w.put(0, 32)
		got := make([]int32, len(vals))
		if err := spectralDecode(&bitReader{buf: w.buf, end: w.n}, cb, got); err != nil {
			t.Fatal(err)
		}
		for i := range vals {
			if got[i] != vals[i] {
				t.Fatalf("book %d: %v, want %v", cb, got, vals)
			}
		}
	}
}

func boolBit(b bool) int {
	if b {
		return 1
	}
	return 0
}

// newHuffDecodeTable builds book c's two-level decode table.
func newHuffDecodeTable(c *codebook) *huffDecodeTable {
	t := &huffDecodeTable{}
	var subs [][]uint16
	var subBits []int
	for _, b := range c.bits {
		t.maxLen = max(t.maxLen, int(b))
	}
	t.primary = min(t.maxLen, primaryBits)
	entry := make([]uint16, 1<<t.primary)
	// Each second table is as deep as the longest codeword under its
	// prefix.
	deepest := map[uint32]int{}
	for idx, code := range c.codes {
		if n := int(c.bits[idx]); n > t.primary {
			p := code >> (n - t.primary)
			deepest[p] = max(deepest[p], n-t.primary)
		}
	}
	for idx, code := range c.codes {
		n := int(c.bits[idx])
		if n <= t.primary {
			lo := code << (t.primary - n)
			for i := uint32(0); i < 1<<(t.primary-n); i++ {
				entry[lo+i] = uint16(idx)<<5 | uint16(n)
			}
			continue
		}
		prefix := code >> (n - t.primary)
		e := entry[prefix]
		if e&31 != subMark {
			e = uint16(len(subs))<<5 | subMark
			entry[prefix] = e
			d := deepest[prefix]
			subs = append(subs, make([]uint16, 1<<d))
			subBits = append(subBits, d)
		}
		si := e >> 5
		k := n - t.primary // this codeword's bits after the prefix
		lo := (code & (1<<k - 1)) << (subBits[si] - k)
		for i := uint32(0); i < 1<<(subBits[si]-k); i++ {
			subs[si][lo+i] = uint16(idx)<<5 | uint16(n)
		}
	}
	t.entry = u16s(entry)
	for i, sub := range subs {
		t.sub = append(t.sub, huffSubTable{bits: subBits[i], entry: u16s(sub)})
	}
	return t
}

// u16s packs entries into a table's string.
func u16s(v []uint16) string {
	b := make([]byte, 2*len(v))
	for i, x := range v {
		b[2*i], b[2*i+1] = byte(x), byte(x>>8)
	}
	return string(b)
}

// huffTablesSource is huffman_tables.go as the codebooks make it.
func huffTablesSource(t *testing.T) []byte {
	var b bytes.Buffer
	b.WriteString("// SPDX-License-Identifier: BSD-3-Clause\n\n// Code generated by TestGenerateTables; DO NOT EDIT.\n\npackage aac\n\n")
	var all string
	var subs, heads []string
	for bi, c := range allBooks() {
		ht := newHuffDecodeTable(c)
		off := len(all) / 2
		all += ht.entry
		var ss []string
		for _, s := range ht.sub {
			ss = append(ss, fmt.Sprintf("{%d, %d, %d}", s.bits, len(all)/2, (len(all)+len(s.entry))/2))
			all += s.entry
		}
		subs = append(subs, fmt.Sprintf("{%s}", strings.Join(ss, ", ")))
		heads = append(heads, fmt.Sprintf("{%d, %d, %d, %d, %d}", ht.maxLen, ht.primary, off, off+len(ht.entry)/2, bi))
	}
	b.WriteString("// huffEntries holds every table's entries, first and second level, as\n// little-endian uint16s: a string, so a microcontroller keeps it in flash.\nconst huffEntries = \"\" +\n")
	for i := 0; i < len(all); i += 32 {
		end := min(i+32, len(all))
		b.WriteString("\t\"")
		for _, c := range []byte(all[i:end]) {
			fmt.Fprintf(&b, "\\x%02x", c)
		}
		b.WriteString("\"")
		if end < len(all) {
			b.WriteString(" +")
		}
		b.WriteString("\n")
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "// huffHeads: maxLen, primary, the first level's start and end in\n// huffEntries, the book (0 scalefactors, 1-11 spectral).\nvar huffHeads = [%d][5]int{%s}\n\n", len(heads), strings.Join(heads, ", "))
	fmt.Fprintf(&b, "// huffSubs: each book's second tables: bits, start and end in huffEntries.\nvar huffSubs = [%d][][3]int{%s}\n", len(subs), strings.Join(subs, ", "))
	out, err := format.Source(b.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestGenerateTables checks the generated tables (huffman_tables.go,
// fixed_tables.go) against what the codebooks and formulas make, and with
// AAC_GEN_TABLES=1 writes them.
func TestGenerateTables(t *testing.T) {
	if runtime.Compiler == "tinygo" {
		t.Skip("go/format needs Go") // the tables are Go's to check
	}
	for _, f := range []struct {
		name string
		src  func(*testing.T) []byte
	}{
		{"huffman_tables.go", huffTablesSource},
		{"fixed_tables.go", fixedTablesSource},
	} {
		want := f.src(t)
		if os.Getenv("AAC_GEN_TABLES") != "" {
			if err := os.WriteFile(f.name, want, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(f.name)
		if err != nil {
			t.Skip(err) // no files (TinyGo on some hosts)
		}
		// Git on Windows may check the files out with CRLF line ends.
		got = bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n"))
		if !bytes.Equal(got, want) {
			t.Errorf("%s is stale: AAC_GEN_TABLES=1 go test -run GenerateTables", f.name)
		}
	}
}
