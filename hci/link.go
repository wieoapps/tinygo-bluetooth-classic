// SPDX-License-Identifier: BSD-3-Clause

package hci

import (
	"errors"
	"time"
)

// Inquiry finds devices for about d (in 1.28 s steps) and asks unnamed ones their name.
func (h *Host) Inquiry(d time.Duration) ([]Device, error) {
	w := h.watch(64, func(code byte, p []byte) bool {
		switch code {
		case EvInquiryResult, EvInquiryResultRSSI, EvExtendedInquiryResult, EvInquiryComplete:
			return true
		}
		return false
	})
	defer h.unwatch(w)
	units := int(d / (1280 * time.Millisecond))
	if units < 1 {
		units = 1
	} else if units > 0x30 {
		units = 0x30
	}
	// GIAC, length, unlimited responses.
	if _, err := h.Command(OpInquiry, []byte{0x33, 0x8B, 0x9E, byte(units), 0}); err != nil {
		return nil, err
	}
	var found []Device
	add := func(dv Device) {
		for i := range found {
			if found[i].Addr == dv.Addr {
				if dv.Name == "" {
					dv.Name = found[i].Name
				}
				found[i] = dv
				return
			}
		}
		found = append(found, dv)
	}
	deadline := time.Duration(units)*1280*time.Millisecond + 5*time.Second
loop:
	for {
		e, err := h.next(w, deadline)
		if err != nil {
			return found, err
		}
		code, p := e[0], e[1:]
		switch code {
		case EvInquiryComplete:
			break loop
		case EvInquiryResult:
			for i := 0; i < int(p[0]) && 1+14*(i+1) <= len(p); i++ {
				r := p[1+14*i:]
				dv := Device{Class: uint32(r[9]) | uint32(r[10])<<8 | uint32(r[11])<<16, pageScanRep: r[6], clockOffset: le16(r[12:])}
				copy(dv.Addr[:], r)
				add(dv)
			}
		case EvInquiryResultRSSI:
			for i := 0; i < int(p[0]) && 1+14*(i+1) <= len(p); i++ {
				r := p[1+14*i:]
				dv := Device{Class: uint32(r[8]) | uint32(r[9])<<8 | uint32(r[10])<<16, pageScanRep: r[6], clockOffset: le16(r[11:]), RSSI: int8(r[13])}
				copy(dv.Addr[:], r)
				add(dv)
			}
		case EvExtendedInquiryResult:
			if len(p) >= 15 {
				r := p[1:]
				dv := Device{Class: uint32(r[8]) | uint32(r[9])<<8 | uint32(r[10])<<16, pageScanRep: r[6], clockOffset: le16(r[11:]), RSSI: int8(r[13])}
				copy(dv.Addr[:], r)
				dv.Name = eirName(r[14:])
				add(dv)
			}
		}
	}
	for i := range found {
		if found[i].Name == "" {
			if n, err := h.RemoteName(found[i]); err == nil {
				found[i].Name = n
			}
		}
	}
	return found, nil
}

// RemoteName asks a device its name.
func (h *Host) RemoteName(d Device) (string, error) {
	w := h.watch(1, func(code byte, p []byte) bool {
		return code == EvRemoteNameComplete && len(p) >= 7 && Addr(p[1:7]) == d.Addr
	})
	defer h.unwatch(w)
	p := make([]byte, 10)
	copy(p, d.Addr[:])
	p[6] = d.pageScanRep
	putLE16(p[8:], d.clockOffset|0x8000)
	if _, err := h.Command(OpRemoteNameRequest, p); err != nil {
		return "", err
	}
	e, err := h.next(w, 10*time.Second)
	if err != nil {
		return "", err
	}
	if e[1] != 0 {
		return "", Status(e[1])
	}
	name := e[8:]
	for i, b := range name {
		if b == 0 {
			name = name[:i]
			break
		}
	}
	return string(name), nil
}

// Connect opens an ACL link to a, or returns the existing one.
func (h *Host) Connect(a Addr) (*Conn, error) {
	h.mu.Lock()
	for _, c := range h.conns {
		if c.Addr == a {
			h.mu.Unlock()
			return c, nil
		}
	}
	h.mu.Unlock()
	w := h.watch(1, func(code byte, p []byte) bool {
		return code == EvConnectionComplete && len(p) >= 9 && Addr(p[3:9]) == a
	})
	defer h.unwatch(w)
	p := make([]byte, 13)
	copy(p, a[:])
	putLE16(p[6:], 0xCC18) // DM1, DH1, DM3, DH3, DM5, DH5
	p[8] = 0x01            // page scan repetition R1
	if !h.KeepCentral {
		p[12] = 0x01 // the device may take the central role
	}
	if _, err := h.Command(OpCreateConnection, p); err != nil {
		return h.existing(a, err)
	}
	e, err := h.next(w, 15*time.Second)
	if err != nil {
		return nil, err
	}
	if e[1] != 0 {
		return h.existing(a, Status(e[1]))
	}
	h.mu.Lock()
	c := h.conns[le16(e[2:])&0x0FFF]
	h.mu.Unlock()
	if c == nil {
		return nil, errors.New("hci: the link went at once")
	}
	return c, nil
}

