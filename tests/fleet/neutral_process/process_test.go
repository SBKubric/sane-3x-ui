//go:build fleet_neutral_process

package main

import (
	"strings"
	"testing"
)

func TestListenAnnouncementOnlyAcceptsExactIPv4LoopbackOrigin(t *testing.T) {
	const good = "LISTEN https://127.0.0.1:49152\n"
	if origin, ok := parseListen(good); !ok || origin != "https://127.0.0.1:49152" {
		t.Fatal("valid loopback announcement rejected")
	}
	for _, raw := range []string{
		"", "LISTEN https://127.0.0.1:0\n", "LISTEN https://127.0.0.1:65536\n", "LISTEN https://127.0.0.1:0443\n",
		"LISTEN https://127.0.0.1:+443\n", "LISTEN https://127.0.0.1:443/\n", "LISTEN https://127.0.0.1:443?q=x\n",
		"LISTEN https://127.0.0.1:443\r\n", "LISTEN https://127.0.0.1:443", "LISTEN https://127.0.0.2:443\n",
		"LISTEN https://localhost:443\n", "LISTEN https://0.0.0.0:443\n", "LISTEN https://[::1]:443\n", "LISTEN http://127.0.0.1:443\n",
		"LISTEN https://user@127.0.0.1:443\n", good + "extra\n",
	} {
		if _, ok := parseListen(raw); ok {
			t.Fatal("invalid or nonloopback announcement accepted")
		}
	}
}

func TestBoundedOutputWakesOnFullLineOrOverflow(t *testing.T) {
	for _, ends := range []bool{false, true} {
		out := outputCapture{ready: make(chan struct{})}
		part := "LISTEN "
		if n, err := out.Write([]byte(part)); err != nil || n != len(part) {
			t.Fatal("capture did not consume first chunk")
		}
		select {
		case <-out.ready:
			t.Fatal("capture woke before a line or an overflow")
		default:
		}
		second := strings.Repeat("x", maxChildOutput+1)
		if ends {
			second = "https://127.0.0.1:1234\n"
		}
		if n, err := out.Write([]byte(second)); err != nil || n != len(second) {
			t.Fatal("capture did not drain next chunk")
		}
		select {
		case <-out.ready:
		default:
			t.Fatal("capture failed to publish the complete line or overflow")
		}
		value, overflow := out.snapshot()
		if len(value) > maxChildOutput || overflow == ends || (ends && value != part+second) {
			t.Fatal("capture kept the wrong amount of output")
		}
	}
}
