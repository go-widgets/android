// Copyright (c) the go-widgets/android authors. All rights reserved.
//
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

// A widget runs with the Client's lock held, so whatever it may call must not
// wait for that lock. Every wait here is bounded: a deadlock fails the test
// instead of hanging the suite.

package android

import (
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-widgets/painter"
	"github.com/go-widgets/toolkit"
)

// quiet is long enough for a repaint that was asked for to have been painted.
const quiet = 10 * frameInterval

// hookRoot is a root that runs the test's code where a widget's would run.
type hookRoot struct {
	recordingRoot
	draws   atomic.Int32
	onDraw  func(n int32)
	onEvent func()
	onTick  func()
	asked   atomic.Int32 // times asked whether it is animating
}

func (r *hookRoot) Draw(painter.Painter, *toolkit.Theme) {
	n := r.draws.Add(1)
	if r.onDraw != nil {
		r.onDraw(n)
	}
}

func (r *hookRoot) OnEvent(toolkit.Event) {
	if r.onEvent != nil {
		r.onEvent()
	}
}

func (r *hookRoot) Animating() bool {
	r.asked.Add(1)
	return r.onTick != nil
}
func (r *hookRoot) Tick(float64) {
	if r.onTick != nil {
		r.onTick()
	}
}

// bringUp dials a fake host and drains everything the client sends it. Unlike
// dialConfigured, its cleanup cannot hang on a deadlocked client.
func bringUp(t *testing.T) (*fakeHost, *Client) {
	t.Helper()
	host := newFakeHost(t, 64, 64)
	host.serve()
	c, err := Dial("test", nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() {
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			_ = c.Close()
		}()
		within(t, closed, "Close at the end of the test")
	})
	host.next() // ready
	go func() {
		for {
			if _, _, err := ReadMessage(host.br); err != nil {
				return
			}
		}
	}()
	return host, c
}

// within fails the test unless ch is closed or sent to before the deadline.
func within(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testDeadline):
		t.Errorf("%s: still waiting after %v", what, testDeadline)
	}
}