// existing returns the link to a when err says it already exists: the
// device paged us at the same time and its link isn't reported yet.
func (h *Host) existing(a Addr, err error) (*Conn, error) {
	if err != Status(0x0B) {
		return nil, err
	}
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if c := h.Conn(a); c != nil {
			return c, nil
		}
	}
	return nil, err
}

// SetSupervisionTimeout sets the link supervision timeout. Only the central may set it.
func (c *Conn) SetSupervisionTimeout(d time.Duration) error {
	slots := min(max(d/(625*time.Microsecond), 1), 0xFFFF)
	p := make([]byte, 4)
	putLE16(p, c.Handle)
	putLE16(p[2:], uint16(slots))
	_, err := c.h.Command(OpWriteLinkSupervision, p)
	return err
}

// TakeCentral asks for a role switch so this side becomes central.
func (c *Conn) TakeCentral() error {
	h := c.h
	policy := func(v byte) error {
		_, err := h.Command(OpWriteLinkPolicy, []byte{byte(c.Handle), byte(c.Handle >> 8), v, 0})
		return err
	}
	if err := policy(byte(h.LinkPolicy) | 0x01); err != nil {
		return err
	}
	defer policy(byte(h.LinkPolicy))
	w := h.watch(1, func(code byte, p []byte) bool {
		return code == EvRoleChange && len(p) >= 8 && Addr(p[1:7]) == c.Addr
	})
	defer h.unwatch(w)
	p := make([]byte, 7)
	copy(p, c.Addr[:])
	if _, err := h.Command(OpSwitchRole, p); err != nil {
		return err
	}
	e, err := c.wait(w, 5*time.Second)
	if err != nil {
		return err
	}
	if e[1] != 0 {
		return Status(e[1])
	}
	if e[8] != 0 {
		return errors.New("hci: the device kept the central role")
	}
	return nil
}

// Sniff asks for sniff mode (intervals in 625 µs slots). Needs Host.LinkPolicy bit 2.
func (c *Conn) Sniff(maxSlots, minSlots, attempt, timeout uint16) error {
	p := make([]byte, 10)
	putLE16(p, c.Handle)
	putLE16(p[2:], maxSlots)
	putLE16(p[4:], minSlots)
	putLE16(p[6:], attempt)
	putLE16(p[8:], timeout)
	_, err := c.h.Command(OpSniffMode, p)
	return err
}

// RSSI is the link's RSSI: dB relative to the golden receive range, not dBm.
func (c *Conn) RSSI() (int8, error) {
	ret, err := c.h.Command(OpReadRSSI, []byte{byte(c.Handle), byte(c.Handle >> 8)})
	if err != nil {
		return 0, err
	}
	if len(ret) < 4 {
		return 0, errors.New("hci: short RSSI reply")
	}
	return int8(ret[3]), nil
}

// ExitSniff returns the link to active mode.
func (c *Conn) ExitSniff() error {
	_, err := c.h.Command(OpExitSniffMode, []byte{byte(c.Handle), byte(c.Handle >> 8)})
	return err
}

// DisconnectAll ends every link at once, so devices notice before their timeout.
func (h *Host) DisconnectAll() {
	h.mu.Lock()
	conns := make([]*Conn, 0, len(h.conns))
	for _, c := range h.conns {
		conns = append(conns, c)
	}
	h.mu.Unlock()
	for _, c := range conns {
		h.Command(OpDisconnect, []byte{byte(c.Handle), byte(c.Handle >> 8), 0x15}) // powering off
	}
}

// Secure authenticates (pairing if needed) and encrypts the link.
// LMP collisions are retried. A failed re-pairing keeps the old key.
func (c *Conn) Secure() error {
	err := c.secure()
	for i := 0; i < 3 && collided(err); i++ {
		time.Sleep(time.Duration(200+time.Now().UnixNano()%300) * time.Millisecond)
		err = c.secure()
	}
	if err == Status(0x05) || err == Status(0x06) {
		c.h.mu.Lock()
		c.h.anew, c.h.anewSet = c.Addr, true
		c.h.mu.Unlock()
		err = c.secure()
		c.h.mu.Lock()
		c.h.anewSet = false
		c.h.mu.Unlock()
	}
	return err
}

