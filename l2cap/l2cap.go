// SPDX-License-Identifier: BSD-3-Clause

// Package l2cap is Bluetooth's L2CAP for classic links, basic mode
// only: the channels SDP and AVDTP (A2DP) run on, over hci's ACL links.
package l2cap

import (
	"errors"
	"sync"
	"time"

	"github.com/wieoapps/tinygo-bluetooth-classic/hci"
	"github.com/wieoapps/tinygo-bluetooth-classic/internal/later"
)

// Well-known PSMs.
const (
	PSMSDP   = 0x0001
	PSMAVDTP = 0x0019
)

const (
	cidSignal = 0x0001
	cidFirst  = 0x0040
	// defaultMTU is what a channel carries when the other side says
	// nothing.
	defaultMTU = 672
	// minMTU is the smallest MTU BR/EDR allows; smaller ones are refused.
	minMTU = 48
)

// Signaling codes.
const (
	sigReject     = 0x01
	sigConnReq    = 0x02
	sigConnRsp    = 0x03
	sigConfigReq  = 0x04
	sigConfigRsp  = 0x05
	sigDisconnReq = 0x06
	sigDisconnRsp = 0x07
	sigEchoReq    = 0x08
	sigEchoRsp    = 0x09
	sigInfoReq    = 0x0A
	sigInfoRsp    = 0x0B
)

func le16(b []byte) uint16       { return uint16(b[0]) | uint16(b[1])<<8 }
func putLE16(b []byte, v uint16) { b[0], b[1] = byte(v), byte(v>>8) }

// Mux is the L2CAP side of a host: every link's channels.
type Mux struct {
	// MTU is the largest packet our channels take in.
	MTU int
	// Queue is how many packets a channel holds that haven't been read
	// (default 32; each costs a slice header, so a microcontroller
	// wants few).
	Queue int

	// OnLink, when set, is called with each new link (from the host's
	// reader: it must not block).
	OnLink func(*Link)

	// OnConnReq, when set, is told of each channel the other side asks
	// for: its PSM, and whether something listens on it (from the host's
	// reader: it must not block). What a phone opens after pairing (SDP,
	// then AVDTP and AVCTP) shows how far it got.
	OnConnReq func(l *Link, psm uint16, taken bool)

	// RxSlots, when set (before the first link), keeps each link's
	// incoming packets in that many buffers made once, reused, instead
	// of a new one per packet: a device taking a stream in gets tens of
	// packets a second, which on a microcontroller is garbage the
	// collector can't keep up with. A packet read is then good only
	// until the channel's next Read. A slot is free again once its
	// packet was dropped or its reader read again; while none is free
	// (readers behind) packets get new buffers instead.
	RxSlots int

	h      *hci.Host
	mu     sync.Mutex
	links  map[*hci.Conn]*Link
	listen map[uint16]func(*Channel)
}

// New puts L2CAP on the host. Call it before the host's Init.
func New(h *hci.Host) *Mux {
	m := &Mux{MTU: defaultMTU, Queue: 32, h: h, links: map[*hci.Conn]*Link{}, listen: map[uint16]func(*Channel){}}
	h.OnConnect = m.connected
	return m
}

// Listen takes channels others open to psm, calling accept with each
// once it is set up (in a goroutine of its own).
func (m *Mux) Listen(psm uint16, accept func(*Channel)) {
	m.mu.Lock()
	m.listen[psm] = accept
	m.mu.Unlock()
}

// Link is the L2CAP side of the ACL link c.
func (m *Mux) Link(c *hci.Conn) *Link {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.links[c]
}

func (m *Mux) connected(c *hci.Conn) {
	l := &Link{
		m:     m,
		c:     c,
		chans: map[uint16]*Channel{},
		next:  cidFirst,
		rx:    make(chan rxPacket, 64),
	}
	if m.RxSlots > 0 {
		l.rx = make(chan rxPacket, m.RxSlots/2)
		l.slots = make([][]byte, m.RxSlots)
		l.busy = make([]bool, m.RxSlots)
		for i := range l.slots {
			l.slots[i] = make([]byte, 0, 4+m.MTU)
		}
	}
	m.mu.Lock()
	m.links[c] = l
	m.mu.Unlock()
	c.Data = l.data
	go l.run()
	if m.OnLink != nil {
		m.OnLink(l)
	}
}

