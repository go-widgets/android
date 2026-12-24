// Copyright (c) the go-widgets/android authors. All rights reserved.
//
// SPDX-License-Identifier: BSD-3-Clause

package android

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestDecodeColorScheme(t *testing.T) {
	for _, tc := range []struct {
		body []byte
		want ColorScheme
		name string
	}{
		{[]byte{0}, ColorSchemeUnknown, "unknown"},
		{[]byte{1}, ColorSchemeLight, "light"},
		{[]byte{2}, ColorSchemeDark, "dark"},
		{[]byte{3}, ColorSchemeUnknown, "unknown"},
		{[]byte{255}, ColorSchemeUnknown, "unknown"},
		{[]byte{2, 9, 9}, ColorSchemeDark, "dark"},
	} {
		got, err := DecodeColorScheme(tc.body)
		if err != nil || got != tc.want || got.String() != tc.name {
			t.Errorf("DecodeColorScheme(%v) = %v, %v; want %s", tc.body, got, err, tc.name)
		}
	}
	if got, err := DecodeColorScheme(nil); !errors.Is(err, ErrShortPayload) || got != ColorSchemeUnknown {
		t.Errorf("empty body = %v, %v; want unknown, ErrShortPayload", got, err)
	}
}

func FuzzDecodeColorScheme(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{2})
	f.Add([]byte{255, 1})
	f.Fuzz(func(t *testing.T, b []byte) {
		s, err := DecodeColorScheme(b)
		if (err != nil) != (len(b) == 0) {
			t.Fatalf("DecodeColorScheme(%v) error = %v", b, err)
		}
		if s > ColorSchemeDark {
			t.Fatalf("DecodeColorScheme(%v) = %d, out of range", b, s)
		}
		if s != ColorSchemeUnknown && byte(s) != b[0] {
			t.Fatalf("DecodeColorScheme(%v) = %v", b, s)
		}
	})
}

// javaBody returns what lies between the braces of the first block opened after
// head, or "" if there is none.
func javaBody(src, head string) string {
	i := strings.Index(src, head)
	if i < 0 {
		return ""
	}
	depth, start := 0, 0
	for j := i + len(head); j < len(src); j++ {
		switch src[j] {
		case '{':
			if depth == 0 {
				start = j + 1
			}
			depth++
		case '}':
			if depth--; depth == 0 {
				return src[start:j]
			}
		}
	}
	return ""
}

// The Java half has no test runner here, so what it must agree with Go on is
// read from its source and the manifest. This checks how the source is written,
// not what it does: only a device or an emulator can check that.
func TestHostSourcesAgreeOnTheColorScheme(t *testing.T) {
	if runtime.GOOS == "android" {
		t.Skip("the host sources are not pushed to the device with the test binary")
	}
	read := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	// Comments go, so that a commented-out line does not count, and white space
	// is collapsed, so that reformatting does not matter.
	source := read("host/java/org/gowidgets/androidhost/GwHostActivity.java")
	source = regexp.MustCompile(`(?s)/\*.*?\*/|//[^\n]*`).ReplaceAllString(source, "")
	java := strings.Join(strings.Fields(source), " ")
	for _, want := range []string{
		fmt.Sprintf("MSG_COLOR_SCHEME = 0x%02x;", MsgColorScheme),
		fmt.Sprintf("SCHEME_UNKNOWN = %d, SCHEME_LIGHT = %d, SCHEME_DARK = %d;",
			ColorSchemeUnknown, ColorSchemeLight, ColorSchemeDark),
		"public void onConfigurationChanged(Configuration config)",
	} {
		if !strings.Contains(java, want) {
			t.Errorf("GwHostActivity.java lacks %q", want)
		}
	}
	// The scheme has to leave before the first geometry, since Dial returns on
	// that, and under the lock, or surfaceChanged could send one in between.
	if !strings.Contains(java, "synchronized (sendLock) { "+
		"out = new DataOutputStream(peer.getOutputStream()); sendColorScheme(); } sendConfig();") {
		t.Error("accept() no longer sends the color scheme ahead of any geometry")
	}
	const mapping = "int scheme = night == Configuration.UI_MODE_NIGHT_YES ? SCHEME_DARK " +
		": night == Configuration.UI_MODE_NIGHT_NO ? SCHEME_LIGHT : SCHEME_UNKNOWN; "
	send := javaBody(java, "private void sendColorScheme()")
	for _, want := range []string{
		"& Configuration.UI_MODE_NIGHT_MASK; " + mapping,
		"send(MSG_COLOR_SCHEME, new byte[] {(byte) scheme});",
	} {
		if !strings.Contains(send, want) {
			t.Errorf("sendColorScheme lacks %q", want)
		}
	}
	for _, method := range []string{"void onConfigurationChanged(", "void onResume()"} {
		if !strings.Contains(javaBody(java, method), "sendColorScheme();") {
			t.Errorf("%s no longer sends the color scheme", method)
		}
	}
	changes := regexp.MustCompile(`android:configChanges="([^"]*)"`).
		FindStringSubmatch(read("host/AndroidManifest.xml"))
	if changes == nil || !strings.Contains("|"+changes[1]+"|", "|uiMode|") {
		t.Error("the manifest does not handle uiMode: a switch would recreate the Activity and end the Go process")
	}
}
