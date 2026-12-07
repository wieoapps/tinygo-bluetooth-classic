// SPDX-License-Identifier: BSD-3-Clause

package hci

import (
	"errors"
	"sync"
	"time"
)

// Host drives a controller. Make one with New, then call Init.
type Host struct {
	t    Transport
	keys KeyStore

	// Name, Class and Discoverable are set on the controller by Init.
	Name         string
	Class        uint32
	Discoverable bool
	// Services are the 16-bit service UUIDs listed in the inquiry response.
	Services []uint16

	// ACLLimit caps outgoing ACL packets (the Pico W driver writes at most 256 bytes).
	ACLLimit int
	// KeepCentral keeps the central role on links Connect opens.
	KeepCentral bool

	// LinkPolicy is the default link policy (bit 0 role switch, bit 2 sniff); zero allows neither.
	LinkPolicy uint16
	// CentralIncoming asks for the central role on incoming links.
	CentralIncoming CentralMode

	// OnRoleChange and OnModeChange report Role Change and Mode Change events.
	// Called from the reader: must not block.
	OnRoleChange func(a Addr, status byte, central bool)
	// OnLinkEvent sees link and pairing events with their parameters, for a log.
	// A new link key's parameters hold the key: never log them. Must not block.
	OnLinkEvent  func(code byte, p []byte)
	OnModeChange func(handle uint16, status, mode byte, interval uint16)

	// OnConnect is called for every new link before any data is passed on (set by l2cap).
	OnConnect func(*Conn)

	// PINs are tried in turn for legacy pairing (default "0000").
	PINs []string

	// Pairable decides whether a device without a key may pair; nil allows all.
	// Must not block.
	Pairable func(Addr) bool

	// PairAnew ignores a device's kept key so it pairs again (it may have dropped ours).
	PairAnew func(Addr) bool

	// Replace drops every other link before accepting this device.
	Replace func(Addr) bool

	// Admit rejects devices it returns false for; nil admits all. Must not block.
	Admit func(Addr) bool
	// OnTurnedAway is told each device Admit refused. Must not block.
	OnTurnedAway func(Addr)

	cmdMu sync.Mutex // one command at a time

	mu      sync.Mutex
	waiters []*waiter
	conns   map[uint16]*Conn
	pinTry  map[Addr]int    // the PIN each device is answered next (PINs)
	classes map[Addr]uint32 // devices asking to connect: their class, for their Conn
	// anew is being paired again: its key is withheld but kept until replaced.
	anew    Addr
	anewSet bool
	addr    Addr
	err     error
	done    chan struct{}
	replies chan reply // the reader's answers to the controller (see answer)

	// ACL flow control: aclFree buffers of aclMax bytes in the controller.
	aclMax  int
	aclFree int
	aclCond *sync.Cond
	unacked map[uint16]int // per link, packets the controller still holds

	txMu  sync.Mutex
	txBuf []byte
}

// CentralMode is how Host.CentralIncoming asks for the central role.
type CentralMode byte

const (
	CentralNo       CentralMode = iota // stay peripheral
	CentralAtAccept                    // accept asking for the central role
	CentralSwitch                      // accept, then ask for a role switch
)

// Conn is an ACL link to another device.
type Conn struct {
	Handle uint16
	Addr   Addr
	// Class is the class of device it connected with (0 if we connected).
	Class uint32

	// Data receives each whole incoming L2CAP packet, valid only during the call.
	Data func(pdu []byte)

	h       *Host
	rx      []byte
	rxWant  int
	closed  chan struct{}
	stuck   bool      // Send gave up on it: the controller held every buffer
	stuckAt time.Time // when
	reason  byte
}

// Closed is closed when the link is gone.
func (c *Conn) Closed() <-chan struct{} { return c.closed }

// Reason is why the link ended.
func (c *Conn) Reason() error { return Status(c.reason) }

