// Copyright (c) the go-widgets/android authors. All rights reserved.
//
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package android

import (
	"testing"

	"github.com/go-widgets/toolkit"
)

// sendScheme writes one MsgColorScheme from the fake host.
func sendScheme(t *testing.T, host *fakeHost, body ...byte) {
	t.Helper()
	if err := WriteMessage(host.conn, MsgColorScheme, body); err != nil {
		t.Fatalf("sending a color scheme: %v", err)
	}
}

// A host that sends the scheme ahead of the geometry has it readable as soon as
// Dial returns, which is before any frame.
func TestClientKnowsTheSchemeWhenDialReturns(t *testing.T) {
	host := newFakeHost(t, 100, 100)
	go func() {
		conn, err := host.ln.Accept()
		if err != nil {
			return
		}
		_ = WriteMessage(conn, MsgColorScheme, []byte{byte(ColorSchemeDark)})
		_ = WriteMessage(conn, MsgConfig, EncodeConfig(Config{W: 100, H: 100, BufPath: host.path}))
	}()
	c, err := Dial("test", nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	if got := c.ColorScheme(); got != ColorSchemeDark {
		t.Fatalf("ColorScheme after Dial = %v, want dark", got)
	}
}

func TestClientFollowsTheColorScheme(t *testing.T) {
	// dialConfigured is an old host: it never mentions a scheme.
	host, c := dialConfigured(t, 100, 100)
	if got := c.ColorScheme(); got != ColorSchemeUnknown {
		t.Fatalf("under a host that sends none = %v, want unknown", got)
	}
	go func() { _ = c.Run(toolkit.NewVBox()) }()
	host.next() // seed frame

	// Each change posts exactly one frame. A repeat posts none, which the next
	// step would see as a frame ahead of its title.
	for _, want := range []ColorScheme{ColorSchemeDark, ColorSchemeLight, ColorSchemeUnknown} {
		sendScheme(t, host, byte(want))
		if typ, _ := host.next(); typ != MsgFrame {
			t.Fatalf("after a change to %v: message %#x, want MsgFrame", want, typ)
		}
		if got := c.ColorScheme(); got != want {
			t.Fatalf("ColorScheme = %v, want %v", got, want)
		}
		sendScheme(t, host, byte(want))
		// The a11y answer proves the pump is past the repeat.
		if err := WriteMessage(host.conn, MsgA11yRequest, nil); err != nil {
			t.Fatalf("sending: %v", err)
		}
		if typ, _ := host.next(); typ != MsgA11yTree {
			t.Fatalf("after a repeated %v: message %#x, want MsgA11yTree", want, typ)
		}
	}
}

func TestClientRejectsAnEmptyColorScheme(t *testing.T) {
	host, c := dialConfigured(t, 100, 100)
	sendScheme(t, host)
	waitDone(t, c)
	if c.runErr != ErrShortPayload {
		t.Fatalf("runErr = %v, want ErrShortPayload", c.runErr)
	}
}
