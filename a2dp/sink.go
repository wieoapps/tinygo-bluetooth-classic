// SPDX-License-Identifier: BSD-3-Clause

package a2dp

import (
	"errors"
	"sync/atomic"
	"time"

	"github.com/wieoapps/tinygo-bluetooth-classic/avdtp"
	"github.com/wieoapps/tinygo-bluetooth-classic/avrcp"
	"github.com/wieoapps/tinygo-bluetooth-classic/hci"
	"github.com/wieoapps/tinygo-bluetooth-classic/l2cap"
	"github.com/wieoapps/tinygo-bluetooth-classic/sdp"
)

// ErrNoSource means the device has no free audio source end point.
var ErrNoSource = errors.New("a2dp: no audio source to play from")

// SinkSBC is the SBC a Sink takes: 44.1 or 48 kHz, any mode, up to MaxBitpool.
var SinkSBC = avdtp.SBC{
	Freqs:      avdtp.Freq44100 | avdtp.Freq48000,
	Modes:      0x0F,
	Blocks:     0xF0,
	Subbands:   0x0C,
	Alloc:      0x03,
	MinBitpool: 2,
	MaxBitpool: MaxBitpool,
}

// SinkAAC is the AAC a Sink takes when it offers AAC (OfferAAC): AAC LC
// (MPEG-2 or MPEG-4), 44.1 or 48 kHz, mono or stereo, constant or variable
// bitrate up to 320 kbit/s, which package aac decodes.
var SinkAAC = avdtp.AAC{
	ObjectTypes: avdtp.AACMPEG2LC | avdtp.AACMPEG4LC,
	Freqs:       avdtp.AACFreq44100 | avdtp.AACFreq48000,
	Channels:    avdtp.AACMono | avdtp.AACStereo,
	VBR:         true,
	Bitrate:     320000,
}

// Sink is the speaker side of a host. It takes SBC, and AAC when offered
// (OfferAAC), and hands the frames on undecoded (avdtp.Stream.Read); the
// stream's Codec says which.
type Sink struct {
	Host *hci.Host
	Mux  *l2cap.Mux
	AV   *avdtp.Agent
	EP   *avdtp.Endpoint   // the first of EPs
	EPs  []*avdtp.Endpoint // SBC: one per source that may be connected at once
	// EPsAAC are the AAC end points, one beside each of EPs: an AAC stream
	// takes its SBC end point's place.
	EPsAAC []*avdtp.Endpoint
	RC     *avrcp.Agent

	// OnStream is called in its own goroutine for each stream a source
	// starts; it reads until the stream stops. OnStop is told when it stops,
	// on a goroutine shared with other short callbacks: it must return soon.
	OnStream func(st *avdtp.Stream)
	OnStop   func(st *avdtp.Stream)
	// OnVolume is told the volume a source sets (0-127).
	OnVolume func(v byte)

	aac atomic.Bool // offered
}

// NewSink adds an A2DP sink with AVRCP to h. Call it before h.Init.
func NewSink(h *hci.Host) *Sink { return NewSinkFor(h, 1) }

// NewSinkFor is NewSink with end points for up to sources sources at once.
func NewSinkFor(h *hci.Host, sources int) *Sink {
	m := l2cap.New(h)
	m.MTU = 895 // 2-DH5's payload, less the headers: one radio packet each
	h.Class = hci.ClassLoudspeaker
	h.Services = []uint16{0x110B, 0x110E} // Audio Sink, A/V Remote Control
	if len(h.PINs) == 0 {
		// Common fixed PINs for devices without simple pairing.
		h.PINs = []string{"0000", "1234", "8888", "1111"}
	}
	s := &Sink{Host: h, Mux: m}
	n := max(sources, 1)
	for i := 0; i < n; i++ {
		ac := SinkAAC
		ep := &avdtp.Endpoint{SEID: byte(1 + i), Sink: true, Caps: avdtp.Caps{SBC: SinkSBC, DelayReporting: true}}
		aac := &avdtp.Endpoint{SEID: byte(1 + n + i), Sink: true, Caps: avdtp.Caps{Codec: avdtp.CodecAAC, AAC: &ac, DelayReporting: true}}
		aac.SetOffered(false) // until OfferAAC
		avdtp.Share(ep, aac)
		for _, e := range []*avdtp.Endpoint{ep, aac} {
			e.OnStart = func(st *avdtp.Stream) {
				if f := s.OnStream; f != nil {
					f(st)
				}
			}
			e.OnStop = func(st *avdtp.Stream) {
				if f := s.OnStop; f != nil {
					f(st)
				}
			}
		}
		s.EPs = append(s.EPs, ep)
		s.EPsAAC = append(s.EPsAAC, aac)
	}
	s.EP = s.EPs[0]
	s.AV = avdtp.New(m, append(append([]*avdtp.Endpoint(nil), s.EPs...), s.EPsAAC...)...)
	s.RC = avrcp.New(m)
	s.RC.OnSetVolume = func(v byte) {
		if f := s.OnVolume; f != nil {
			f(v)
		}
	}
	sdp.Serve(m,
		sdp.A2DP(0x00010001, true, h.Name),
		sdp.AVRCP(0x00010002, true, sdp.AVRCPMonitor, h.Name), // sources set our volume
		sdp.AVRCP(0x00010003, false, sdp.AVRCPPlayer, h.Name), // controller too: we watch the source's tracks
	)
	return s
}

