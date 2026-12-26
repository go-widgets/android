// Copyright (c) the go-widgets/android authors. All rights reserved.
//
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

// This file is the transport that binds the sovereign codec (protocol.go) to a
// live Java host: it dials the host's abstract unix socket, creates and maps
// the shared framebuffer, hands its descriptor over, paints the go-widgets root
// into it and posts a frame per damaged rectangle. It is CGO-free — the whole Android side of the
// process is a socket and an mmap, both of which Go makes on its own — so the
// application binary stays exactly as sovereign as it is on X11 or Wayland.
package android

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-widgets/painter"
	"github.com/go-widgets/toolkit"
	"golang.org/x/sys/unix"
)

// EnvSocket names the environment variable the Java host sets to the abstract
// socket it is listening on. The host generates a fresh name per launch, so two
// instances of the app never collide.
const EnvSocket = "GW_ANDROID_SOCKET"

// damageRenderer is the OPT-IN incremental-present capability, declared
// structurally so this package needs no import of window. It mirrors
// window.DamageRenderer exactly, as internal/wasmbox does.
type damageRenderer interface {
	RenderDamaged(p painter.Painter, th *toolkit.Theme) []toolkit.Rect
}

// Client is an open Android host surface bound to a go-widgets scene. It
// satisfies window.Backend (Run/Close/Size/String), so a go-widgets app runs
// through Open→Run unchanged whether the backend is X11, Wayland, Cocoa, Win32,
// wasmbox or — here — a Java host Activity.
type Client struct {
	title string
	theme *toolkit.Theme

	conn net.Conn
	br   *bufio.Reader

	// mu serialises everything that runs widget code (Draw, OnEvent, Tick), and
	// guards the mapping that code paints into. A widget runs with it held, so
	// no public method may wait for it: see smu.
	mu sync.Mutex
	// smu guards what the public methods read and write: title, theme, geometry,
	// insets, fullBled, stale and onScheme. It is never held while calling out,
	// and is taken after mu when both are.
	smu sync.Mutex
	// pending records a repaint asked for and not yet painted; kick wakes the
	// goroutine that serves it.
	pending atomic.Bool
	kick    chan struct{}
	// wmu guards WRITES TO THE SOCKET, and nothing else. It has to be its own
	// lock: a write blocks when the host is slower than the frames being posted
	// — an animation posts 60 a second — and holding the state lock across that
	// would stall the goroutine that dispatches input.
	wmu       sync.Mutex
	buf       []byte // RGBA framebuffer, mmap'd from the memfd shared with the host
	file      *os.File
	w, h      int
	density   int
	insets    Insets
	shareFD   int           // framebuffer descriptor to hand the host, or -1
	a11y      []A11yElement // last tree served, so an action can name an element
	animating bool          // whether the frame loop is running
	// now and after are the clock, per-client so a test can drive the frame
	// loop deterministically instead of waiting on a real one.
	now      func() time.Time
	after    func(time.Duration) <-chan time.Time
	painted  time.Time // when the last frame started
	fullBled bool      // lay the root out edge to edge, ignoring the insets
	// scheme is the last ColorScheme the host announced. It is atomic, not under
	// a lock, so an application may read it every frame.
	scheme   atomic.Uint32
	onScheme func(ColorScheme) // told of each change, with no lock held
	// stale makes the next paint a whole one, even for an incremental root:
	// what changed (the theme, or what the app derives from the scheme) is not
	// something such a root knows to damage.
	stale bool
	// released is set once the session's framebuffer has been let go of: a
	// Config still in flight must map no other, which nothing would unmap. done
	// cannot tell, being closed only after the unmap.
	released bool

	root       toolkit.Widget
	dmg        damageRenderer
	down       map[int]bool // contacts currently down, by pointer id
	primary    int          // the contact that also drives the mouse events
	paused     bool
	configured chan struct{} // closed once the first Config has been mapped
	configOnce sync.Once

	done      chan struct{}
	closeOnce sync.Once
	runErr    error
}

// Compile-time shape check against the window.Backend method set.
var _ interface {
	Run(root toolkit.Widget) error
	Close() error
	Size() (int, int)
	String() string
} = (*Client)(nil)