// Link carries channels over one ACL link.
type Link struct {
	m *Mux
	c *hci.Conn

	mu    sync.Mutex
	chans map[uint16]*Channel // by our CID
	next  uint16
	ident byte

	rx      chan rxPacket
	Dropped int // packets lost because the link's queue was full

	// slots are the buffers incoming packets are copied into (Mux.RxSlots;
	// nil: a new one each). busy marks those whose packet is queued or
	// still read.
	slots  [][]byte
	slotMu sync.Mutex
	busy   []bool
	slot   int // where the search for a free one starts

	sigMu  sync.Mutex
	sigBuf [64]byte
}

// rxPacket is an incoming packet and the slot it is in (-1: none, a
// buffer of its own).
type rxPacket struct {
	b    []byte
	slot int
}

// take marks a free slot busy and gives it, or -1 if all are busy.
func (l *Link) take() int {
	l.slotMu.Lock()
	defer l.slotMu.Unlock()
	for i := range l.busy {
		k := (l.slot + i) % len(l.busy)
		if !l.busy[k] {
			l.busy[k] = true
			l.slot = (k + 1) % len(l.busy)
			return k
		}
	}
	return -1
}

// release frees slot k once nothing uses its packet any more.
func (l *Link) release(k int) {
	if k < 0 {
		return
	}
	l.slotMu.Lock()
	l.busy[k] = false
	l.slotMu.Unlock()
}

// Conn is the ACL link underneath.
func (l *Link) Conn() *hci.Conn { return l.c }

// data takes a packet from the host's reader. It must not block: the
// reader also brings the flow control that sending waits for.
func (l *Link) data(pdu []byte) {
	if len(l.rx) == cap(l.rx) {
		// Full: drop it before taking a slot or a buffer (only this
		// goroutine adds to the queue).
		l.Dropped++
		return
	}
	pk := rxPacket{slot: -1}
	if l.slots != nil && len(pdu) <= cap(l.slots[0]) {
		pk.slot = l.take()
	}
	if pk.slot >= 0 {
		pk.b = append(l.slots[pk.slot][:0], pdu...)
	} else {
		// No slots, none free, or bigger than our MTU.
		pk.b = append([]byte(nil), pdu...)
	}
	select {
	case l.rx <- pk:
	default:
		l.Dropped++
		l.release(pk.slot)
	}
}

func (l *Link) run() {
	for {
		select {
		case pk := <-l.rx:
			if !l.packet(pk) {
				l.release(pk.slot)
			}
		case <-l.c.Closed():
			l.m.mu.Lock()
			delete(l.m.links, l.c)
			l.m.mu.Unlock()
			l.mu.Lock()
			chans := l.chans
			l.chans = map[uint16]*Channel{}
			l.mu.Unlock()
			for _, ch := range chans {
				ch.shut(l.c.Reason())
			}
			return
		}
	}
}

// packet handles one incoming packet, reporting whether a channel took
// it (and frees its slot later).
func (l *Link) packet(pk rxPacket) bool {
	p := pk.b
	if len(p) < 4 {
		return false
	}
	n, cid := int(le16(p)), le16(p[2:])
	if n > len(p)-4 {
		return false
	}
	p = p[4 : 4+n]
	if cid == cidSignal {
		for len(p) >= 4 {
			k := int(le16(p[2:]))
			if k > len(p)-4 {
				return false
			}
			l.signal(p[0], p[1], p[4:4+k])
			p = p[4+k:]
		}
		return false
	}
	l.mu.Lock()
	ch := l.chans[cid]
	l.mu.Unlock()
	return ch != nil && ch.deliver(rxPacket{p, pk.slot})
}

// send sends a signaling command or response.
func (l *Link) send(code, ident byte, parts ...[]byte) error {
	l.sigMu.Lock()
	defer l.sigMu.Unlock()
	b := l.sigBuf[:8]
	for _, x := range parts {
		b = append(b, x...)
	}
	putLE16(b[0:], uint16(len(b)-4))
	putLE16(b[2:], cidSignal)
	b[4], b[5] = code, ident
	putLE16(b[6:], uint16(len(b)-8))
	return l.c.Send(b)
}