// New makes a host for the controller on t.
func New(t Transport, keys KeyStore) *Host {
	h := &Host{
		t:       t,
		keys:    keys,
		Name:    "Go Bluetooth",
		Class:   ClassAudioSource,
		conns:   map[uint16]*Conn{},
		unacked: map[uint16]int{},
		done:    make(chan struct{}),
		replies: make(chan reply, 4),
	}
	h.aclCond = sync.NewCond(&h.mu)
	go h.read()
	go h.tick()
	return h
}

type reply struct {
	op     uint16
	params []byte
}

// reply queues a command for tick, or sends it from a goroutine if the queue is full.
func (h *Host) reply(op uint16, params []byte) {
	select {
	case h.replies <- reply{op, params}:
	default:
		go h.Command(op, params)
	}
}

// tick sends the reader's replies (the reader can't wait for their completion)
// and wakes buffer waiters twice a second. One goroutine: stacks are costly on small devices.
func (h *Host) tick() {
	t := time.NewTimer(500 * time.Millisecond)
	for {
		select {
		case r := <-h.replies:
			h.Command(r.op, r.params)
			continue
		case <-t.C:
			t.Reset(500 * time.Millisecond)
		}
		h.mu.Lock()
		failed := h.err != nil
		h.aclCond.Broadcast()
		h.mu.Unlock()
		if failed {
			return
		}
	}
}

// Addr is the controller's address (after Init).
func (h *Host) Addr() Addr { return h.addr }

// Done is closed when the transport fails; Err says why.
func (h *Host) Done() <-chan struct{} { return h.done }

func (h *Host) Err() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

// Init resets and sets up the controller.
func (h *Host) Init() error {
	if _, err := h.Command(OpReset, nil); err != nil {
		return err
	}
	ret, err := h.Command(OpReadBDAddr, nil)
	if err != nil {
		return err
	}
	if len(ret) < 7 {
		return errors.New("hci: short address reply")
	}
	copy(h.addr[:], ret[1:7])
	ret, err = h.Command(OpReadBufferSize, nil)
	if err != nil {
		return err
	}
	if len(ret) < 8 {
		return errors.New("hci: short buffer size reply")
	}
	h.mu.Lock()
	h.aclMax = int(le16(ret[1:]))
	if h.ACLLimit > 0 && h.ACLLimit < h.aclMax {
		h.aclMax = h.ACLLimit
	}
	h.aclFree = int(le16(ret[4:]))
	h.mu.Unlock()
	h.txBuf = make([]byte, 5+h.aclMax)

	name := make([]byte, 248)
	copy(name, h.Name)
	cod := []byte{byte(h.Class), byte(h.Class >> 8), byte(h.Class >> 16)}
	scan := byte(0x02) // page scan: others can connect to us
	if h.Discoverable {
		scan = 0x03 // and find us
	}
	for _, c := range []struct {
		op uint16
		p  []byte
	}{
		// Default events plus secure simple pairing.
		{OpSetEventMask, []byte{0xFF, 0xFF, 0xFB, 0xFF, 0x07, 0xF8, 0xBF, 0x3D}},
		{OpWriteSimplePairingMode, []byte{1}},
		{OpWriteInquiryMode, []byte{2}}, // results with RSSI and names
		{OpWriteClassOfDevice, cod},
		{OpWriteLocalName, name},
		{OpWriteExtendedInquiry, eir(h.Name, h.Services)},
		// No sniff or role switch by default, as btstack on the same radio: steadier next to Wi-Fi.
		{OpWriteDefaultLinkPolicy, []byte{byte(h.LinkPolicy), byte(h.LinkPolicy >> 8)}},
		{OpWritePageTimeout, []byte{0x00, 0x20}}, // 5.12 s
		{OpWriteScanEnable, []byte{scan}},
	} {
		if _, err := h.Command(c.op, c.p); err != nil {
			return err
		}
	}
	return nil
}

func (h *Host) nextPIN(p []byte) string {
	pins := h.PINs
	if len(pins) == 0 {
		pins = []string{"0000"}
	}
	var a Addr
	copy(a[:], p)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pinTry == nil {
		h.pinTry = map[Addr]int{}
	}
	i := h.pinTry[a] % len(pins)
	h.pinTry[a] = i + 1
	pin := pins[i]
	if len(pin) > 16 {
		pin = pin[:16]
	}
	return pin
}