// Dial connects to the Java host named by $GW_ANDROID_SOCKET and blocks until
// the host has announced its surface geometry, so the returned Client is ready
// to paint. It is the Android-environment analogue of openX11/openWayland.
func Dial(title string, theme *toolkit.Theme) (*Client, error) {
	name := os.Getenv(EnvSocket)
	if name == "" {
		return nil, fmt.Errorf("android: $%s is not set (not launched by the host app)", EnvSocket)
	}
	if theme == nil {
		theme = toolkit.DefaultDark()
	}
	// Every application reaching a host is running inside an APK, where Go
	// cannot resolve a name on its own -- see InstallResolver. Doing it here
	// rather than leaving it to each application is the difference between "GUI
	// applications work" and "applications work": the first real program
	// packaged this way was a news reader, and it drew its whole interface
	// before failing every fetch.
	InstallResolver()
	conn, err := net.Dial("unix", "@"+name)
	if err != nil {
		return nil, fmt.Errorf("android: cannot reach the host: %w", err)
	}
	c := &Client{
		title:      title,
		theme:      theme,
		conn:       conn,
		br:         bufio.NewReader(conn),
		configured: make(chan struct{}),
		done:       make(chan struct{}),
		kick:       make(chan struct{}, 1),
		shareFD:    -1,
		now:        time.Now,
		after:      time.After,
	}
	go c.pump()
	go c.serveRepaints()
	select {
	case <-c.configured:
	case <-c.done:
		return nil, fmt.Errorf("android: host closed before announcing a surface: %w", c.runErr)
	}
	return c, nil
}

// Run binds root, paints the seed frame and blocks while host messages drive
// the widget tree, until the host closes the surface (or Close ends it). It is
// the Android analogue of the X11 and Wayland event loops.
//
// When it returns, the framebuffer is unmapped and no widget code is running or
// will run again. Run waits for it, so a Draw, OnEvent or Tick that waits for
// Run to return deadlocks. A [Client.OnColorSchemeChange] callback is not widget
// code: when another goroutine calls Close, it can still be running as Run
// returns.
func (c *Client) Run(root toolkit.Widget) error {
	c.mu.Lock()
	c.root = root
	c.dmg, _ = root.(damageRenderer)
	c.mu.Unlock()
	c.frame()
	<-c.done
	// done may be closed while a widget is still running: see release. Waiting
	// for mu waits for it, and what takes mu later finds the session ended.
	c.mu.Lock()
	c.unmapLocked()
	c.mu.Unlock()
	return c.runErr
}

// ended reports whether the session is over. Read under mu, a false answer means
// that Run cannot return before mu is released.
func (c *Client) ended() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// Size returns the current surface size in physical pixels.
func (c *Client) Size() (int, int) {
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.w, c.h
}

// Density returns the display density in hundredths, as the host read it from
// Android's DisplayMetrics (a 3x panel is 300). It is this back-end's spelling
// of the backing-scale factor.
func (c *Client) Density() int {
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.density
}

// Insets returns the margin of the surface the system is drawing over: the
// status and navigation bars, a display cutout, the soft keyboard. By default
// the widget tree is laid out inside what they leave; see [Client.SetFullBleed].
func (c *Client) Insets() Insets {
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.insets
}

// ColorScheme returns the system's light/dark setting as the host last
// announced it, or [ColorSchemeUnknown] if it never did. It is safe from any
// goroutine, takes no lock and allocates nothing. A change repaints the whole
// surface, incremental (DamageRenderer) roots included.
func (c *Client) ColorScheme() ColorScheme { return ColorScheme(c.scheme.Load()) }