// collided reports an LMP transaction collision (worth retrying).
func collided(err error) bool {
	return err == Status(0x23) || err == Status(0x2A)
}

func (c *Conn) secure() error {
	h := c.h
	hp := []byte{byte(c.Handle), byte(c.Handle >> 8)}
	w := h.watch(1, func(code byte, p []byte) bool {
		return code == EvAuthenticationComplete && len(p) >= 3 && le16(p[1:])&0x0FFF == c.Handle
	})
	if _, err := h.Command(OpAuthenticationRequest, hp); err != nil {
		h.unwatch(w)
		return err
	}
	e, err := c.wait(w, 30*time.Second)
	h.unwatch(w)
	if err != nil {
		return err
	}
	if e[1] != 0 {
		return Status(e[1])
	}
	w = h.watch(1, func(code byte, p []byte) bool {
		return code == EvEncryptionChange && len(p) >= 4 && le16(p[1:])&0x0FFF == c.Handle
	})
	defer h.unwatch(w)
	if _, err := h.Command(OpSetConnectionEncrypt, append(hp, 1)); err != nil {
		return err
	}
	e, err = c.wait(w, 10*time.Second)
	if err != nil {
		return err
	}
	if e[1] != 0 {
		return Status(e[1])
	}
	if e[4] == 0 {
		return errors.New("hci: the link stayed unencrypted")
	}
	return nil
}

func (c *Conn) wait(w *waiter, d time.Duration) ([]byte, error) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case p := <-w.ch:
		return p, nil
	case <-t.C:
		return nil, errTimeout
	case <-c.closed:
		return nil, c.Reason()
	case <-c.h.done:
		return nil, ErrClosed
	}
}

// Close ends the link.
func (c *Conn) Close() error {
	select {
	case <-c.closed:
		return nil
	default:
	}
	_, err := c.h.Command(OpDisconnect, []byte{byte(c.Handle), byte(c.Handle >> 8), 0x13})
	if err != nil {
		return err
	}
	select {
	case <-c.closed:
	case <-time.After(5 * time.Second):
		select {
		case <-c.h.done:
		default:
			h := c.h
			h.mu.Lock()
			stuck := c.stuck
			h.mu.Unlock()
			if stuck {
				// Ending the link didn't help: the controller has stopped.
				c.h.fail(errControllerStuck)
			}
		}
	}
	return nil
}

var errControllerStuck = errors.New("hci: the controller neither sends nor ends a link")

// ErrLinkGone is returned when sending on an ended link.
var ErrLinkGone = errors.New("hci: link gone")

// ErrLinkStuck is returned when the controller gives no buffer back; the link is ended.
var ErrLinkStuck = errors.New("hci: link stuck (the controller sends nothing)")

const stuckAfter = 3 * time.Second

// Send sends one L2CAP packet, split into ACL packets, waiting for buffers. No allocation.
func (c *Conn) Send(pdu []byte) error {
	h := c.h
	h.txMu.Lock()
	defer h.txMu.Unlock()
	first := true
	for len(pdu) > 0 || first {
		n := len(pdu)
		if n > h.aclMax {
			n = h.aclMax
		}
		h.mu.Lock()
		since := time.Now()
		for h.aclFree == 0 && h.err == nil && h.conns[c.Handle] == c {
			if time.Since(since) >= stuckAfter {
				// No buffers coming back: end the link so the controller drops them.
				stuck, at := c.stuck, c.stuckAt
				if !stuck {
					c.stuck, c.stuckAt = true, time.Now()
				}
				h.mu.Unlock()
				if !stuck {
					go c.Close()
				} else if time.Since(at) > 15*time.Second {
					go h.fail(errControllerStuck)
				}
				return ErrLinkStuck
			}
			h.aclCond.Wait() // woken by a completed packet, or the host's tick
		}
		if h.err != nil || h.conns[c.Handle] != c {
			h.mu.Unlock()
			return ErrLinkGone
		}
		h.aclFree--
		h.unacked[c.Handle]++
		h.mu.Unlock()

		pb := uint16(0x01) // continuing
		if first {
			pb = 0x00 // first, not automatically flushable (as btstack)
		}
		b := h.txBuf[:5+n]
		b[0] = PktACL
		putLE16(b[1:], c.Handle|pb<<12)
		putLE16(b[3:], uint16(n))
		copy(b[5:], pdu[:n])
		if err := h.t.Send(b); err != nil {
			return err
		}
		pdu = pdu[n:]
		first = false
	}
	return nil
}

// MaxSend is the L2CAP bytes that fit in one ACL packet.
func (h *Host) MaxSend() int { return h.aclMax }