func (h *Host) pairable(p []byte) bool {
	var a Addr
	copy(a[:], p)
	if !h.admit(a) {
		return false // turned away: no pairing either
	}
	return h.Pairable == nil || h.Pairable(a)
}

func (h *Host) admit(a Addr) bool {
	return h.Admit == nil || h.Admit(a)
}

// Paired reports whether a key is kept for a.
func (h *Host) Paired(a Addr) bool {
	_, ok := h.keys.Key(a)
	return ok
}

// DropOthers closes every link but the one to a, waiting for each.
func (h *Host) DropOthers(a Addr) {
	h.mu.Lock()
	var drop []*Conn
	for _, c := range h.conns {
		if c.Addr != a {
			drop = append(drop, c)
		}
	}
	h.mu.Unlock()
	for _, c := range drop {
		_ = c.Close()
	}
}

// Connected reports whether a link to a is up.
func (h *Host) Connected(a Addr) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.conns {
		if c.Addr == a {
			return true
		}
	}
	return false
}

// Conn is the link to a, or nil.
func (h *Host) Conn(a Addr) *Conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.conns {
		if c.Addr == a {
			return c
		}
	}
	return nil
}

// SetAFHChannels marks channels (2402+k MHz) to hop around. At least 20 must stay good.
func (h *Host) SetAFHChannels(bad [79]bool) error {
	var m [10]byte
	good := 0
	for k := 0; k < 79; k++ {
		if !bad[k] {
			m[k/8] |= 1 << (k % 8)
			good++
		}
	}
	if good < 20 {
		return errors.New("hci: fewer than 20 channels left for frequency hopping")
	}
	_, err := h.Command(OpSetAFHClassification, m[:])
	return err
}

// WiFiChannelBad marks the channels a 20 MHz Wi-Fi channel (1-14) covers, plus 1 MHz each side.
func WiFiChannelBad(bad *[79]bool, wifi int) {
	var mhz int
	switch {
	case wifi >= 1 && wifi <= 13:
		mhz = 2407 + 5*wifi
	case wifi == 14:
		mhz = 2484
	default:
		return
	}
	for k := 0; k < 79; k++ {
		if f := 2402 + k; f >= mhz-11 && f <= mhz+11 {
			bad[k] = true
		}
	}
}

// SetScan sets whether others can connect to us and find us by inquiry.
func (h *Host) SetScan(connectable, discoverable bool) error {
	var scan byte
	if connectable {
		scan |= 0x02
	}
	if discoverable {
		scan |= 0x01
	}
	h.Discoverable = discoverable
	// While discoverable, scan more often and interlaced, or a radio sharing time with
	// Wi-Fi misses short inquiries. Not always: page scan needs time too.
	activity := []byte{0x00, 0x08, 0x12, 0x00} // 1.28 s, 11.25 ms
	scanType := byte(0x00)                     // standard
	if discoverable {
		activity = []byte{0x00, 0x02, 0x24, 0x00} // 320 ms, 22.5 ms
		scanType = 0x01                           // interlaced
	}
	if _, err := h.Command(OpWriteInquiryScanActivity, activity); err != nil {
		return err
	}
	if _, err := h.Command(OpWriteInquiryScanType, []byte{scanType}); err != nil {
		return err
	}
	_, err := h.Command(OpWriteScanEnable, []byte{scan})
	return err
}

// SetName changes the name others see (after Init).
func (h *Host) SetName(name string) error {
	h.Name = name
	b := make([]byte, 248)
	copy(b, name)
	if _, err := h.Command(OpWriteLocalName, b); err != nil {
		return err
	}
	_, err := h.Command(OpWriteExtendedInquiry, eir(name, h.Services))
	return err
}

