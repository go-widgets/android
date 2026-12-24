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

// The Java half has no test runner here, so what it must agree with Go on is
// read from its source and the manifest.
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
	java := read("host/java/org/gowidgets/androidhost/GwHostActivity.java")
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
	// The scheme has to leave before the first geometry: Dial returns on that.
	if !regexp.MustCompile(`sendColorScheme\(\);\s*}\s*sendConfig\(\);`).MatchString(java) {
		t.Error("accept() no longer sends the color scheme ahead of the geometry")
	}
	changes := regexp.MustCompile(`android:configChanges="([^"]*)"`).
		FindStringSubmatch(read("host/AndroidManifest.xml"))
	if changes == nil || !strings.Contains("|"+changes[1]+"|", "|uiMode|") {
		t.Error("the manifest does not handle uiMode: a switch would recreate the Activity and end the Go process")
	}
}