// drawn waits until the root has been drawn at least n times.
func drawn(t *testing.T, r *hookRoot, n int32) {
	t.Helper()
	end := time.Now().Add(testDeadline)
	for r.draws.Load() < n {
		if time.Now().After(end) {
			t.Fatalf("drawn %d times, want %d", r.draws.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func tell(t *testing.T, host *fakeHost, typ uint8, body []byte) {
	t.Helper()
	if err := WriteMessage(host.conn, typ, body); err != nil {
		t.Fatalf("sending %#x: %v", typ, err)
	}
}

// A Draw that always asks for another frame gets one each interval: it neither
// deadlocks, recurses nor spins.
func TestRepaintFromDraw(t *testing.T) {
	_, c := bringUp(t)
	var depth, deepest atomic.Int32
	root := &hookRoot{}
	root.onDraw = func(int32) {
		deepest.Store(max(deepest.Load(), depth.Add(1)))
		c.Repaint()
		depth.Add(-1)
	}
	go func() { _ = c.Run(root) }()
	drawn(t, root, 4)

	start, before := time.Now(), root.draws.Load()
	time.Sleep(20 * frameInterval)
	got := root.draws.Load() - before
	if limit := int32(time.Since(start)/frameInterval) + 2; got > limit {
		t.Fatalf("%d frames in %v, want at most %d", got, time.Since(start), limit)
	}
	if deepest.Load() != 1 {
		t.Fatalf("Draw was entered %d deep", deepest.Load())
	}
}

// One request made during a frame is served by exactly one later frame.
func TestRepaintOnceFromDraw(t *testing.T) {
	_, c := bringUp(t)
	root := &hookRoot{onDraw: func(n int32) {
		if n == 1 {
			c.Repaint()
			c.Repaint()
		}
	}}
	go func() { _ = c.Run(root) }()
	drawn(t, root, 2)
	time.Sleep(quiet)
	if got := root.draws.Load(); got != 2 {
		t.Fatalf("drawn %d times, want 2", got)
	}
}

// The path that hung go-widgets/application: a frame notices the new system
// scheme and hands it to a callback that sets a theme and repaints.
func TestRepaintFromASchemeChangeSeenWhileDrawing(t *testing.T) {
	host, c := bringUp(t)
	root := &hookRoot{}
	var seen ColorScheme // only Draw uses it
	followed := make(chan struct{})
	root.onDraw = func(int32) {
		if s := c.ColorScheme(); s != seen {
			seen = s
			c.SetTheme(toolkit.DefaultLight())
			c.Repaint()
			close(followed)
		}
	}
	go func() { _ = c.Run(root) }()
	drawn(t, root, 1)
	tell(t, host, MsgColorScheme, []byte{byte(ColorSchemeLight)})
	within(t, followed, "the frame that follows the scheme")
	drawn(t, root, 3) // the change's own, then the one the callback asked for
}

// everyMethod calls each public method a widget can, Run and Close apart.
func everyMethod(c *Client, full bool) {
	c.Repaint()
	c.SetTheme(toolkit.DefaultLight())
	c.SetFullBleed(full)
	c.SetTitle("from a widget")
	c.SetSoftKeyboard(false)
	c.OnColorSchemeChange(nil)
	_ = c.ColorScheme()
	_, _ = c.Size()
	_ = c.Density()
	_ = c.Insets()
	_ = c.String()
}

func TestPublicMethodsFromDraw(t *testing.T) {
	_, c := bringUp(t)
	done := make(chan struct{})
	root := &hookRoot{onDraw: func(n int32) {
		if n == 1 {
			everyMethod(c, true)
			close(done)
		}
	}}
	go func() { _ = c.Run(root) }()
	within(t, done, "the methods called from Draw")
	drawn(t, root, 2)
}

func TestPublicMethodsFromOnEventAndTick(t *testing.T) {
	for name, set := range map[string]func(*hookRoot, func()){
		"OnEvent": func(r *hookRoot, f func()) { r.onEvent = f },
		"Tick":    func(r *hookRoot, f func()) { r.onTick = f },
	} {
		t.Run(name, func(t *testing.T) {
			host, c := bringUp(t)
			done := make(chan struct{})
			var once sync.Once
			root := &hookRoot{}
			set(root, func() {
				once.Do(func() {
					everyMethod(c, true)
					close(done)
				})
			})
			go func() { _ = c.Run(root) }()
			drawn(t, root, 1)
			// A touch reaches OnEvent, and starts the loop that calls Tick.
			tell(t, host, MsgTouch, EncodeTouch(Touch{Action: TouchDown}))
			within(t, done, "the methods called from "+name)
		})
	}
}

// unmapped waits for the framebuffer to be released.
func unmapped(t *testing.T, c *Client) {
	t.Helper()
	end := time.Now().Add(testDeadline)
	for {
		c.mu.Lock()
		gone := c.buf == nil
		c.mu.Unlock()
		if gone {
			return
		}
		if time.Now().After(end) {
			t.Fatal("the framebuffer was never unmapped")
		}
		time.Sleep(time.Millisecond)
	}
}

// With no widget running, Close does not leave the unmap for later.
func TestCloseUnmapsBeforeReturning(t *testing.T) {
	_, c := bringUp(t)
	// The pump answered bringUp's last message; wait for it to let go of mu.
	c.mu.Lock()
	c.mu.Unlock()
	var released atomic.Bool
	real := unmapBuffer
	// Slow, so that an unmap left to another goroutine cannot finish in time.
	unmapBuffer = func(b []byte) error {
		time.Sleep(quiet)
		err := real(b)
		released.Store(true)
		return err
	}
	defer func() { unmapBuffer = real }()
	_ = c.Close()
	if !released.Load() {
		t.Error("Close returned with the framebuffer still mapped")
	}
	unmapped(t, c) // whoever unmaps is done with unmapBuffer before it is restored
}

// Close from a widget returns, ends Run, and the mapping is released once the
// widget has returned, not under its feet.
func TestCloseFromAWidget(t *testing.T) {
	for _, from := range []string{"Draw", "OnEvent"} {
		t.Run(from, func(t *testing.T) {
			host, c := bringUp(t)
			closeIt := func() {
				_ = c.Close()
				// A widget runs with mu held, so it may look.
				if c.buf == nil {
					t.Error("unmapped while the widget was still running")
				}
			}
			root := &hookRoot{}
			if from == "Draw" {
				root.onDraw = func(int32) { closeIt() }
			} else {
				root.onEvent = closeIt
			}
			ran := make(chan struct{})
			go func() {
				defer close(ran)
				_ = c.Run(root)
			}()
			if from == "OnEvent" {
				drawn(t, root, 1)
				tell(t, host, MsgTouch, EncodeTouch(Touch{Action: TouchDown}))
			}
			within(t, ran, "Run after Close from "+from)
			if !t.Failed() {
				unmapped(t, c)
				c.Repaint() // harmless on a closed client
			}
		})
	}
}

// Requests from other goroutines while a frame is being painted return at once,
// are not lost, and share one later frame.
func TestRepaintWhileAFrameIsInProgress(t *testing.T) {
	_, c := bringUp(t)
	entered, release := make(chan struct{}), make(chan struct{})
	root := &hookRoot{onDraw: func(n int32) {
		if n == 1 {
			close(entered)
			<-release
		}
	}}
	go func() { _ = c.Run(root) }()
	within(t, entered, "the first frame")

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				c.Repaint()
			}
		})
	}
	asked := make(chan struct{})
	go func() {
		wg.Wait()
		close(asked)
	}()
	within(t, asked, "Repaint during a frame")
	time.Sleep(quiet) // the painter is now waiting for the frame to end
	close(release)

	drawn(t, root, 2)
	time.Sleep(quiet)
	if got := root.draws.Load(); got != 2 {
		t.Fatalf("drawn %d times, want 2", got)
	}
}