// OnColorSchemeChange registers fn to be told of each later change of
// [Client.ColorScheme], replacing any earlier one; nil removes it. The value
// current at registration is not replayed: read it with ColorScheme.
//
// fn runs on the goroutine that reads the host, which also delivers input, with
// no lock held. It may read ColorScheme and call [Client.SetTheme],
// [Client.Repaint] and [Client.Close]. It must not touch the widget tree: unlike
// an event handler it does not hold the Client's lock, and the animation loop may
// be ticking the tree at the same moment. It can run before [Client.Run], and
// must not block, since no host message is read until it returns. The whole
// surface is repainted after fn returns. [Client.Run] does not wait for fn: when
// another goroutine calls [Client.Close], Run can return while fn is still
// running, so fn must not rely on what the application releases after Run.
func (c *Client) OnColorSchemeChange(fn func(ColorScheme)) {
	c.smu.Lock()
	c.onScheme = fn
	c.smu.Unlock()
}

// SetTheme replaces the theme given to [Dial] (nil means the default) and
// asks for a repaint of the whole surface, margins included, as
// [Client.Repaint] does. It may be called from anywhere, the tree's Draw and
// OnEvent included.
func (c *Client) SetTheme(theme *toolkit.Theme) {
	if theme == nil {
		theme = toolkit.DefaultDark()
	}
	c.smu.Lock()
	c.theme = theme
	c.stale = true
	c.smu.Unlock()
	c.Repaint()
}

// SetFullBleed lays the widget tree out over the WHOLE surface, insets and
// all. It is for a root that means to reach under the system bars — a photo, a
// map, a video — and is then responsible for keeping anything readable out of
// the area [Client.Insets] reports.
//
// A change asks for a repaint as [Client.Repaint] does: it is not painted before
// SetFullBleed returns.
func (c *Client) SetFullBleed(on bool) {
	c.smu.Lock()
	changed := c.fullBled != on
	c.fullBled = on
	c.smu.Unlock()
	if changed {
		c.Repaint()
	}
}

// String identifies the surface for debugging.
func (c *Client) String() string {
	w, h := c.Size()
	return fmt.Sprintf("android-host(%dx%d density=%d)", w, h, c.Density())
}

// Close ends the session: it tells the host the application is going away,
// unmaps the framebuffer and ends Run. Idempotent. It may be called from the
// tree's Draw or OnEvent; the framebuffer is then unmapped once they return.
func (c *Client) Close() error {
	c.shutdown(nil, true)
	return nil
}

// Repaint asks for a repaint from ANY goroutine, satisfying window.Repainter.
//
// It does not paint: it returns at once, so it may be called from the tree's
// Draw or OnEvent. The frame starts a few milliseconds later, or one frame
// interval after the previous frame started if that is later. Requests made
// before it starts are served by it together; one made while it is being painted
// gets a later frame. While something is animating, the animation's next frame
// serves the request. While the Activity is paused, the frame painted on resume
// does.
func (c *Client) Repaint() {
	c.pending.Store(true)
	select {
	case c.kick <- struct{}{}:
	default: // a wake-up is already queued, and it will see pending
	}
}

// coalesceDelay is the least wait before a requested repaint: it lets a burst
// share one frame, and lets a paint already on its way serve the request.
const coalesceDelay = frameInterval / 4

// serveRepaints paints what [Client.Repaint] asked for, until the session ends.
func (c *Client) serveRepaints() {
	for {
		select {
		case <-c.done:
			return
		case <-c.kick:
		}
		wait, after := c.untilDue()
		wait = max(wait, coalesceDelay)
		for {
			select {
			case <-c.done:
				return
			case <-after(wait):
			}
			// Another paint may have served the request while we waited.
			if !c.pending.Load() {
				break
			}
			// Or one may have started and left a later request behind it.
			if wait, after = c.untilDue(); wait <= 0 {
				c.frame()
				break
			}
		}
	}
}

// untilDue is how long a requested repaint still has to wait, one interval from
// the start of the previous frame, along with the clock to wait on. While the
// animation loop runs, its frames serve the requests, so none is ever due.
func (c *Client) untilDue() (time.Duration, func(time.Duration) <-chan time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.animating {
		return frameInterval, c.after
	}
	return frameInterval - c.now().Sub(c.painted), c.after
}

// pump reads host messages until the stream ends, dispatching each one. It is
// the only reader of the connection.
func (c *Client) pump() {
	for {
		typ, body, err := ReadMessage(c.br)
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			c.shutdown(err, false)
			return
		}
		if !c.dispatch(typ, body) {
			return
		}
	}
}

