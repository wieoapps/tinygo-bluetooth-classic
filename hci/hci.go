// SPDX-License-Identifier: BSD-3-Clause

// Package hci is the host side of the Host Controller Interface: it drives
// the controller, finds and pairs devices, and carries ACL data.
// No reflection, no fmt, no allocation per outgoing packet (for TinyGo).
package hci

import (
	"errors"
	"strconv"
)

// Addr is a device address in wire order (least significant byte first).
type Addr [6]byte

// String formats the address as "AA:BB:CC:DD:EE:FF".
func (a Addr) String() string {
	const hex = "0123456789ABCDEF"
	b := make([]byte, 0, 17)
	for i := 5; i >= 0; i-- {
		b = append(b, hex[a[i]>>4], hex[a[i]&15])
		if i > 0 {
			b = append(b, ':')
		}
	}
	return string(b)
}

// ParseAddr parses "AA:BB:CC:DD:EE:FF".
func ParseAddr(s string) (Addr, error) {
	var a Addr
	if len(s) != 17 {
		return a, errors.New("hci: bad address " + strconv.Quote(s))
	}
	for i := 0; i < 6; i++ {
		v, err := strconv.ParseUint(s[i*3:i*3+2], 16, 8)
		if err != nil || i < 5 && s[i*3+2] != ':' {
			return a, errors.New("hci: bad address " + strconv.Quote(s))
		}
		a[5-i] = byte(v)
	}
	return a, nil
}

// H4 packet types.
const (
	PktCommand = 0x01
	PktACL     = 0x02
	PktSCO     = 0x03
	PktEvent   = 0x04
)

// Transport carries packets to and from the controller.
type Transport interface {
	// Send writes one packet, type byte first.
	Send(pkt []byte) error
	// Recv blocks for one packet and copies it, type byte first, into buf.
	Recv(buf []byte) (int, error)
}

// Command opcodes (OGF<<10 | OCF).
const (
	OpInquiry                  = 0x0401
	OpInquiryCancel            = 0x0402
	OpCreateConnection         = 0x0405
	OpDisconnect               = 0x0406
	OpAcceptConnection         = 0x0409
	OpRejectConnection         = 0x040A
	OpLinkKeyReply             = 0x040B
	OpLinkKeyNegativeReply     = 0x040C
	OpPINCodeReply             = 0x040D
	OpPINCodeNegativeReply     = 0x040E
	OpAuthenticationRequest    = 0x0411
	OpSetConnectionEncrypt     = 0x0413
	OpRemoteNameRequest        = 0x0419
	OpIOCapabilityReply        = 0x042B
	OpUserConfirmationReply    = 0x042C
	OpUserConfirmationNeg      = 0x042D
	OpIOCapabilityNegReply     = 0x0434
	OpSniffMode                = 0x0803
	OpExitSniffMode            = 0x0804
	OpReadRSSI                 = 0x1405
	OpSwitchRole               = 0x080B
	OpWriteLinkPolicy          = 0x080D
	OpWriteDefaultLinkPolicy   = 0x080F
	OpSetEventMask             = 0x0C01
	OpReset                    = 0x0C03
	OpWriteLocalName           = 0x0C13
	OpWritePageTimeout         = 0x0C18
	OpWriteLinkSupervision     = 0x0C37
	OpSetAFHClassification     = 0x0C3F
	OpWriteScanEnable          = 0x0C1A
	OpWriteInquiryScanActivity = 0x0C1E
	OpWriteInquiryScanType     = 0x0C43
	OpWriteClassOfDevice       = 0x0C24
	OpWriteInquiryMode         = 0x0C45
	OpWriteExtendedInquiry     = 0x0C52
	OpWriteSimplePairingMode   = 0x0C56
	OpReadLocalVersion         = 0x1001
	OpReadBufferSize           = 0x1005
	OpReadBDAddr               = 0x1009
)

// Event codes.
const (
	EvInquiryComplete         = 0x01
	EvInquiryResult           = 0x02
	EvConnectionComplete      = 0x03
	EvConnectionRequest       = 0x04
	EvDisconnectionComplete   = 0x05
	EvAuthenticationComplete  = 0x06
	EvRemoteNameComplete      = 0x07
	EvEncryptionChange        = 0x08
	EvCommandComplete         = 0x0E
	EvCommandStatus           = 0x0F
	EvRoleChange              = 0x12
	EvNumCompletedPackets     = 0x13
	EvModeChange              = 0x14
	EvPINCodeRequest          = 0x16
	EvLinkKeyRequest          = 0x17
	EvLinkKeyNotification     = 0x18
	EvInquiryResultRSSI       = 0x22
	EvExtendedInquiryResult   = 0x2F
	EvIOCapabilityRequest     = 0x31
	EvIOCapabilityResponse    = 0x32
	EvUserConfirmationRequest = 0x33
	EvSimplePairingComplete   = 0x36
)

// Status is a controller's error code.
type Status byte

func (s Status) Error() string {
	switch s {
	case 0x02:
		return "hci: unknown connection"
	case 0x04:
		return "hci: page timeout (the device didn't answer)"
	case 0x05:
		return "hci: authentication failure"
	case 0x06:
		return "hci: PIN or key missing"
	case 0x08:
		return "hci: connection timeout"
	case 0x0B:
		return "hci: connection already exists"
	case 0x0C:
		return "hci: command disallowed"
	case 0x13:
		return "hci: the device ended the connection"
	case 0x16:
		return "hci: connection ended by us"
	}
	return "hci: controller error 0x" + strconv.FormatUint(uint64(s), 16)
}

func le16(b []byte) uint16 { return uint16(b[0]) | uint16(b[1])<<8 }

func putLE16(b []byte, v uint16) { b[0], b[1] = byte(v), byte(v>>8) }

// ClassLoudspeaker is the class of device of a loudspeaker.
const ClassLoudspeaker = 0x240414

// ClassAudioSource is the class of device of a HiFi audio source.
const ClassAudioSource = 0x240428

// Device is a device found by Inquiry.
type Device struct {
	Addr        Addr
	Class       uint32
	Name        string
	RSSI        int8
	pageScanRep byte
	clockOffset uint16
}

// Audio reports whether the device renders audio (speaker, headphones).
func (d Device) Audio() bool { return d.Class>>8&0x1F == 0x04 }

func eirName(eir []byte) string {
	short := ""
	for i := 0; i+1 < len(eir); {
		n := int(eir[i])
		if n == 0 || i+1+n > len(eir) {
			break
		}
		switch eir[i+1] {
		case 0x09: // complete local name
			return string(eir[i+2 : i+1+n])
		case 0x08: // shortened local name
			short = string(eir[i+2 : i+1+n])
		}
		i += 1 + n
	}
	return short
}

// KeyStore keeps link keys of paired devices.
type KeyStore interface {
	Key(Addr) ([16]byte, bool)
	SetKey(Addr, [16]byte)
	DeleteKey(Addr)
}

// MemKeys is a KeyStore in memory.
type MemKeys map[Addr][16]byte

func (m MemKeys) Key(a Addr) ([16]byte, bool) { k, ok := m[a]; return k, ok }
func (m MemKeys) SetKey(a Addr, k [16]byte)   { m[a] = k }
func (m MemKeys) DeleteKey(a Addr)            { delete(m, a) }