func (l *Link) newIdent() byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ident++
	if l.ident == 0 {
		l.ident = 1
	}
	return l.ident
}

func (l *Link) newChannel(psm uint16) *Channel {
	l.mu.Lock()
	defer l.mu.Unlock()
	ch := &Channel{
		l:         l,
		PSM:       psm,
		local:     l.newCID(),
		RemoteMTU: defaultMTU,
		opened:    make(chan struct{}),
		closed:    make(chan struct{}),
		in:        make(chan rxPacket, l.m.Queue),
		held:      -1,
	}
	l.chans[ch.local] = ch
	return ch
}

// newCID is a local CID not in use. Past 0xFFFF it starts again at
// cidFirst: those below are signaling's and reserved. Call with l.mu.
func (l *Link) newCID() uint16 {
	for {
		cid := l.next
		l.next++
		if l.next < cidFirst {
			l.next = cidFirst
		}
		if cid >= cidFirst && l.chans[cid] == nil {
			return cid
		}
	}
}

func (l *Link) byLocal(cid uint16) *Channel {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.chans[cid]
}

func (l *Link) byRemote(cid uint16) *Channel {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, ch := range l.chans {
		if ch.remote == cid {
			return ch
		}
	}
	return nil
}

func (l *Link) forget(ch *Channel) {
	l.mu.Lock()
	if l.chans[ch.local] == ch {
		delete(l.chans, ch.local)
	}
	l.mu.Unlock()
}

func u16(v uint16) []byte { return []byte{byte(v), byte(v >> 8)} }

func (l *Link) signal(code, ident byte, p []byte) {
	switch code {
	case sigConnReq:
		if len(p) < 4 {
			return
		}
		psm, scid := le16(p), le16(p[2:])
		l.m.mu.Lock()
		accept := l.m.listen[psm]
		onReq := l.m.OnConnReq
		l.m.mu.Unlock()
		if onReq != nil {
			onReq(l, psm, accept != nil)
		}
		if accept == nil {
			_ = l.send(sigConnRsp, ident, u16(0), u16(scid), u16(0x0002), u16(0)) // PSM not supported
			return
		}
		ch := l.newChannel(psm)
		ch.remote = scid
		ch.accept = accept
		_ = l.send(sigConnRsp, ident, u16(ch.local), u16(scid), u16(0), u16(0))
		ch.configure()
	case sigConnRsp:
		if len(p) < 8 {
			return
		}
		dcid, scid, result := le16(p), le16(p[2:]), le16(p[4:])
		ch := l.byLocal(scid)
		if ch == nil {
			return
		}
		switch result {
		case 0:
			ch.mu.Lock()
			ch.remote = dcid
			ch.mu.Unlock()
			ch.configure()
		case 1: // pending (the other side checks security): wait
		default:
			l.forget(ch)
			ch.shut(ConnError(result))
		}
	case sigConfigReq:
		if len(p) < 4 {
			return
		}
		ch := l.byLocal(le16(p))
		if ch == nil {
			_ = l.send(sigReject, ident, u16(0x0002), p[:2], u16(0)) // invalid CID
			return
		}
		mtu, unknown := defaultMTU, []byte(nil)
		for o := p[4:]; len(o) >= 2 && int(o[1]) <= len(o)-2; o = o[2+int(o[1]):] {
			switch t := o[0] &^ 0x80; {
			case t == 0x01 && o[1] == 2:
				mtu = int(le16(o[2:]))
			case t == 0x02 || t == 0x03: // flush timeout, quality of service: fine
			case o[0]&0x80 == 0:
				unknown = append(unknown, o[:2+int(o[1])]...)
			}
		}
		if unknown != nil {
			_ = l.send(sigConfigRsp, ident, u16(ch.remote), u16(0), u16(0x0003), unknown)
			return
		}
		if mtu < minMTU {
			// Unacceptable parameters: BR/EDR's least MTU is 48.
			_ = l.send(sigConfigRsp, ident, u16(ch.remote), u16(0), u16(0x0001), []byte{0x01, 2}, u16(minMTU))
			return
		}
		ch.mu.Lock()
		ch.RemoteMTU = mtu
		ch.mu.Unlock()
		_ = l.send(sigConfigRsp, ident, u16(ch.remote), u16(0), u16(0))
		ch.configured(false)
	case sigConfigRsp:
		if len(p) < 6 {
			return
		}
		ch := l.byLocal(le16(p))
		if ch == nil {
			return
		}
		if r := le16(p[4:]); r != 0 {
			l.forget(ch)
			ch.shut(errors.New("l2cap: the device refused the channel's settings"))
			_ = l.send(sigDisconnReq, l.newIdent(), u16(ch.remote), u16(ch.local))
			return
		}
		ch.configured(true)
	case sigDisconnReq:
		if len(p) < 4 {
			return
		}
		dcid, scid := le16(p), le16(p[2:])
		_ = l.send(sigDisconnRsp, ident, u16(dcid), u16(scid))
		if ch := l.byLocal(dcid); ch != nil {
			l.forget(ch)
			ch.shut(ErrClosed)
		}
	case sigDisconnRsp:
		if len(p) < 4 {
			return
		}
		if ch := l.byLocal(le16(p[2:])); ch != nil {
			l.forget(ch)
			ch.shut(ErrClosed)
		}
	case sigEchoReq:
		_ = l.send(sigEchoRsp, ident, p)
	case sigInfoReq:
		if len(p) < 2 {
			return
		}
		switch le16(p) {
		case 0x0002: // extended features: none
			_ = l.send(sigInfoRsp, ident, p[:2], u16(0), []byte{0, 0, 0, 0})
		default:
			_ = l.send(sigInfoRsp, ident, p[:2], u16(0x0001)) // not supported
		}
	case sigEchoRsp, sigInfoRsp, sigReject:
	default:
		_ = l.send(sigReject, ident, u16(0)) // not understood
	}
}

