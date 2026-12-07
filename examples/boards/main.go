// Command boards is a CI compile check for nRF52 and ESP32; not meant to run.
package main

import (
	"errors"

	"github.com/wieoapps/tinygo-bluetooth-classic/a2dp"
	"github.com/wieoapps/tinygo-bluetooth-classic/hci"
	"github.com/wieoapps/tinygo-bluetooth-classic/sbc"
)

// none is a transport with no controller behind it.
type none struct{}

func (none) Send([]byte) error        { return errors.New("no controller") }
func (none) Recv([]byte) (int, error) { return 0, errors.New("no controller") }

func main() {
	h := hci.New(none{}, hci.MemKeys{})
	if err := h.Init(); err != nil {
		println("boards:", err.Error())
	}
	_ = a2dp.NewSource(h)
	_ = a2dp.NewSink(h)
	if enc, err := sbc.NewFixedEncoder(sbc.Config{}); err == nil {
		_ = enc
	}
	_ = sbc.NewDecoder()
}