// dispatch routes one decoded host message into backend action. It reports
// whether the pump should keep reading.
func (c *Client) dispatch(typ uint8, body []byte) bool {
	switch typ {
	case MsgConfig:
		cfg, err := DecodeConfig(body)
		if err != nil {
			c.shutdown(err, false)
			return false
		}
		if err := c.reconfigure(cfg); err != nil {
			c.shutdown(err, false)
			return false
		}
	case MsgTouch:
		t, err := DecodeTouch(body)
		if err != nil {
			c.shutdown(err, false)
			return false
		}
		held, primary := c.pointerState(t)
		c.deliver(MapTouch(t, held, primary))
	case MsgKey:
		k, err := DecodeKey(body)
		if err != nil {
			c.shutdown(err, false)
			return false
		}
		c.deliver(MapKey(k))
	case MsgInsets:
		ins, err := DecodeInsets(body)
		if err != nil {
			c.shutdown(err, false)
			return false
		}
		c.smu.Lock()
		changed := c.insets != ins
		c.insets = ins
		c.smu.Unlock()
		if changed {
			c.frame()
		}
	case MsgColorScheme:
		s, err := DecodeColorScheme(body)
		if err != nil {
			c.shutdown(err, false)
			return false
		}
		if ColorScheme(c.scheme.Swap(uint32(s))) != s {
			c.schemeChanged(s)
		}
	case MsgScroll:
		s, err := DecodeScroll(body)
		if err != nil {
			c.shutdown(err, false)
			return false
		}
		c.deliver(MapScroll(s))
	case MsgText:
		c.deliver(MapText(string(body)))
	case MsgTextDelete:
		n, err := DecodeTextDelete(body)
		if err != nil {
			c.shutdown(err, false)
			return false
		}
		c.deliver(MapTextDelete(n))
	case MsgA11yRequest:
		c.sendA11yTree()
	case MsgA11yAction:
		i, err := DecodeA11yAction(body)
		if err != nil {
			c.shutdown(err, false)
			return false
		}
		c.activateA11y(i)
	case MsgLifecycle:
		if len(body) < 1 {
			c.shutdown(ErrShortPayload, false)
			return false
		}
		c.setPaused(body[0] == LifecyclePause)
		if body[0] == LifecycleResume {
			c.frame()
		}
	case MsgClose:
		c.shutdown(nil, false)
		return false
	}
	return true
}

// schemeChanged tells the application, then repaints. stale is set after the
// callback, so that a paint from another goroutine while it runs cannot use up
// the whole repaint its changes need.
func (c *Client) schemeChanged(s ColorScheme) {
	c.smu.Lock()
	fn := c.onScheme
	c.smu.Unlock()
	if fn != nil {
		fn(s)
	}
	c.smu.Lock()
	c.stale = true
	c.smu.Unlock()
	c.frame()
}

// pointerState folds one sample into the client's contact bookkeeping and
// reports how to map it: whether a pointer was already down before this sample
// (so a move becomes a drag), and whether this contact is the PRIMARY one.
//
// The primary contact is the first finger down while no other is. Only it gets
// compatibility mouse events, because a second finger must not fire a second
// EventClick: a two-finger pinch would otherwise read as two taps to every
// widget in the tree. A browser draws the same line for the same reason.
func (c *Client) pointerState(t Touch) (held, primary bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	held = len(c.down) > 0
	switch t.Action {
	case TouchDown:
		if len(c.down) == 0 {
			c.primary = t.ID
		}
		if c.down == nil {
			c.down = map[int]bool{}
		}
		c.down[t.ID] = true
	case TouchUp:
		delete(c.down, t.ID)
	}
	return held, t.ID == c.primary
}