// Repaint and the other methods race with pause, resume, a new surface and
// Close. It is meant for -race.
func TestConcurrentRepaintAcrossTheLifecycle(t *testing.T) {
	host, c := bringUp(t)
	root := &hookRoot{}
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		_ = c.Run(root)
	}()
	drawn(t, root, 1)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				everyMethod(c, i%2 == 0)
				time.Sleep(time.Millisecond)
			}
		})
	}
	for range 5 {
		tell(t, host, MsgLifecycle, []byte{LifecyclePause})
		time.Sleep(2 * frameInterval)
		tell(t, host, MsgConfig, EncodeConfig(Config{W: 48, H: 48, BufPath: host.path}))
		tell(t, host, MsgLifecycle, []byte{LifecycleResume})
		time.Sleep(2 * frameInterval)
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = c.Close()
	}()
	within(t, closed, "Close under load")
	within(t, ran, "Run after Close")
	close(stop)
	wg.Wait()
}

// Close from another goroutine does not let Run return under a Draw's feet, and
// nothing is drawn once it has.
func TestRunWaitsForTheDrawInProgress(t *testing.T) {
	_, c := bringUp(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var drawing atomic.Int32
	root := &hookRoot{}
	root.onDraw = func(n int32) {
		drawing.Add(1)
		defer drawing.Add(-1)
		if n == 2 {
			close(entered)
			<-release
		}
	}
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		_ = c.Run(root)
	}()
	drawn(t, root, 1)
	c.Repaint()
	within(t, entered, "the second Draw")
	// A second paint, queued behind the one in progress.
	queued := make(chan struct{})
	go func() {
		defer close(queued)
		c.frame()
	}()
	_ = c.Close()
	select {
	case <-ran:
		t.Error("Run returned while Draw was running")
	case <-time.After(quiet):
	}
	close(release)
	within(t, ran, "Run after Close")
	if n := drawing.Load(); n != 0 {
		t.Errorf("%d Draw still running after Run", n)
	}
	c.mu.Lock()
	if c.buf != nil {
		t.Error("still mapped after Run")
	}
	c.mu.Unlock()
	within(t, queued, "the queued paint")
	c.frame()
	if n := root.draws.Load(); n != 2 {
		t.Errorf("drawn %d times, want 2", n)
	}
}