// eir is the extended inquiry response: service UUIDs and name.
func eir(name string, uuids []uint16) []byte {
	b := make([]byte, 241) // FEC required, then 240 bytes
	i := 1
	if n := len(uuids); n > 0 && n <= 32 {
		b[i] = byte(1 + 2*n)
		b[i+1] = 0x03 // complete list of 16-bit service UUIDs
		for j, u := range uuids {
			b[i+2+2*j] = byte(u)
			b[i+3+2*j] = byte(u >> 8)
		}
		i += 2 + 2*n
	}
	if max := 240 - i - 1; len(name) > max {
		name = name[:max]
	}
	b[i] = byte(1 + len(name))
	b[i+1] = 0x09 // complete local name
	copy(b[i+2:], name)
	return b
}

type waiter struct {
	match func(code byte, p []byte) bool
	ch    chan []byte
}

func (h *Host) watch(n int, match func(code byte, p []byte) bool) *waiter {
	w := &waiter{match: match, ch: make(chan []byte, n)}
	h.mu.Lock()
	h.waiters = append(h.waiters, w)
	h.mu.Unlock()
	return w
}

func (h *Host) unwatch(w *waiter) {
	h.mu.Lock()
	for i, x := range h.waiters {
		if x == w {
			h.waiters = append(h.waiters[:i], h.waiters[i+1:]...)
			break
		}
	}
	h.mu.Unlock()
}

var errTimeout = errors.New("hci: no answer from the controller")

// ErrClosed is returned once the transport has failed.
var ErrClosed = errors.New("hci: controller gone")

func (h *Host) next(w *waiter, d time.Duration) ([]byte, error) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case p := <-w.ch:
		return p, nil
	case <-t.C:
		return nil, errTimeout
	case <-h.done:
		return nil, ErrClosed
	}
}

// Command sends a command and waits until the controller takes it.
// It returns Command Complete's parameters (status first), or nil after Command Status.
func (h *Host) Command(op uint16, params []byte) ([]byte, error) {
	h.cmdMu.Lock()
	defer h.cmdMu.Unlock()
	w := h.watch(1, func(code byte, p []byte) bool {
		switch code {
		case EvCommandComplete:
			return len(p) >= 3 && le16(p[1:]) == op
		case EvCommandStatus:
			return len(p) >= 4 && le16(p[2:]) == op
		}
		return false
	})
	defer h.unwatch(w)
	pkt := make([]byte, 4+len(params))
	pkt[0] = PktCommand
	putLE16(pkt[1:], op)
	pkt[3] = byte(len(params))
	copy(pkt[4:], params)
	if err := h.t.Send(pkt); err != nil {
		return nil, err
	}
	p, err := h.next(w, 5*time.Second)
	if err != nil {
		return nil, err
	}
	if p[0] == EvCommandStatus {
		if p[1] != 0 {
			return nil, Status(p[1])
		}
		return nil, nil
	}
	ret := p[4:]
	if len(ret) > 0 && ret[0] != 0 {
		return ret, Status(ret[0])
	}
	return ret, nil
}

func (h *Host) fail(err error) {
	h.mu.Lock()
	if h.err == nil {
		h.err = err
		close(h.done)
	}
	conns := h.conns
	h.conns = map[uint16]*Conn{}
	h.aclCond.Broadcast()
	h.mu.Unlock()
	for _, c := range conns {
		c.reason = 0x08
		close(c.closed)
	}
}

func (h *Host) read() {
	buf := make([]byte, 2048)
	for {
		n, err := h.t.Recv(buf)
		if err != nil {
			h.fail(err)
			return
		}
		if n < 1 {
			continue
		}
		switch buf[0] {
		case PktEvent:
			if n >= 3 && int(buf[2]) <= n-3 {
				h.event(buf[1], buf[3:3+int(buf[2])])
			}
		case PktACL:
			if n >= 5 && int(le16(buf[3:])) <= n-5 {
				h.acl(le16(buf[1:]), buf[5:5+int(le16(buf[3:]))])
			}
		}
	}
}