// deliver hands mapped events to the widget tree and repaints. A paused
// Activity has no surface to paint into, so its events still reach the tree —
// state stays live across a pause — but no frame is posted.
//
// The coordinates are translated into the ROOT's own space first. The host
// reports a touch in surface pixels, but a toolkit container treats an incoming
// event as parent-local and adds its own origin to reach absolute coordinates —
// so a root laid out at the safe-area origin must be handed events relative to
// that origin, or every touch lands one inset too far.
//
// That was live from the moment insets arrived and invisible until something
// small was tapped: the demo's buttons are 426 pixels tall, so a 128-pixel error
// still landed inside the intended widget. A 20-pixel button is what showed it.
func (c *Client) deliver(evs []toolkit.Event) {
	c.mu.Lock()
	root := c.root
	origin := c.layoutOriginLocked()
	c.mu.Unlock()
	if root == nil {
		return
	}
	// The widget tree is NOT goroutine-safe, and two goroutines reach it: this
	// one, dispatching input, and the animation loop, ticking. They are
	// serialised on c.mu — the same lock the paint holds — so a tick can never
	// land in the middle of an event.
	c.mu.Lock()
	if c.ended() {
		c.mu.Unlock()
		return
	}
	for _, ev := range evs {
		if hasPosition(ev.Kind) {
			ev.X -= origin.X
			ev.Y -= origin.Y
		}
		root.OnEvent(ev)
	}
	c.mu.Unlock()
	c.frame()
	c.startAnimating()
}

// layoutOriginLocked is where the root is laid out: the safe-area origin, or
// (0,0) for a full-bleed root. The caller holds c.mu.
func (c *Client) layoutOriginLocked() Rect {
	c.smu.Lock()
	defer c.smu.Unlock()
	if c.fullBled {
		return Rect{}
	}
	a := c.insets.Apply(c.w, c.h)
	return Rect{X: a.X, Y: a.Y}
}

// hasPosition reports whether an event kind carries a meaningful X/Y. A key
// event does not, and shifting its zero coordinates would be noise.
func hasPosition(k toolkit.EventKind) bool {
	switch k {
	case toolkit.EventClick, toolkit.EventMouseUp, toolkit.EventMouseMove,
		toolkit.EventMouseDrag, toolkit.EventScroll,
		toolkit.EventTouchStart, toolkit.EventTouchMove, toolkit.EventTouchEnd:
		return true
	}
	return false
}

// reconfigure adopts a new surface geometry: it maps (or remaps) the host's
// framebuffer file at the announced size, tells the host the mapping is live,
// and repaints. It is called for the opening Config and for every resize or
// rotation.
func (c *Client) reconfigure(cfg Config) error {
	if cfg.W <= 0 || cfg.H <= 0 {
		return fmt.Errorf("android: host announced a %dx%d surface", cfg.W, cfg.H)
	}
	c.mu.Lock()
	if c.released {
		c.mu.Unlock()
		return nil
	}
	if err := c.remapLocked(cfg); err != nil {
		c.mu.Unlock()
		return err
	}
	w, h, fd := c.w, c.h, c.shareFD
	c.mu.Unlock()

	// The framebuffer descriptor rides WITH the message that announces it, as
	// SCM_RIGHTS ancillary data: the host reads the descriptors that arrived
	// with the bytes it just read, so attaching them to any other message
	// would leave it guessing which mapping they belong to.
	if err := c.sendFD(MsgReady, EncodeReady(w, h), fd); err != nil {
		return err
	}
	// Painted before Dial is let go: the opening Config has no root to paint,
	// and once Dial has returned, Run's seed frame would race with this one and
	// the surface would be posted twice.
	c.frame()
	c.configOnce.Do(func() { close(c.configured) })
	return nil
}

// openBuffer, truncateBuffer, mapBuffer and unmapBuffer wrap the syscalls
// behind package variables so tests can force their (kernel-rare) failure paths
// and reach full branch coverage without a real fault — the convention
// go-widgets/window's internal/x11 already follows.
var (
	// openBuffer makes a new file next to path, to be renamed onto it once sized
	// and mapped.
	openBuffer = func(path string) (*os.File, error) {
		return os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	}
	memfdCreate = unix.MemfdCreate
	openMemfd   = func() (*os.File, error) {
		fd, err := memfdCreate("gw-surface", unix.MFD_CLOEXEC)
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(fd), "gw-surface"), nil
	}
	truncateBuffer = func(f *os.File, size int) error { return f.Truncate(int64(size)) }
	mapBuffer      = func(f *os.File, size int) ([]byte, error) {
		return syscall.Mmap(int(f.Fd()), 0, size,
			syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	}
	unmapBuffer = syscall.Munmap
)