// Once the session has ended no widget code is started, mapped or not.
func TestNoWidgetCodeAfterTheSessionEnds(t *testing.T) {
	_, c := bringUp(t)
	var events, ticks atomic.Int32
	root := &hookRoot{
		onEvent: func() { events.Add(1) },
		onTick:  func() { ticks.Add(1) },
	}
	fired := make(chan time.Time)
	close(fired) // every wait is over at once
	c.mu.Lock()
	c.root = root
	c.after = func(time.Duration) <-chan time.Time { return fired }
	c.mu.Unlock()
	// Ended, but with the mapping still there, as while release is waiting.
	c.closeOnce.Do(func() { close(c.done) })
	defer func() {
		c.release()
		_ = c.conn.Close()
	}()

	c.frame()
	c.deliver([]toolkit.Event{{Kind: toolkit.EventClick}})
	c.sendA11yTree()
	c.startAnimating()
	// animate may see done or the timer first; try until both have been.
	for range 100 {
		c.animate()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.animating || c.a11y != nil {
		t.Errorf("animating = %v, a11y = %v after the end", c.animating, c.a11y)
	}
	if d, e, k, a := root.draws.Load(), events.Load(), ticks.Load(), root.asked.Load(); d+e+k+a != 0 {
		t.Errorf("after the end: %d draws, %d events, %d ticks, asked %d times whether animating", d, e, k, a)
	}
}

// fakeClock stands in for the client's: time moves only when the test says so,
// and every wait asked of it is handed to the test.
type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	waits chan time.Duration
	fire  chan time.Time
}

func newFakeClock(c *Client) *fakeClock {
	k := &fakeClock{
		now:   time.Unix(1000, 0),
		waits: make(chan time.Duration, 8),
		fire:  make(chan time.Time),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = func() time.Time {
		k.mu.Lock()
		defer k.mu.Unlock()
		return k.now
	}
	c.after = func(d time.Duration) <-chan time.Time {
		k.waits <- d
		return k.fire
	}
	return k
}

func (k *fakeClock) advance(d time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.now = k.now.Add(d)
}

// wants fails unless the next wait asked for is d.
func (k *fakeClock) wants(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case got := <-k.waits:
		if got != d {
			t.Fatalf("waiting %v, want %v", got, d)
		}
	case <-time.After(testDeadline):
		t.Fatalf("no wait asked of the clock, want %v", d)
	}
}

// pass lets d go by and ends the wait in progress.
func (k *fakeClock) pass(t *testing.T, d time.Duration) {
	t.Helper()
	k.advance(d)
	select {
	case k.fire <- time.Time{}:
	case <-time.After(testDeadline):
		t.Fatal("nothing is waiting")
	}
}

// The interval runs from the START of the previous frame, so what Draw takes is
// not added to it.
func TestRepaintIntervalCountsFromTheFrameStart(t *testing.T) {
	_, c := bringUp(t)
	k := newFakeClock(c)
	const slow = 10 * time.Millisecond
	root := &hookRoot{onDraw: func(int32) { k.advance(slow) }}
	go func() { _ = c.Run(root) }()
	drawn(t, root, 1)

	c.Repaint()
	k.wants(t, frameInterval-slow)
	k.pass(t, frameInterval-slow)
	drawn(t, root, 2)

	// Long after the last frame, only the coalescing delay is left.
	k.advance(time.Second)
	c.Repaint()
	k.wants(t, coalesceDelay)

	// Another frame starting meanwhile pushes a later request back.
	c.frame()
	c.Repaint()
	k.pass(t, 0)
	k.wants(t, frameInterval-slow)
	k.pass(t, frameInterval-slow)
	drawn(t, root, 4)
}

// While the animation loop runs, its frames serve the requests: none is added.
func TestRepaintAddsNoFrameWhileAnimating(t *testing.T) {
	_, c := bringUp(t)
	k := newFakeClock(c)
	root := &hookRoot{}
	go func() { _ = c.Run(root) }()
	drawn(t, root, 1)
	animating := func(on bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.animating = on
	}

	animating(true)
	k.advance(time.Second)
	c.Repaint()
	k.wants(t, frameInterval)
	k.pass(t, frameInterval)
	k.wants(t, frameInterval)
	if n := root.draws.Load(); n != 1 {
		t.Fatalf("drawn %d times while animating, want 1", n)
	}
	// The loop ends without having served it: the painter still does.
	animating(false)
	k.pass(t, frameInterval)
	drawn(t, root, 2)
}