// ConnError is the other side's refusal of a channel.
type ConnError uint16

func (e ConnError) Error() string {
	switch e {
	case 0x0002:
		return "l2cap: the device doesn't offer that service"
	case 0x0003:
		return "l2cap: the device wants a secure link first"
	case 0x0004:
		return "l2cap: the device has no room for another channel"
	}
	return "l2cap: the device refused the channel"
}

// ErrClosed is returned on a channel that has closed.
var ErrClosed = errors.New("l2cap: channel closed")

var errTimeout = errors.New("l2cap: no answer from the device")

// Open opens a channel to psm on the device.
func (l *Link) Open(psm uint16) (*Channel, error) {
	ch := l.newChannel(psm)
	if err := l.send(sigConnReq, l.newIdent(), u16(psm), u16(ch.local)); err != nil {
		l.forget(ch)
		return nil, err
	}
	t := time.NewTimer(30 * time.Second) // stopped, not left to run for 30 s
	defer t.Stop()
	select {
	case <-ch.opened:
		return ch, nil
	case <-ch.closed:
		return nil, ch.err
	case <-t.C:
		l.forget(ch)
		ch.shut(errTimeout)
		return nil, errTimeout
	}
}

// Channel is an L2CAP channel.
type Channel struct {
	PSM uint16
	// RemoteMTU is the largest packet the other side takes.
	RemoteMTU int
	l         *Link
	accept    func(*Channel)

	mu            sync.Mutex
	local, remote uint16
	sentConfig    bool
	ours, theirs  bool // our settings accepted, theirs accepted
	opened        chan struct{}
	closed        chan struct{}
	err           error
	onClose       []func()

	in      chan rxPacket
	held    int // the slot of the packet last read (-1: none)
	Dropped int // packets lost because nothing read them in time

	txMu sync.Mutex
	tx   []byte
}

// Link is the link the channel runs on.
func (ch *Channel) Link() *Link { return ch.l }

// configure sends our settings: just the MTU.
func (ch *Channel) configure() {
	ch.mu.Lock()
	if ch.sentConfig {
		ch.mu.Unlock()
		return
	}
	ch.sentConfig = true
	remote := ch.remote
	ch.mu.Unlock()
	_ = ch.l.send(sigConfigReq, ch.l.newIdent(), u16(remote), u16(0), []byte{0x01, 2}, u16(uint16(ch.l.m.MTU)))
}