// openSurfaceLocked opens the framebuffer to paint into: a memfd when the
// kernel has memfd_create, whose descriptor is then handed to the host over the
// socket, and otherwise a new file to publish at the path the host named in cfg.
// It reports whether the descriptor has to be shared: a file needs no sharing,
// the host already knows its path. The caller holds c.mu.
func (c *Client) openSurfaceLocked(cfg Config, size int) (*os.File, bool, error) {
	if f, err := openMemfd(); err == nil {
		return f, true, nil
	} else if cfg.BufPath == "" {
		// No memfd and no fallback path: there is nowhere to paint.
		return nil, false, fmt.Errorf("android: no framebuffer: memfd_create: %w", err)
	}
	f, err := openBuffer(cfg.BufPath)
	if err != nil {
		return nil, false, fmt.Errorf("android: open framebuffer: %w", err)
	}
	return f, false, nil
}

// remapLocked replaces the framebuffer mapping with one of cfg's size. The
// caller holds c.mu.
//
// The framebuffer is a memfd: an anonymous, memory-backed descriptor the host
// maps by receiving it over the socket. A file in the app's storage would work
// too — and is the fallback when a kernel has no memfd_create — but its pages
// are file-backed, so every frame dirties page cache the kernel then writes to
// flash. Measured on a 1080x2400 surface: ~10.4 MB of Dirty against 128 kB at
// rest, flushed to storage about half a minute later, for pixels that are pure
// scratch.
//
// A buffer the host was told of is never resized: the host keeps it mapped until
// it reads the next MsgReady, and reading past the end of a shrunk file raises
// SIGBUS. Each mapping has its own memfd or file; in the fallback the new file is
// renamed onto the path only once it is whole.
func (c *Client) remapLocked(cfg Config) error {
	size := 4 * cfg.W * cfg.H
	f, shared, err := c.openSurfaceLocked(cfg, size)
	if err != nil {
		return err
	}
	if !shared {
		// Once renamed onto the path this name is gone, and removing it does
		// nothing; before that, a failure must not leave the file behind.
		defer os.Remove(f.Name())
	}
	if err := truncateBuffer(f, size); err != nil {
		f.Close()
		return fmt.Errorf("android: size framebuffer: %w", err)
	}
	buf, err := mapBuffer(f, size)
	if err != nil {
		f.Close()
		return fmt.Errorf("android: map framebuffer: %w", err)
	}
	if !shared {
		if err := os.Rename(f.Name(), cfg.BufPath); err != nil {
			_ = unmapBuffer(buf)
			f.Close()
			return fmt.Errorf("android: publish framebuffer: %w", err)
		}
	}
	c.unmapLocked()
	c.buf, c.file = buf, f
	c.shareFD = -1
	if shared {
		c.shareFD = int(f.Fd())
	}
	c.smu.Lock()
	c.w, c.h, c.density = cfg.W, cfg.H, cfg.Density
	c.smu.Unlock()
	return nil
}

// unmapLocked releases the current mapping, if any. The caller holds c.mu.
func (c *Client) unmapLocked() {
	if c.buf != nil {
		_ = unmapBuffer(c.buf)
		c.buf = nil
	}
	if c.file != nil {
		_ = c.file.Close()
		c.file = nil
	}
}

