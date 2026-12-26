// Copyright (c) the go-widgets/android authors. All rights reserved.
//
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

// The file fallback, for a kernel without memfd_create: the host maps the file
// by its path, and keeps that mapping until it has read the next MsgReady.

package android

import (
	"errors"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
)

// fallbackClient is a Client that has no memfd, and the path it is to paint in.
func fallbackClient(t *testing.T) (*Client, string) {
	t.Helper()
	swap(t, &memfdCreate, func(string, int) (int, error) { return -1, errors.New("refused") })
	c := &Client{shareFD: -1}
	t.Cleanup(c.unmapLocked)
	// /proc/self names files by their resolved path, and TMPDIR may be a link.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return c, filepath.Join(dir, "surface.rgba")
}

// mapAsHost maps path the way the host does: read-only, shared.
func mapAsHost(t *testing.T, path string, size int) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := syscall.Mmap(int(f.Fd()), 0, size, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Munmap(b) })
	return b
}

// faults reports whether reading b[i] raises a memory fault (SIGBUS past the end
// of a mapped file), which would end the host's process.
func faults(b []byte, i int) (faulted bool) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() { faulted = recover() != nil }()
	sink = b[i]
	return false
}

var sink byte

// A shrinking resize leaves the buffer the host has mapped as it was.
func TestShrinkLeavesTheHostsMappingReadable(t *testing.T) {
	c, path := fallbackClient(t)
	if err := c.remapLocked(Config{W: 256, H: 256, BufPath: path}); err != nil {
		t.Fatal(err)
	}
	last := 4*256*256 - 1
	c.buf[last] = 7
	old := mapAsHost(t, path, last+1)

	if err := c.remapLocked(Config{W: 8, H: 8, BufPath: path}); err != nil {
		t.Fatal(err)
	}
	if faults(old, last) {
		t.Fatal("reading the old mapping faults: its file was truncated")
	}
	if old[last] != 7 {
		t.Fatalf("the old mapping reads %d, want 7", old[last])
	}
	// The path now names the new buffer, and writes to it show there.
	c.buf[0] = 9
	if got, err := os.ReadFile(path); err != nil || len(got) != 4*8*8 || got[0] != 9 {
		t.Fatalf("the file at the path: %d bytes (%v)", len(got), err)
	}
}

// openFiles counts this process's descriptors on, and mappings of, files of dir.
func openFiles(t *testing.T, dir string) (fds, maps int) {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if to, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && strings.HasPrefix(to, dir+"/") {
			fds++
		}
	}
	all, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		t.Fatal(err)
	}
	return fds, strings.Count(string(all), dir+"/")
}

func TestResizesLeaveOneFileDescriptorAndMapping(t *testing.T) {
	c, path := fallbackClient(t)
	for i := range 200 {
		side := 8 + 64*(i%3)
		if err := c.remapLocked(Config{W: side, H: side, BufPath: path}); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Dir(path)
	onlyTheBuffer(t, dir, path)
	if fds, maps := openFiles(t, dir); fds != 1 || maps != 1 {
		t.Fatalf("%d descriptors and %d mappings, want 1 and 1", fds, maps)
	}
	c.unmapLocked()
	if fds, maps := openFiles(t, dir); fds != 0 || maps != 0 {
		t.Fatalf("after unmapping: %d descriptors and %d mappings", fds, maps)
	}
}

// onlyTheBuffer checks that path is all dir holds.
func onlyTheBuffer(t *testing.T, dir, path string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		t.Fatalf("the directory holds %v, want the buffer alone", entries)
	}
}

// A buffer that cannot be made leaves the one in use, and no file behind.
func TestAFailedRemapLeavesNoFile(t *testing.T) {
	failure := errors.New("forced")
	for name, breakIt := range map[string]func(t *testing.T, path string){
		"opening": func(t *testing.T, _ string) {
			swap(t, &openBuffer, func(string) (*os.File, error) { return nil, failure })
		},
		"sizing": func(t *testing.T, _ string) {
			swap(t, &truncateBuffer, func(*os.File, int) error { return failure })
		},
		"mapping": func(t *testing.T, _ string) {
			swap(t, &mapBuffer, func(*os.File, int) ([]byte, error) { return nil, failure })
		},
		// A directory that is not empty cannot be renamed over.
		"publishing": func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(path, "in-the-way"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, path := fallbackClient(t)
			if err := c.remapLocked(Config{W: 16, H: 16, BufPath: path}); err != nil {
				t.Fatal(err)
			}
			held := c.file
			breakIt(t, path)
			if err := c.remapLocked(Config{W: 8, H: 8, BufPath: path}); err == nil {
				t.Fatal("remap succeeded")
			}
			if c.file != held || c.w != 16 || len(c.buf) != 4*16*16 {
				t.Fatal("the buffer in use was replaced")
			}
			onlyTheBuffer(t, filepath.Dir(path), path)
		})
	}
}
