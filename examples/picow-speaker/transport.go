// SPDX-License-Identifier: BSD-3-Clause

//go:build tinygo

package main

import (
	"sync"
	"time"

	"github.com/soypat/cyw43439"
)

// transport is an hci.Transport (H4) on the CYW43439.
type transport struct {
	dev *cyw43439.Device
	mu  sync.Mutex
}

func (t *transport) Send(pkt []byte) error {
	for tries := 0; ; tries++ {
		t.mu.Lock()
		_, err := t.dev.WriteHCI(pkt)
		t.mu.Unlock()
		if err == nil {
			return nil
		}
		// The chip is busy: wait.
		if err.Error() != "cyw: HCI write ring buffer full" || tries > 2000 {
			return err
		}
		time.Sleep(500 * time.Microsecond)
	}
}

func (t *transport) Recv(buf []byte) (int, error) {
	buf = buf[:len(buf)&^3] // the driver reads in words
	for {
		t.mu.Lock()
		if t.dev.BufferedHCI() > 0 {
			n, err := t.dev.ReadHCI(buf)
			t.mu.Unlock()
			if err != nil {
				println("bluetooth read:", err.Error())
				continue
			}
			if n > 0 {
				return n, nil
			}
			continue
		}
		t.mu.Unlock()
		// Nothing in: yield.
		time.Sleep(time.Millisecond)
	}
}