// frame repaints and posts. A plain root repaints the whole surface and posts
// one full-surface frame; an incremental (DamageRenderer) root repaints only
// the rectangles it reports and posts one frame per clamped, non-empty rect.
// A paused Activity paints nothing: its surface is gone until it resumes.
func (c *Client) frame() {
	c.mu.Lock()
	if c.paused || c.buf == nil || c.root == nil {
		c.mu.Unlock()
		return
	}
	if c.ended() {
		c.mu.Unlock()
		return
	}
	c.painted = c.now()
	// Cleared before the state below is read, so that a request made from here
	// on, including by the Draw this calls, is served by a later frame.
	c.pending.Store(false)
	c.smu.Lock()
	w, h := c.w, c.h
	theme, insets, fullBled, stale := c.theme, c.insets, c.fullBled, c.stale
	c.stale = false
	c.smu.Unlock()
	p := painter.NewPixelPainter(c.buf, w, h)
	full := toolkit.Rect{X: 0, Y: 0, W: w, H: h}
	// The tree is laid out inside the area the system is NOT drawing over, so
	// its first and last rows are not hidden behind the status and navigation
	// bars of an edge-to-edge window. The margins are still painted — in the
	// theme background, so the bars sit on the app's own colour rather than on
	// whatever the previous frame left there.
	area := full
	if !fullBled {
		a := insets.Apply(w, h)
		area = toolkit.Rect{X: a.X, Y: a.Y, W: a.W, H: a.H}
	}
	var rects []toolkit.Rect
	whole := c.dmg == nil || stale
	if !whole {
		c.root.SetBounds(area)
		rects = c.dmg.RenderDamaged(p, theme)
	} else {
		p.FillRect(full, theme.Background)
		c.root.SetBounds(area)
		c.root.Draw(p, theme)
		rects = []toolkit.Rect{full}
	}
	c.mu.Unlock()

	for _, r := range rects {
		cr := ClampRect(Rect{X: r.X, Y: r.Y, W: r.W, H: r.H}, w, h)
		if cr.W > 0 && cr.H > 0 {
			_ = c.send(MsgFrame, EncodeFrame(cr))
		}
	}
}

// sendA11yTree walks the widget tree and answers the host's request. The walk
// happens HERE, on demand, and nowhere near the paint loop: a screen reader
// asking for the tree is rare, a frame is not.
func (c *Client) sendA11yTree() {
	c.mu.Lock()
	if c.ended() {
		c.mu.Unlock()
		return
	}
	els := A11yElements(c.root)
	c.a11y = els
	c.mu.Unlock()
	_ = c.send(MsgA11yTree, EncodeA11yTree(els))
}

// activateA11y replays a screen reader's activation as an ordinary click at the
// centre of the element it names, so an accessibility action goes through the
// very code an ordinary touch does. An index that no longer matches the tree —
// the host is working from a snapshot — is ignored rather than guessed at.
func (c *Client) activateA11y(i int) {
	c.mu.Lock()
	var el A11yElement
	ok := i >= 0 && i < len(c.a11y)
	if ok {
		el = c.a11y[i]
	}
	c.mu.Unlock()
	if !ok {
		return
	}
	x, y := el.Center()
	c.deliver([]toolkit.Event{{Kind: toolkit.EventClick, X: x, Y: y}})
}

// setPaused records an Activity transition.
func (c *Client) setPaused(p bool) {
	c.mu.Lock()
	c.paused = p
	c.mu.Unlock()
}

// send writes one framed message to the host under the connection lock, so
// frames posted from a repainting goroutine never interleave with a title
// update.
func (c *Client) send(typ uint8, body []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return WriteMessage(c.conn, typ, body)
}

// sendFD writes one framed message with fd attached as SCM_RIGHTS ancillary
// data, so the host receives the descriptor with the very bytes that announce
// it. A negative fd, or a transport that cannot carry descriptors (an
// in-process test pipe), falls back to a plain write: the host then maps the
// path it named itself.
func (c *Client) sendFD(typ uint8, body []byte, fd int) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	uc, ok := c.conn.(*net.UnixConn)
	if fd < 0 || !ok {
		return WriteMessage(c.conn, typ, body)
	}
	// One sendmsg: the framing and the descriptor must not be split across
	// writes, or the host would attribute the descriptor to another message.
	_, _, err := uc.WriteMsgUnix(FrameMessage(typ, body), unix.UnixRights(fd), nil)
	return err
}

// SetTitle updates the host's window title.
func (c *Client) SetTitle(title string) {
	c.smu.Lock()
	c.title = title
	c.smu.Unlock()
	_ = c.send(MsgTitle, []byte(title))
}