// configured notes one side's settings accepted; with both, the channel
// is open.
func (ch *Channel) configured(ours bool) {
	ch.mu.Lock()
	if ours {
		ch.ours = true
	} else {
		ch.theirs = true
	}
	open := ch.ours && ch.theirs
	select {
	case <-ch.opened:
		open = false
	default:
	}
	if open {
		close(ch.opened)
	}
	ch.mu.Unlock()
	if open && ch.accept != nil {
		go ch.accept(ch)
	}
}

func (ch *Channel) shut(err error) {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	select {
	case <-ch.closed:
	default:
		ch.err = err
		close(ch.closed)
		for _, f := range ch.onClose {
			later.Run(f)
		}
		ch.onClose = nil
	}
}

// Closed is closed once the channel is.
func (ch *Channel) Closed() <-chan struct{} { return ch.closed }

// OnClose calls f on a shared goroutine once the channel closes, or now
// if it has. Unlike a goroutine waiting on Closed, it takes no stack
// meanwhile: on a microcontroller each one is kilobytes. f must return
// soon.
func (ch *Channel) OnClose(f func()) {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	select {
	case <-ch.closed:
		later.Run(f)
	default:
		ch.onClose = append(ch.onClose, f)
	}
}

// deliver hands a packet to the channel's reader, reporting whether it
// took it. It must not block: the link's signaling and close wait on
// it, so a full queue drops it.
func (ch *Channel) deliver(pk rxPacket) bool {
	select {
	case ch.in <- pk:
		return true
	default:
		ch.Dropped++
		return false
	}
}

// got notes the packet now read, whose slot the next Read frees.
func (ch *Channel) got(pk rxPacket) []byte {
	ch.mu.Lock()
	ch.held = pk.slot
	ch.mu.Unlock()
	return pk.b
}

// Read waits up to d for the next packet (d 0: for ever). With receive
// slots (Mux.RxSlots) the packet is good until the next Read.
func (ch *Channel) Read(d time.Duration) ([]byte, error) {
	// The packet read before is done with: its slot is free again.
	ch.mu.Lock()
	k := ch.held
	ch.held = -1
	ch.mu.Unlock()
	ch.l.release(k)
	var tc <-chan time.Time
	if d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		tc = t.C
	}
	select {
	case pk := <-ch.in:
		return ch.got(pk), nil
	case <-ch.closed:
		// What came before the close is still read.
		select {
		case pk := <-ch.in:
			return ch.got(pk), nil
		default:
		}
		return nil, ch.err
	case <-tc:
		return nil, errTimeout
	}
}

// ErrTooBig is returned for a packet over the other side's MTU.
var ErrTooBig = errors.New("l2cap: packet bigger than the channel takes")

// smallTx is the send buffer of a channel whose packets are all small
// (signalling): it grows to the MTU at the first bigger one.
const smallTx = 64

// Send sends one packet on the channel.
func (ch *Channel) Send(p []byte) error {
	if len(p) > ch.RemoteMTU {
		return ErrTooBig
	}
	select {
	case <-ch.closed:
		return ch.err
	default:
	}
	ch.txMu.Lock()
	defer ch.txMu.Unlock()
	if cap(ch.tx) < 4+len(p) {
		// Made on the first send, as big as that needs: signalling
		// channels only ever send a few bytes, so a link's channels
		// don't each hold an MTU-sized buffer.
		n := smallTx
		if len(p) > smallTx {
			n = max(ch.l.m.MTU, len(p))
		}
		ch.tx = make([]byte, 4, 4+n)
	}
	b := append(ch.tx[:4], p...)
	ch.tx = b[:4]
	putLE16(b, uint16(len(p)))
	putLE16(b[2:], ch.remote)
	return ch.l.c.Send(b)
}

// Close closes the channel.
func (ch *Channel) Close() error {
	select {
	case <-ch.closed:
		return nil
	default:
	}
	if err := ch.l.send(sigDisconnReq, ch.l.newIdent(), u16(ch.remote), u16(ch.local)); err != nil {
		return err
	}
	select {
	case <-ch.closed:
	case <-time.After(5 * time.Second):
		ch.l.forget(ch)
		ch.shut(ErrClosed)
	}
	return nil
}
