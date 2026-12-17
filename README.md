# tinygo-bluetooth-classic

Bluetooth Classic (BR/EDR) audio in pure Go for TinyGo and Go: A2DP
source and sink, AVDTP, AVRCP, SBC, and an AAC decoder.

Play music to Bluetooth speakers and headphones, and take their buttons
and volume, from a computer or a microcontroller; or be the speaker, and
take what a phone, computer or CD player plays. No C and no cgo, and no
dependencies outside the standard library.

## Status

Early. It plays on a Raspberry Pi Pico W and Pico 2 W, with their
CYW43439 radio (through
[github.com/soypat/cyw43439](https://github.com/soypat/cyw43439)), and on
a computer through the simulator (`sim`). The API may still change.

It has played to a small portable speaker (which needed the fallback for
speakers older than AVDTP 1.3), and for hours at a time to several
home speakers, from Pico Ws and Pico 2 Ws streaming next to their
Wi-Fi. Other speakers will have their quirks; the btsnoop log
(`hci.Snoop`) shows them. As a sink, a Pico W has taken a CD player's
and an iPhone's SBC streams.

It has run only on the Pico W and Pico 2 W. `hci.FromTinyGo` (for the
transports of tinygo.org/x/bluetooth's boards) is tested with simulated
transports, not yet on a board. CI also builds the stack for nRF52840 and
ESP32 boards, to keep the code portable: their own radios are Bluetooth
Low Energy only (the original ESP32 aside), so Bluetooth Classic there
needs a separate controller that speaks HCI, such as one on a UART.

Not here: Bluetooth Low Energy, an AAC encoder, HE-AAC, codecs other
than SBC and AAC (aptX, LDAC), and AVRCP's track information (titles,
artists: only that the track changed is here). A sink hands its stream's
frames on as they came; `sbc.Decoder` decodes SBC, `aac.Decoder` AAC.

## Packages

| Package  | What it does |
|----------|--------------|
| `hci`    | Talks to the radio: finds devices, connects, pairs (secure simple pairing, and PIN for old devices), keeps pairings in a `KeyStore`, carries data with flow control. Logs to btsnoop, which Wireshark opens. |
| `l2cap`  | The channels everything else runs on. |
| `sdp`    | Finds a device's services, and offers ours. |
| `avdtp`  | Sets up an audio stream with a speaker and carries it (both roles; delay reports). |
| `a2dp`   | Plays to speakers: `Source` finds, pairs, streams SBC, or AAC (frames made elsewhere) to a speaker that takes it; with `Supervision`, a speaker notices sooner that the source restarted or went out of reach, and takes it back. `Sink` is the other side: phones find, pair with (while `hci.Host.Pairable` allows) and play to it, and it hands each stream's SBC frames on undecoded, or AAC ones when it offers AAC (`OfferAAC`). |
| `avrcp`  | Remote control: the speaker's buttons (play, pause, next, previous) and its own volume (absolute volume, with its knob followed); a sink hears when the player changes track (`Session.WatchTrack`). |
| `aac`    | An AAC LC decoder (44.1 or 48 kHz, mono or stereo) in integers only, which allocates nothing per frame: real time on a Cortex-M0+ without an FPU (Pico W). It takes A2DP's LATM frames, or bare raw_data_blocks. |
| `sbc`    | The SBC encoder every Bluetooth speaker takes, which allocates nothing per frame; `NewFixedEncoder` is the same in integers only, fast enough for real time on a Cortex-M0+ without an FPU (Pico W). And an integer decoder. |
| `sim`    | Simulated controllers sharing a simulated air, at Bluetooth's data rate, which can be jammed. |
| `sim/speaker` | A simulated speaker that plays in real time and counts its stutters (`NewAAC`: one that takes AAC too). |

## Install

```sh
go get github.com/wieoapps/tinygo-bluetooth-classic
```

Go 1.24 or later, or TinyGo.

## Playing to a speaker

```go
h := hci.New(transport, keys) // your radio, and where pairings are kept
src := a2dp.NewSource(h)
src.OnButton = func(st *avdtp.Stream, b avrcp.Button) { log.Println("pressed", b) }
if err := h.Init(); err != nil {
	log.Fatal(err)
}

speakers, _ := src.Speakers(8 * time.Second) // in pairing mode, or paired before
st, err := src.Connect(speakers[0].Addr)      // pairs the first time
if err != nil {
	log.Fatal(err)
}
src.SetVolume(st, 60) // 0-127, if the speaker has a volume to set

enc, _ := sbc.NewEncoder(st.Config.Codec(a2dp.MaxBitpool))
// … encode 16-bit PCM into frames, and send them as their time comes:
st.Send(frames, n, timestamp)
```

With `src.AAC = true`, a speaker that takes AAC LC at 44.1 kHz stereo
gets an AAC stream (`st.Codec == avdtp.CodecAAC`, `st.AAC` its
settings). The frames come ready-made, as LATM AudioMuxElements with
their StreamMuxConfig in each, 1024 samples a frame:

```go
st.SendAAC(element, timestamp) // in pieces when it's bigger than a packet
```

## Being a speaker

```go
h := hci.New(transport, keys)
h.Name = "Living room"
sink := a2dp.NewSink(h)
h.Pairable = func(hci.Addr) bool { return pairingOpen } // new devices pair only while you allow
sink.OnStream = func(st *avdtp.Stream) {
	for st.Streaming() {
		m, err := st.Read(500 * time.Millisecond)
		if err != nil {
			continue // a pause, or the stream ending
		}
		// m.Frames: m.N SBC frames, as the phone sent them
	}
}
h.Init()
h.SetScan(true, true) // connectable, and discoverable while pairing
```

With `sink.OfferAAC(true)`, phones that send AAC (an iPhone does) send
it instead of SBC: `st.Codec == avdtp.CodecAAC`, `st.AAC` its settings,
and each `Read` one frame, an LATM AudioMuxElement of 1024 samples:

```go
dec := aac.NewDecoder()
pcm := make([]int16, 2*aac.FrameSamples)
// for each m from st.Read:
dec.DecodeLATM(m.Frames, pcm) // stereo, at dec.Config().SampleRate
```

A stream is either codec, and an AAC stream takes its SBC end point's
place: `NewSinkFor`'s sources still play one stream each.

## Transports

The transport is anything that carries HCI packets as H4
(`hci.Transport`): a Pico W's CYW43439, or `sim`'s controllers.
A board that [tinygo.org/x/bluetooth](https://github.com/tinygo-org/bluetooth)
drives over HCI gives its transport to `hci.FromTinyGo`, and this stack
runs on it too:

```go
h := hci.New(hci.FromTinyGo(boardTransport, 0), keys)
```

## Without a radio

```go
air := sim.NewAir()
spk, _ := speaker.New(air, hci.Addr{6, 5, 4, 3, 2, 1}, "Test speaker")
h := hci.New(air.Controller(hci.Addr{1, 2, 3, 4, 5, 6}), hci.MemKeys{})
src := a2dp.NewSource(h)
h.Init()
st, _ := src.Connect(spk.Host.Addr())
// … spk.Stats() says what it got and whether it ran dry; spk.SBC() is
// every frame, which sbc.Decoder (or ffmpeg -f sbc) decodes.
```

## Examples

In [examples](examples), a module of its own, so this one needs nothing
outside the standard library:

- [simulated](examples/simulated): plays a tone to a simulated speaker
  for a few seconds and says what the speaker heard.

  ```sh
  cd examples && go run ./simulated
  ```

- [picow-speaker](examples/picow-speaker): a Pico W or Pico 2 W plays a
  tone on a Bluetooth speaker, by its address (`speakerAddr` at the top).

  ```sh
  cd examples && tinygo flash -target=pico-w -scheduler=tasks -monitor ./picow-speaker
  ```

The test workflow builds them for the Pico W and the Pico 2 W.

## Tests

```sh
go test ./...
tinygo test ./sbc/... ./avdtp/... ./l2cap/... ./sdp/... ./sim/... ./a2dp/... ./aac/...
```

The tests pair, reconnect with a saved key, meet a speaker that forgot
us, play a tone, jam the air, talk to an older speaker's AVDTP, and use
the remote control, and stream AAC to a sink, all on the simulator. Some
decode the SBC with ffmpeg: `ffmpeg` on the PATH, or the one `FFMPEG`
names (`FFMPEG=/path/to/ffmpeg go test ./...`). Without ffmpeg (and under
TinyGo) those are skipped. The AAC decoder's tests need no ffmpeg: they
compare it with ffmpeg's decoding of the frames in `aac/testdata`.

## Hardware notes

On the Pico W and Pico 2 W the radio is the CYW43439, which does Wi-Fi
and Bluetooth on one antenna. Bluetooth alone works with
github.com/soypat/cyw43439 as released. Wi-Fi and Bluetooth together
need fixes to that driver that are being proposed upstream; until they
are in a release, streaming next to Wi-Fi can stall or hang the chip.

The released driver sends at most 256 bytes to the radio at a time,
headers included, so set `hci.Host.ACLLimit = 247` and the host splits
what it sends to fit (the picow-speaker example does).

The driver wants TinyGo's tasks scheduler (`-scheduler=tasks`).

## Contributing

Issues and pull requests are welcome. A btsnoop log (`hci.Snoop`) helps
with a speaker that misbehaves.

## License

BSD 3-Clause, see [LICENSE](LICENSE).

Bluetooth® is a registered trademark of Bluetooth SIG, Inc. This is a
community project: it is not affiliated with or endorsed by the TinyGo
project or the Bluetooth SIG, and it has not been through Bluetooth
qualification.