// shutdown ends the session once, recording the error that ended it. sendBye
// posts MsgBye first (the application-initiated path); a host-initiated end
// passes false, the host already knows.
func (c *Client) shutdown(err error, sendBye bool) {
	c.closeOnce.Do(func() {
		c.runErr = err
		if sendBye {
			_ = c.send(MsgBye, nil)
		}
		c.release()
		_ = c.conn.Close()
		close(c.done)
	})
}

// release unmaps the framebuffer. When mu is held, by a paint or by the very
// widget that is closing the Client, it must not wait: the unmap is left to a
// goroutine that runs once mu is free.
func (c *Client) release() {
	unmap := func() {
		defer c.mu.Unlock()
		c.released = true
		c.unmapLocked()
	}
	if c.mu.TryLock() {
		unmap()
		return
	}
	go func() {
		c.mu.Lock()
		unmap()
	}()
}

// SetSoftKeyboard asks the host to show or hide the on-screen keyboard.
//
// Only the host can: the keyboard is a window, and an application that owns no
// windows cannot raise one. Showing it also changes the insets — the keyboard
// covers the bottom of the surface — so the tree is laid out above it without
// this back-end doing anything special, because an IME inset is an inset like
// any other (see [Client.Insets]).
func (c *Client) SetSoftKeyboard(show bool) {
	b := byte(0)
	if show {
		b = 1
	}
	_ = c.send(MsgKeyboard, []byte{b})
}

// The animation loop.
//
// The toolkit's animated widgets — a spinner, a progress bar, a skeleton, and
// the touch-scroll coast — advance on a host's frame tick: [toolkit.TickTree]
// walks the tree calling Tick(dt), and [toolkit.TreeAnimating] reports whether
// anything still needs frames. This back-end had no such loop at all, so it
// painted only in response to input. A released drag therefore never coasted,
// and every animated widget was frozen on Android.
//
// The loop is DEMAND-DRIVEN: it starts when something begins animating and
// stops as soon as nothing is, which is exactly what TreeAnimating exists to
// allow. An idle app therefore burns no frames, which matters more on a
// battery than anywhere else.

// frameInterval is the tick period while something is animating: 60 Hz, the
// cadence a phone's display runs at.
const frameInterval = time.Second / 60

// startAnimating makes sure the tick loop is running, if anything wants frames.
// It is called after every delivery, because an event is what starts an
// animation in the first place.
func (c *Client) startAnimating() {
	c.mu.Lock()
	root := c.root
	if root == nil || c.animating {
		c.mu.Unlock()
		return
	}
	if c.ended() {
		c.mu.Unlock()
		return
	}
	if !toolkit.TreeAnimating(root) {
		c.mu.Unlock()
		return
	}
	c.animating = true
	c.mu.Unlock()
	go c.animate()
}

// animate ticks the tree until nothing is animating, painting each frame.
func (c *Client) animate() {
	defer func() {
		c.mu.Lock()
		c.animating = false
		c.mu.Unlock()
	}()
	// The clock is read ONCE, under the lock, into locals: it is per-client
	// state a test replaces before the loop starts, and reading it from this
	// goroutine on every tick would race with that write.
	c.mu.Lock()
	nowFn, afterFn := c.now, c.after
	c.mu.Unlock()
	last := nowFn()
	for {
		select {
		case <-c.done:
			return
		case <-afterFn(frameInterval):
		}
		now := nowFn()
		dt := now.Sub(last).Seconds()
		last = now

		// root is bound once, by Run, and never cleared — startAnimating
		// refuses to start without it — so it cannot become nil here.
		c.mu.Lock()
		root := c.root
		if c.ended() {
			c.mu.Unlock()
			return
		}
		toolkit.TickTree(root, dt)
		c.mu.Unlock()
		c.frame()
		c.mu.Lock()
		if c.ended() {
			c.mu.Unlock()
			return
		}
		still := toolkit.TreeAnimating(root)
		c.mu.Unlock()
		if !still {
			return
		}
	}
}
