// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package utils_test

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AlphaOne1/sonicred/utils"
)

func TestParseLanguageHeader(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want []utils.LangPref
	}{
		{
			in:   "",
			want: []utils.LangPref{},
		},
		{
			in: "en-US,en;q=0.5",
			want: []utils.LangPref{
				{Lang: "en", Variant: "en-US", Pref: 1},
				{Lang: "en", Variant: "en", Pref: 0.5},
			},
		},
		{
			in: "es;q=0.1,de-DE;q=1,en-US;q=0.5,en;q=0.5",
			want: []utils.LangPref{
				{Lang: "de", Variant: "de-DE", Pref: 1},
				{Lang: "en", Variant: "en-US", Pref: 0.5},
				{Lang: "en", Variant: "en", Pref: 0.5},
				{Lang: "es", Variant: "es", Pref: 0.1},
			},
		},
		{
			in: "de;q=0,fr;q=0.000,en;q=0.1",
			want: []utils.LangPref{
				{Lang: "en", Variant: "en", Pref: 0.1},
			},
		},
		{
			// spaces are ignored, invalid entries and weights are skipped
			in: "fr ; q=0.8, de;q=1.5, en;q=abc, -x, es;q=1.0",
			want: []utils.LangPref{
				{Lang: "es", Variant: "es", Pref: 1},
				{Lang: "fr", Variant: "fr", Pref: 0.8},
			},
		},
		{
			in: "zh-Hant-TW;q=0.9,*;q=0.1",
			want: []utils.LangPref{
				{Lang: "zh", Variant: "zh-Hant-TW", Pref: 0.9},
				{Lang: "", Variant: "*", Pref: 0.1},
			},
		},
	}

	for i, test := range tests {
		t.Run(fmt.Sprintf("TestParseLanguageHeader-%d", i), func(t *testing.T) {
			t.Parallel()

			got := utils.ParseLanguageHeader(test.in)

			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("got %v, want %v", got, test.want)
			}
		})
	}
}

func TestCutLog(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want string
	}{
		{
			in:   strings.Repeat("test", 20),
			want: strings.Repeat("test", 15) + "t...",
		},
		{
			in:   "test",
			want: "test",
		},
		{
			in:   "",
			want: "",
		},
		{
			in:   strings.Repeat("a", 64),
			want: strings.Repeat("a", 64),
		},
		{
			in:   strings.Repeat("a", 65),
			want: strings.Repeat("a", 61) + "...",
		},
		{
			// counted in characters, not bytes, multibyte characters are not split
			in:   strings.Repeat("ä", 65),
			want: strings.Repeat("ä", 61) + "...",
		},
	}

	for i, test := range tests {
		t.Run(fmt.Sprintf("TestCutLog-%d", i), func(t *testing.T) {
			t.Parallel()

			got := utils.CutLog(test.in)

			if got != test.want {
				t.Errorf("got %s, want %s", got, test.want)
			}
		})
	}
}

func TestExecutableTime(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()

	if err != nil {
		t.Fatalf("could not determine executable: %v", err)
	}

	info, err := os.Stat(exe)

	if err != nil {
		t.Fatalf("could not stat executable: %v", err)
	}

	got := utils.ExecutableTime()

	if want := info.ModTime().Format(time.RFC3339); got != want {
		t.Errorf("got %s, want %s", got, want)
	}

	if _, err := time.Parse(time.RFC3339, got); err != nil {
		t.Errorf("result %q is not RFC3339: %v", got, err)
	}
}
