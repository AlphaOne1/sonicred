// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// strings used in multiple tests.
const (
	headerA   = "X-A: a"
	nameA     = "X-A"
	nameEmpty = "X-Empty"
	uri       = "$uri"
	uriDir    = "$uri/"
	index     = "/index.html"
	indexFile = "index.html"
	spa       = "/spa.html"
	missing   = "/missing"
	file      = "/file.txt"
	dir       = "/dir"
)

func TestParseHeaderLines(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    []string
		wantErr error
	}{
		{name: "empty"},
		{name: "only comments and blank lines", input: "# comment\n\n#X-Not: header\n"},
		{name: "headers", input: "X-A: a\nX-B: b", want: []string{headerA, "X-B: b"}},
		{name: "surrounding spaces", input: "X-A: a  \r\n", want: []string{headerA}},
		{name: "comments between", input: "X-A: a\n# comment\nX-B: b\n", want: []string{headerA, "X-B: b"}},
		{name: "continuation", input: "X-A: a\n  b\n c\n", want: []string{"X-A: a b c"}},
		{name: "continuation after comment", input: "X-A: a\n# comment\n b\n", want: []string{"X-A: a b"}},
		{name: "continuation without header", input: " X-A: a\n", want: []string{headerA}},
		{name: "tab continuation", input: "X-A: a\n\tb\n \tc\n", want: []string{"X-A: a b c"}},
		{name: "tab continuation without header", input: "\tX-A: a\n", want: []string{headerA}},
		{name: "too long line", input: "X-A: " + strings.Repeat("a", bufio.MaxScanTokenSize), wantErr: bufio.ErrTooLong},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			lines, err := parseHeaderLines(strings.NewReader(test.input))

			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, test.want, lines)
		})
	}
}

func TestHeaderParamToHeaders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		param   string
		want    [2]string
		wantErr bool
	}{
		{param: headerA, want: [2]string{nameA, "a"}},
		{param: "X-A:a", want: [2]string{nameA, "a"}},
		{param: "X-A:   a  ", want: [2]string{nameA, "a"}},
		{param: "X-A: a: b", want: [2]string{nameA, "a: b"}},
		{param: "X-A: a\tb", want: [2]string{nameA, "a\tb"}},
		{param: nameEmpty, want: [2]string{nameEmpty, ""}},
		{param: "X-Empty:", want: [2]string{nameEmpty, ""}},
		{param: "", wantErr: true},
		{param: ": a", wantErr: true},
		{param: "X-A : a", wantErr: true},
		{param: "X A: a", wantErr: true},
		{param: "X-Ä: a", wantErr: true},
		{param: "X-A: a\x00b", wantErr: true},
		{param: "X-A: a\x7fb", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.param, func(t *testing.T) {
			t.Parallel()

			headers, err := headerParamToHeaders([]string{test.param})

			if test.wantErr {
				require.ErrorIs(t, err, ErrInvalidHeader)
				assert.Nil(t, headers)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, [][2]string{test.want}, headers)
		})
	}
}

func TestHeaderParamToHeadersReportsAll(t *testing.T) {
	t.Parallel()

	_, err := headerParamToHeaders([]string{"X A: a", headerA, "X-B: b\x00"})

	require.ErrorIs(t, err, ErrInvalidHeader)
	assert.Contains(t, err.Error(), `"X A: a"`)
	assert.Contains(t, err.Error(), `"X-B: b\x00"`)
}

func TestPreprocessTryFiles(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want string
	}{
		{in: uri, want: uri},
		{in: index, want: "/"},
		{in: "$uri/index.html", want: uriDir},
		{in: "/sub/index.html", want: "/sub/"},
		{in: "/index.htm", want: "/index.htm"},
		{in: spa, want: spa},
		{in: indexFile, want: ""},
		{in: "sub/index.html", want: "sub/"},
		{in: "myindex.html", want: "myindex.html"},
	}

	for _, test := range tests {
		t.Run(test.in, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, []string{test.want}, preprocessTryFiles([]string{test.in}))
		})
	}
}

// TestAddTryFiles is not parallel, as it captures the logs.
func TestAddTryFiles(t *testing.T) {
	fileSystem := fstest.MapFS{
		indexFile:          {Data: []byte("index")},
		"file.txt":         {Data: []byte("file")},
		"dir/index.html":   {Data: []byte("dir index")},
		"noindex/file.txt": {Data: []byte("no index")},
	}

	tests := []struct {
		name     string
		tries    []string
		path     string
		wantPath string
		wantWarn bool
	}{
		{name: "no try files", path: missing, wantPath: missing},
		{name: "existing file", tries: []string{uri}, path: file, wantPath: file},
		{name: "no match", tries: []string{uri}, path: missing, wantPath: missing},
		{name: "fallback", tries: []string{uri, index}, path: missing, wantPath: "/"},
		{name: "first match wins", tries: []string{file, index}, path: missing, wantPath: file},
		{name: "directory with index", tries: []string{uriDir}, path: dir, wantPath: "/dir/"},
		{name: "directory without index", tries: []string{uriDir}, path: "/noindex", wantPath: "/noindex"},
		{name: "directory needs slash", tries: []string{uri, file}, path: dir, wantPath: dir},
		{
			name: "unknown variable", tries: []string{"$file/file.txt"}, path: missing,
			wantPath: file, wantWarn: true,
		},
		{name: "empty expansion", tries: []string{"${file}"}, path: missing, wantPath: "/", wantWarn: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			logs := captureLogs(t, 0)

			var gotPath string

			handler := addTryFiles(test.tries, fileSystem)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
			}))

			handler.ServeHTTP(httptest.NewRecorder(),
				httptest.NewRequestWithContext(t.Context(), http.MethodGet, test.path, nil))

			assert.Equal(t, test.wantPath, gotPath)
			assert.Equal(t, test.wantWarn, len(logEntries(t, logs, "unknown variable in tryfile")) > 0)
		})
	}
}

func TestTryFilesNoRedirectLoop(t *testing.T) {
	t.Parallel()

	tests := [][]string{
		{index},
		{indexFile},
		{uri, indexFile},
		{uriDir, indexFile},
		{spa},
	}

	for _, tries := range tests {
		t.Run(strings.Join(tries, ","), func(t *testing.T) {
			t.Parallel()

			handler, cleanup, err := generateFileHandler(false, "/", "testroot/", true, nil, tries, nil, nil)
			require.NoError(t, err)

			t.Cleanup(cleanup)

			for _, path := range []string{"/", missing, "/missing/", index} {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))

				// a redirect must lead somewhere else, the target must not redirect again
				if location := rec.Header().Get("Location"); location != "" {
					locationURL, err := url.Parse(location)
					require.NoError(t, err)

					targetPath := (&url.URL{Path: path}).ResolveReference(locationURL).Path
					target := httptest.NewRecorder()
					handler.ServeHTTP(target, httptest.NewRequestWithContext(t.Context(), http.MethodGet, targetPath, nil))
					assert.Equal(t, http.StatusOK, target.Code, "%s redirects to %s, which redirects again", path, targetPath)

					continue
				}

				assert.Equal(t, http.StatusOK, rec.Code, path)
			}
		})
	}
}