// The painter stops when the session ends, even between a request and its frame.
func TestPainterStopsWithARequestOutstanding(t *testing.T) {
	// Unbuffered, so the send returns once the painter holds the request.
	c := &Client{done: make(chan struct{}), kick: make(chan struct{}), now: time.Now, after: time.After}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		c.serveRepaints()
	}()
	c.kick <- struct{}{}
	close(c.done)
	within(t, stopped, "the painter")
}

// A frame of the animation that ends the session is its last widget call: the
// tree is not asked afterwards whether it still animates.
func TestNoAnimatingAskedAfterTheSessionEnds(t *testing.T) {
	_, c := bringUp(t)
	k := newFakeClock(c)
	var ticked atomic.Bool
	var askedAtClose atomic.Int32
	root := &hookRoot{onTick: func() { ticked.Store(true) }}
	root.onDraw = func(int32) {
		if ticked.Load() {
			askedAtClose.Store(root.asked.Load())
			_ = c.Close()
		}
	}
	ran := make(chan struct{})
	go func() { defer close(ran); _ = c.Run(root) }()
	drawn(t, root, 1)
	c.startAnimating()
	k.wants(t, frameInterval)
	k.pass(t, frameInterval)
	within(t, ran, "Run after Close from the animation's frame")

	end := time.Now().Add(testDeadline)
	for running := true; running; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the animation loop never stopped")
		}
		c.mu.Lock()
		running = c.animating
		c.mu.Unlock()
	}
	if got, want := root.asked.Load(), askedAtClose.Load(); want == 0 || got != want {
		t.Fatalf("asked whether it animates %d times, want the %d made before Close", got, want)
	}
}

// closingConn runs onClose while the Client closes its connection: after the
// framebuffer is released, before the session is marked done.
type closingConn struct {
	net.Conn
	onClose func()
}

func (k closingConn) Close() error {
	k.onClose()
	return k.Conn.Close()
}

// The opening Config paints before it lets Dial return, so that no paint of its
// own is left to follow Run and post a second seed frame.
func TestOpeningConfigPaintsBeforeDialReturns(t *testing.T) {
	host, c := dialConfigured(t, 64, 64)
	// Collected, the host's end would be closed under the client.
	defer runtime.KeepAlive(host)
	// An answer shows the pump is out of the opening Config, configOnce
	// included, and the host then sends nothing more.
	if err := WriteMessage(host.conn, MsgA11yRequest, nil); err != nil {
		t.Fatalf("sending: %v", err)
	}
	host.next()
	// Back to before the opening Config, with a root for its paint to show on.
	root := &hookRoot{}
	returned := false
	root.onDraw = func(int32) {
		select {
		case <-c.configured:
			returned = true
		default:
		}
	}
	c.mu.Lock()
	c.root = root
	c.mu.Unlock()
	c.configured = make(chan struct{})
	c.configOnce = sync.Once{}

	if err := c.reconfigure(Config{W: 64, H: 64, Density: 160}); err != nil {
		t.Fatalf("reconfigure: %v", err)
	}
	if n := root.draws.Load(); n != 1 || returned {
		t.Fatalf("painted %d times, after Dial could return: %v", n, returned)
	}
	select {
	case <-c.configured:
	default:
		t.Fatal("Dial would never return")
	}
}

// A Config still in flight when the session ends maps no framebuffer, which
// nothing would unmap.
func TestConfigAfterCloseMapsNothing(t *testing.T) {
	for name, during := range map[string]bool{"during": true, "after": false} {
		t.Run(name, func(t *testing.T) {
			// The pump is past the opening Config, so nothing holds mu when
			// Close releases the framebuffer.
			_, c := dialConfigured(t, 64, 64)
			var err error
			configure := func() {
				err = c.reconfigure(Config{W: 32, H: 32, Density: 160})
			}
			if during {
				c.wmu.Lock()
				c.conn = closingConn{Conn: c.conn, onClose: configure}
				c.wmu.Unlock()
			}
			_ = c.Close()
			if !during {
				configure()
			}
			c.mu.Lock()
			mapped := c.buf != nil
			c.mu.Unlock()
			if mapped || err != nil {
				t.Fatalf("mapped %v, error %v", mapped, err)
			}
		})
	}
}