// OfferAAC sets whether sources are offered AAC beside SBC (off at
// first). Sources that set up a stream afterwards see it; most take AAC
// when offered. A stream's Codec is then avdtp.CodecAAC, its AAC the
// settings, and each Read one frame: an LATM AudioMuxElement, which
// aac.Decoder.DecodeLATM decodes.
func (s *Sink) OfferAAC(on bool) {
	for _, ep := range s.EPsAAC {
		ep.SetOffered(on)
	}
	s.aac.Store(on)
}

// sourceWait is how long a called-back source may take to set up its own stream.
const sourceWait = 4 * time.Second

// Connect calls a paired source back and sets up a stream if the source
// doesn't within sourceWait (some wait to be asked). OnStream is told
// either way; the stream is nil if the source started its own meanwhile.
func (s *Sink) Connect(a hci.Addr) (*avdtp.Stream, error) {
	c, err := s.Host.Connect(a)
	if err != nil {
		return nil, err
	}
	if err := c.Secure(); err != nil {
		c.Close()
		return nil, err
	}
	l := s.Mux.Link(c)
	if l == nil {
		return nil, hci.ErrLinkGone
	}
	deadline := time.Now().Add(sourceWait)
	for time.Now().Before(deadline) {
		if sess := s.AV.SessionOn(l); sess != nil && sess.Stream() != nil {
			return s.take(sess.Stream())
		}
		time.Sleep(200 * time.Millisecond)
	}
	sess, err := s.AV.Connect(l)
	if err != nil {
		return nil, err
	}
	if st := sess.Stream(); st != nil {
		return s.take(st)
	}
	eps, err := sess.Discover()
	if err != nil {
		return nil, err
	}
	type source struct {
		seid byte
		caps avdtp.Caps
	}
	var lastErr error = ErrNoSource
	var sources []source
	for _, r := range eps {
		if r.Sink || !r.Audio || r.InUse {
			continue
		}
		caps, ok, err := sess.Capabilities(r.SEID)
		if err != nil {
			lastErr = err
			continue
		}
		if ok {
			sources = append(sources, source{r.SEID, caps})
		}
	}
	// AAC first when offered, as a source choosing would.
	for _, codec := range [2]byte{avdtp.CodecAAC, avdtp.CodecSBC} {
		if codec == avdtp.CodecAAC && !s.aac.Load() {
			continue
		}
		for _, r := range sources {
			if r.caps.Codec != codec {
				continue
			}
			var configure func(ep *avdtp.Endpoint) (*avdtp.Stream, error)
			ours := s.EPs
			if codec == avdtp.CodecAAC {
				cfg, err := avdtp.ChooseAAC(*r.caps.AAC, SinkAAC.Bitrate)
				if err != nil {
					lastErr = err
					continue
				}
				cfg.VBR = r.caps.AAC.VBR
				configure = func(ep *avdtp.Endpoint) (*avdtp.Stream, error) {
					return sess.ConfigureAAC(ep, r.seid, cfg, r.caps.DelayReporting)
				}
				ours = s.EPsAAC
			} else {
				cfg, err := avdtp.Choose(r.caps.SBC, s.EP.Caps.SBC.MaxBitpool)
				if err != nil {
					lastErr = err
					continue
				}
				configure = func(ep *avdtp.Endpoint) (*avdtp.Stream, error) {
					return sess.Configure(ep, r.seid, cfg, r.caps.DelayReporting)
				}
			}
			var st *avdtp.Stream
			err := error(avdtp.Error(0x13)) // no end point of ours free
			for _, ep := range ours {
				if st, err = configure(ep); err == nil || sess.Stream() != nil {
					break
				}
			}
			if err != nil {
				if sess.Stream() != nil {
					return s.take(sess.Stream()) // it set one up meanwhile
				}
				lastErr = err
				continue
			}
			if err := st.Start(); err != nil {
				st.Close()
				return nil, err
			}
			return st, nil
		}
	}
	return nil, lastErr
}

// take starts the source's own stream unless the source does.
func (s *Sink) take(st *avdtp.Stream) (*avdtp.Stream, error) {
	if err := st.WaitOpen(sourceWait); err != nil {
		return nil, err
	}
	time.Sleep(time.Second) // the source's own start, when it sends one
	if st.Streaming() {
		return nil, nil
	}
	if err := st.Start(); err != nil {
		return nil, err
	}
	return st, nil
}
