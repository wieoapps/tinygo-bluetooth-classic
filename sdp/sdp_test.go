// SPDX-License-Identifier: BSD-3-Clause

package sdp

import (
	"bytes"
	"testing"

	"github.com/wieoapps/tinygo-bluetooth-classic/hci"
	"github.com/wieoapps/tinygo-bluetooth-classic/l2cap"
	"github.com/wieoapps/tinygo-bluetooth-classic/sim"
)

func TestFindSink(t *testing.T) {
	air := sim.NewAir()
	pc := air.Controller(hci.Addr{1, 2, 3, 4, 5, 6})
	sc := air.Controller(hci.Addr{6, 5, 4, 3, 2, 1})
	defer pc.Close()
	defer sc.Close()
	pico, spk := hci.New(pc, hci.MemKeys{}), hci.New(sc, hci.MemKeys{})
	pm, sm := l2cap.New(pico), l2cap.New(spk)
	spk.Discoverable = true
	for _, h := range []*hci.Host{pico, spk} {
		if err := h.Init(); err != nil {
			t.Fatal(err)
		}
	}
	Serve(sm, Record{AttrHandle: Uint32(0x10000), AttrClasses: Seq(UUID16(0x1112))}, A2DP(0x10001, true, "Speaker"))
	c, err := pico.Connect(spk.Addr())
	if err != nil {
		t.Fatal(err)
	}
	recs, err := Find(pm.Link(c), UUIDAudioSink)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 {
		t.Fatalf("%d records", len(recs))
	}
	r := recs[0]
	if psm, ok := r.Protocol(UUIDL2CAP); !ok || psm != l2cap.PSMAVDTP {
		t.Fatalf("PSM %#x %v", psm, ok)
	}
	if v, ok := r.Protocol(UUIDAVDTP); !ok || v != 0x0103 {
		t.Fatalf("AVDTP version %#x", v)
	}
	if r.Profile(UUIDA2DP) != 0x0103 || r.Features() != 2 {
		t.Fatalf("profile %#x features %#x", r.Profile(UUIDA2DP), r.Features())
	}
	if recs, err := Find(pm.Link(c), UUIDAudioSource); err != nil || len(recs) != 0 {
		t.Fatalf("source: %d, %v", len(recs), err)
	}
}

// A small byte limit makes the answer come in parts.
func TestContinuation(t *testing.T) {
	recs := []Record{A2DP(0x10001, true, "A speaker with a long name, to be cut in parts")}
	params := append(Seq(UUID16(UUIDAudioSink)), 0x00, 0x10)
	params = append(params, Seq(Uint32(0x0000FFFF))...)
	var got []byte
	cont := []byte{0}
	for i := 0; i < 50; i++ {
		p := append(append([]byte(nil), params...), cont...)
		req := append([]byte{pduSearchAttrReq, 0, byte(i), byte(len(p) >> 8), byte(len(p))}, p...)
		rsp := answer(recs, req, 672)
		if rsp[0] != pduSearchAttrRsp {
			t.Fatalf("answer %x", rsp)
		}
		b := rsp[5:]
		n := int(be16(b))
		if n > 16 {
			t.Fatalf("part of %d bytes", n)
		}
		got = append(got, b[2:2+n]...)
		cont = b[2+n:]
		if cont[0] == 0 {
			break
		}
	}
	want := Seq(recs[0].encode([]uint32{0xFFFF}))
	if !bytes.Equal(got, want) {
		t.Fatalf("parts don't add up")
	}
}

// The encoding, byte by byte, of a sink's protocol list.
func TestEncoding(t *testing.T) {
	got := A2DP(1, true, "x")[AttrProtocols]
	want := []byte{0x35, 0x10, 0x35, 0x06, 0x19, 0x01, 0x00, 0x09, 0x00, 0x19, 0x35, 0x06, 0x19, 0x00, 0x19, 0x09, 0x01, 0x03}
	if !bytes.Equal(got, want) {
		t.Fatalf("%x", got)
	}
}

// Malformed or hostile requests get an error, never a crash: a 4 GB
// length (negative as an int on 32-bit boards), and a client MTU too
// small for any answer.
func TestHostileRequests(t *testing.T) {
	if _, _, err := Parse([]byte{0x37, 0xFF, 0xFF, 0xFF, 0xFF, 1, 2}); err == nil {
		t.Fatal("a 4 GB element parsed")
	}
	req := []byte{pduSearchAttrReq, 0, 1, 0, 9, 0x37, 0xFF, 0xFF, 0xFF, 0xFF, 0, 0x10, 0, 0}
	_ = answer(nil, req, 672)
	recs := []Record{A2DP(0x10001, true, "A speaker")}
	params := append(Seq(UUID16(UUIDAudioSink)), 0x00, 0x10)
	params = append(params, Seq(Uint32(0x0000FFFF))...)
	params = append(params, 0)
	req = append([]byte{pduSearchAttrReq, 0, 1, byte(len(params) >> 8), byte(len(params))}, params...)
	for mtu := 0; mtu < 12; mtu++ {
		_ = answer(recs, req, mtu)
	}
}
