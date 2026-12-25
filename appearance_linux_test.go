// Copyright (c) the go-widgets/android authors. All rights reserved.
//
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package android

import (
	"bytes"
	"testing"
	"time"

	"github.com/go-widgets/toolkit"
	"github.com/go-widgets/toolkit/scene"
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
	// An incremental root, which posts nothing when nothing changed, so a second
	// seed frame (Dial returning before the pump has painted) cannot get in.
	go func() { _ = c.Run(scene.NewHostRoot(toolkit.NewVBox())) }()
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

// whole is the damage a full repaint of a w x h surface posts.
func whole(t *testing.T, host *fakeHost, w, h int) {
	t.Helper()
	typ, body := host.next()
	if typ != MsgFrame {
		t.Fatalf("message %#x, want MsgFrame", typ)
	}
	if want := EncodeFrame(Rect{W: w, H: h}); !bytes.Equal(body, want) {
		t.Fatalf("damage = %v, want the whole surface %v", body, want)
	}
}

func firstPixel(c *Client) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.buf[:4])
}

// An incremental root has nothing dirty when the scheme changes, so without a
// forced repaint no frame would be posted at all.
func TestClientRepaintsAnIncrementalRootOnASchemeChange(t *testing.T) {
	host, c := dialConfigured(t, 100, 100)
	go func() { _ = c.Run(scene.NewHostRoot(toolkit.NewVBox())) }()
	whole(t, host, 100, 100) // seed

	sendScheme(t, host, byte(ColorSchemeDark))
	whole(t, host, 100, 100)
}

// The callback may swap the theme, and the surface, margins included, follows.
func TestClientSchemeCallbackCanChangeTheTheme(t *testing.T) {
	host, c := dialConfigured(t, 100, 100)
	seen := make(chan ColorScheme, 4)
	c.OnColorSchemeChange(func(s ColorScheme) {
		if got := c.ColorScheme(); got != s {
			t.Errorf("ColorScheme inside the callback = %v, want %v", got, s)
		}
		c.SetTheme(toolkit.DefaultLight())
		seen <- s
	})
	go func() { _ = c.Run(scene.NewHostRoot(toolkit.NewVBox())) }()
	whole(t, host, 100, 100)
	if err := WriteMessage(host.conn, MsgInsets, EncodeInsets(Insets{Top: 10})); err != nil {
		t.Fatalf("sending: %v", err)
	}
	host.next() // the insets frame

	sendScheme(t, host, byte(ColorSchemeLight))
	// One frame: the change's own, painted after the callback, serves the
	// repaint SetTheme asked for too.
	whole(t, host, 100, 100)
	if got := <-seen; got != ColorSchemeLight {
		t.Fatalf("callback saw %v, want light", got)
	}
	light := toolkit.DefaultLight().Background
	// The corner is in the top margin.
	if got := firstPixel(c); got[1] != light.G {
		t.Fatalf("margin pixel = %v, want the light background %v", got, light)
	}

	// nil removes the callback, and SetTheme(nil) goes back to the default.
	c.OnColorSchemeChange(nil)
	sendScheme(t, host, byte(ColorSchemeDark))
	whole(t, host, 100, 100)
	c.SetTheme(nil)
	whole(t, host, 100, 100)
	if dark := toolkit.DefaultDark().Background; firstPixel(c)[1] != dark.G {
		t.Fatalf("margin pixel = %v, want the dark background %v", firstPixel(c), dark)
	}
	if len(seen) != 0 {
		t.Fatal("a removed callback was called")
	}
}

// A change that arrives while the Activity is paused is painted whole on resume.
func TestClientRepaintsAfterAChangeWhilePaused(t *testing.T) {
	host, c := dialConfigured(t, 100, 100)
	go func() { _ = c.Run(scene.NewHostRoot(toolkit.NewVBox())) }()
	whole(t, host, 100, 100)
	if err := WriteMessage(host.conn, MsgLifecycle, []byte{LifecyclePause}); err != nil {
		t.Fatalf("sending: %v", err)
	}
	sendScheme(t, host, byte(ColorSchemeDark))
	if err := WriteMessage(host.conn, MsgLifecycle, []byte{LifecycleResume}); err != nil {
		t.Fatalf("sending: %v", err)
	}
	whole(t, host, 100, 100)
}

// A theme set before Run must be in the seed frame, margins included, even for
// an incremental root.
func TestClientSeedFrameShowsTheThemeInTheMargins(t *testing.T) {
	host, c := dialConfigured(t, 100, 100)
	if err := WriteMessage(host.conn, MsgInsets, EncodeInsets(Insets{Top: 10})); err != nil {
		t.Fatalf("sending: %v", err)
	}
	// The a11y answer proves the pump is past the insets.
	if err := WriteMessage(host.conn, MsgA11yRequest, nil); err != nil {
		t.Fatalf("sending: %v", err)
	}
	if typ, _ := host.next(); typ != MsgA11yTree {
		t.Fatalf("message %#x, want MsgA11yTree", typ)
	}
	c.SetTheme(toolkit.DefaultLight())
	go func() { _ = c.Run(scene.NewHostRoot(toolkit.NewVBox())) }()
	whole(t, host, 100, 100)
	light := toolkit.DefaultLight().Background
	if got := firstPixel(c); got[1] != light.G {
		t.Fatalf("margin pixel = %v, want the light background %v", got, light)
	}
}

// What the callback is allowed to do, while the animation loop ticks and paints.
// It is meant for -race.
func TestClientSchemeCallbackWhileAnimating(t *testing.T) {
	host, c := dialConfigured(t, 100, 100)
	spinner := toolkit.NewSpinner()
	spinner.Active().Set(true)
	seen := make(chan struct{}, 1)
	const changes = 20
	n := 0
	c.OnColorSchemeChange(func(ColorScheme) {
		if n++; n == changes {
			c.Close()
		} else {
			c.SetTheme(toolkit.DefaultLight())
			c.Repaint()
		}
		seen <- struct{}{}
	})
	go func() { _ = c.Run(spinner) }()
	host.next() // seed frame
	go func() {
		for {
			if _, _, err := ReadMessage(host.br); err != nil {
				return
			}
		}
	}()
	// An event is what starts the animation loop.
	if err := WriteMessage(host.conn, MsgTouch, EncodeTouch(Touch{Action: TouchDown})); err != nil {
		t.Fatalf("sending a touch: %v", err)
	}
	for i := range changes {
		// Longer than a frame interval, so ticks fall between the changes.
		time.Sleep(2 * frameInterval)
		sendScheme(t, host, byte(1+i%2))
		select {
		case <-seen:
		case <-time.After(testDeadline):
			t.Fatalf("change %d never reached the callback", i)
		}
	}
	waitDone(t, c)
}

func TestClientRejectsAnEmptyColorScheme(t *testing.T) {
	host, c := dialConfigured(t, 100, 100)
	sendScheme(t, host)
	waitDone(t, c)
	if c.runErr != ErrShortPayload {
		t.Fatalf("runErr = %v, want ErrShortPayload", c.runErr)
	}
}