func (h *Host) event(code byte, p []byte) {
	if f := h.OnLinkEvent; f != nil {
		switch code {
		case EvConnectionRequest, EvConnectionComplete, EvDisconnectionComplete,
			EvPINCodeRequest, EvLinkKeyRequest, EvLinkKeyNotification, EvIOCapabilityRequest, EvSimplePairingComplete:
			f(code, p)
		}
	}
	switch code {
	case EvConnectionComplete:
		if len(p) >= 11 && p[0] == 0 && p[9] == 1 { // ACL
			c := &Conn{Handle: le16(p[1:]) & 0x0FFF, h: h, closed: make(chan struct{})}
			copy(c.Addr[:], p[3:9])
			h.mu.Lock()
			cls, incoming := h.classes[c.Addr]
			c.Class = cls
			delete(h.classes, c.Addr)
			h.mu.Unlock()
			if incoming && !h.admit(c.Addr) {
				// Accepted before Admit refused it: close it.
				h.reply(OpDisconnect, []byte{byte(c.Handle), byte(c.Handle >> 8), 0x13})
				if f := h.OnTurnedAway; f != nil {
					f(c.Addr)
				}
				break
			}
			h.mu.Lock()
			h.conns[c.Handle] = c
			h.mu.Unlock()
			if h.OnConnect != nil {
				h.OnConnect(c)
			}
			if incoming && h.CentralIncoming == CentralSwitch {
				// Allow a role switch on this link, then ask for one.
				pol := h.LinkPolicy | 0x0001
				h.reply(OpWriteLinkPolicy, []byte{byte(c.Handle), byte(c.Handle >> 8), byte(pol), byte(pol >> 8)})
				r := make([]byte, 7)
				copy(r, c.Addr[:]) // r[6] 0: become the central
				h.reply(OpSwitchRole, r)
			}
		}
	case EvConnectionRequest:
		if len(p) >= 10 && p[9] == 1 { // ACL
			var a Addr
			copy(a[:], p[:6])
			if !h.admit(a) {
				r := make([]byte, 7)
				copy(r, a[:])
				r[6] = 0x0F // connection rejected: unacceptable BD_ADDR
				h.reply(OpRejectConnection, r)
				if f := h.OnTurnedAway; f != nil {
					f(a)
				}
				break
			}
			replace := h.Replace != nil && h.Replace(a)
			h.mu.Lock()
			if h.classes == nil {
				h.classes = map[Addr]uint32{}
			}
			h.classes[a] = uint32(p[6]) | uint32(p[7])<<8 | uint32(p[8])<<16
			var drop []uint16
			if replace {
				for hd, c := range h.conns {
					if c.Addr != a {
						drop = append(drop, hd)
					}
				}
			}
			h.mu.Unlock()
			for _, hd := range drop { // queued before the accept below
				h.reply(OpDisconnect, []byte{byte(hd), byte(hd >> 8), 0x13})
			}
			r := make([]byte, 7)
			copy(r, p[:6])
			r[6] = 0x01 // stay peripheral
			if h.CentralIncoming == CentralAtAccept {
				r[6] = 0x00 // become the central (a role switch at once)
			}
			h.reply(OpAcceptConnection, r)
		}
	case EvDisconnectionComplete:
		if len(p) >= 4 && p[0] == 0 {
			hd := le16(p[1:]) & 0x0FFF
			h.mu.Lock()
			c := h.conns[hd]
			delete(h.conns, hd)
			h.aclFree += h.unacked[hd]
			delete(h.unacked, hd)
			h.aclCond.Broadcast()
			h.mu.Unlock()
			if c != nil {
				c.reason = p[3]
				close(c.closed)
			}
		}
	case EvNumCompletedPackets:
		if len(p) >= 1 {
			h.mu.Lock()
			for i := 0; i < int(p[0]) && 1+4*i+4 <= len(p); i++ {
				hd := le16(p[1+4*i:]) & 0x0FFF
				k := int(le16(p[3+4*i:]))
				if k > h.unacked[hd] {
					k = h.unacked[hd]
				}
				h.unacked[hd] -= k
				h.aclFree += k
			}
			h.aclCond.Broadcast()
			h.mu.Unlock()
		}
	case EvRoleChange:
		if len(p) >= 8 && h.OnRoleChange != nil {
			var a Addr
			copy(a[:], p[1:7])
			h.OnRoleChange(a, p[0], p[7] == 0)
		}
	case EvModeChange:
		if len(p) >= 6 && h.OnModeChange != nil {
			h.OnModeChange(le16(p[1:])&0x0FFF, p[0], p[3], le16(p[4:]))
		}
	case EvLinkKeyRequest:
		if len(p) >= 6 {
			var a Addr
			copy(a[:], p)
			h.mu.Lock()
			anew := h.anewSet && h.anew == a
			h.mu.Unlock()
			if h.PairAnew != nil && h.PairAnew(a) {
				anew = true
			}
			if k, ok := h.keys.Key(a); ok && !anew {
				r := make([]byte, 22)
				copy(r, a[:])
				copy(r[6:], k[:])
				h.reply(OpLinkKeyReply, r)
			} else {
				h.reply(OpLinkKeyNegativeReply, a[:])
			}
		}
	case EvLinkKeyNotification:
		if len(p) >= 22 {
			var a Addr
			var k [16]byte
			copy(a[:], p)
			copy(k[:], p[6:22])
			h.keys.SetKey(a, k)
		}
	case EvPINCodeRequest:
		// Legacy pairing: try each of PINs in turn.
		if len(p) >= 6 && !h.pairable(p) {
			h.reply(OpPINCodeNegativeReply, append([]byte(nil), p[:6]...))
		} else if len(p) >= 6 {
			pin := h.nextPIN(p)
			r := make([]byte, 23)
			copy(r, p[:6])
			r[6] = byte(len(pin))
			copy(r[7:], pin)
			h.reply(OpPINCodeReply, r)
		}
	case EvIOCapabilityRequest:
		if len(p) >= 6 && !h.pairable(p) {
			r := make([]byte, 7)
			copy(r, p[:6])
			r[6] = 0x18 // pairing not allowed
			h.reply(OpIOCapabilityNegReply, r)
		} else if len(p) >= 6 {
			r := make([]byte, 9)
			copy(r, p[:6])
			r[6] = 0x03 // no input, no output: "just works"
			r[7] = 0x00 // no out-of-band data
			r[8] = 0x04 // general bonding, no MITM protection
			h.reply(OpIOCapabilityReply, r)
		}
	case EvUserConfirmationRequest:
		if len(p) >= 6 && !h.pairable(p) {
			h.reply(OpUserConfirmationNeg, append([]byte(nil), p[:6]...))
		} else if len(p) >= 6 {
			h.reply(OpUserConfirmationReply, append([]byte(nil), p[:6]...))
		}
	}

	h.mu.Lock()
	var ws []*waiter
	for _, w := range h.waiters {
		if w.match(code, p) {
			ws = append(ws, w)
		}
	}
	h.mu.Unlock()
	if len(ws) == 0 {
		return
	}
	cp := make([]byte, 1+len(p))
	cp[0] = code
	copy(cp[1:], p)
	for _, w := range ws {
		select {
		case w.ch <- cp:
		default:
		}
	}
}

// acl reassembles L2CAP packets.
func (h *Host) acl(hf uint16, d []byte) {
	h.mu.Lock()
	c := h.conns[hf&0x0FFF]
	h.mu.Unlock()
	if c == nil || c.Data == nil {
		return
	}
	switch hf >> 12 & 3 {
	case 0x02, 0x00: // first (flushable or not)
		c.rx = c.rx[:0]
		c.rxWant = -1
		if len(d) >= 4 {
			c.rxWant = 4 + int(le16(d))
		}
	case 0x01: // continuing
		if c.rxWant == 0 {
			return // lost the start
		}
	}
	c.rx = append(c.rx, d...)
	if c.rxWant < 0 && len(c.rx) >= 4 {
		c.rxWant = 4 + int(le16(c.rx))
	}
	if c.rxWant > 0 && len(c.rx) >= c.rxWant {
		c.Data(c.rx[:c.rxWant])
		c.rxWant = 0
		c.rx = c.rx[:0]
	}
}
