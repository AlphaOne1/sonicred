// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeOptions configures the misbehavior of fakeCDNJS.
type fakeOptions struct {
	corrupt     bool // the CDN serves different content than the published SRI hashes describe
	apiStatus   int  // status code of the API, if not 0
	invalidJSON bool // the API returns invalid JSON
	noSRI       bool // the API publishes no SRI hashes
	cdnStatus   int  // status code of the CDN, if not 0
}

// fakeCDNJS serves the cdnjs API and CDN for the given latest versions. Each file has the
// content "<library>/<version>/<path>".
func fakeCDNJS(t *testing.T, latest map[string]string, opts fakeOptions) *httptest.Server {
	t.Helper()

	content := func(name, version, path string) []byte {
		return []byte(name + "/" + version + "/" + path)
	}

	api := func(handler func(w http.ResponseWriter, r *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			switch {
			case opts.apiStatus != 0:
				w.WriteHeader(opts.apiStatus)
			case opts.invalidJSON:
				_, _ = w.Write([]byte("{"))
			default:
				handler(w, r)
			}
		}
	}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/{name}", api(func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"version": latest[r.PathValue("name")]}))
	}))

	mux.HandleFunc("GET /api/{name}/{version}", api(func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		sri := map[string]string{}

		for _, lib := range libraries {
			if lib.name != name || opts.noSRI {
				continue
			}

			for _, a := range lib.assets {
				sum := sha512.Sum512(content(name, r.PathValue("version"), a.path))
				sri[a.path] = "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
			}
		}

		assert.NoError(t, json.NewEncoder(w).Encode(map[string]map[string]string{"sri": sri}))
	}))

	mux.HandleFunc("GET /cdn/{name}/{version}/{path...}", func(w http.ResponseWriter, r *http.Request) {
		if opts.cdnStatus != 0 {
			w.WriteHeader(opts.cdnStatus)
			return
		}

		body := content(r.PathValue("name"), r.PathValue("version"), r.PathValue("path"))

		if opts.corrupt {
			body = append(body, '!')
		}

		_, _ = w.Write(body)
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return server
}

// copyRepoFiles copies the Dockerfile and index.html of the repository into a temporary directory.
// readFile reads a file of the test and fails the test on error.
func readFile(t *testing.T, path string) []byte {
	t.Helper()

	content, err := os.ReadFile(path) //nolint:gosec // paths are set by the test
	require.NoError(t, err)

	return content
}

func copyRepoFiles(t *testing.T) (string, string) {
	t.Helper()

	dir := t.TempDir()
	dockerfile := filepath.Join(dir, "Dockerfile")
	index := filepath.Join(dir, "index.html")

	for src, dst := range map[string]string{"../../Dockerfile": dockerfile, "../../docker_root/index.html": index} {
		content := readFile(t, src)
		require.NoError(t, os.WriteFile(dst, content, 0o600))
	}

	return dockerfile, index
}

func TestRunUpdate(t *testing.T) {
	t.Parallel()

	dockerfilePath, indexPath := copyRepoFiles(t)
	original := readFile(t, dockerfilePath)

	currentMarked, err := argValue(string(original), "MARKED_VER")
	require.NoError(t, err)

	currentHLJS, err := argValue(string(original), "HLJS_VER")
	require.NoError(t, err)

	currentGHMD, err := argValue(string(original), "GHMD_VER")
	require.NoError(t, err)

	server := fakeCDNJS(t, map[string]string{
		"highlight.js":        "99.0.0",
		"marked":              currentMarked,
		"marked-highlight":    "0.0.1", // older, must not be downgraded
		"github-markdown-css": "99.0.0-beta.1",
	}, fakeOptions{})

	out := &bytes.Buffer{}
	require.NoError(t, run(t.Context(), dockerfilePath, indexPath, server.URL+"/api", server.URL+"/cdn", out))

	assert.Equal(t, "- highlight.js "+currentHLJS+" → 99.0.0\n", out.String())

	dockerfile := readFile(t, dockerfilePath)

	index := readFile(t, indexPath)

	version, err := argValue(string(dockerfile), "HLJS_VER")
	require.NoError(t, err)
	assert.Equal(t, "99.0.0", version)

	version, err = argValue(string(dockerfile), "GHMD_VER")
	require.NoError(t, err)
	assert.Equal(t, currentGHMD, version)

	for _, a := range libraries[0].assets {
		content := []byte("highlight.js/99.0.0/" + a.path)
		sum256 := sha256.Sum256(content)
		sum384 := sha512.Sum384(content)

		checksum, err := argValue(string(dockerfile), a.shaArg)
		require.NoError(t, err)
		assert.Equal(t, hex.EncodeToString(sum256[:]), checksum, a.path)

		assert.Contains(t, string(index), fallbackBase+"/highlight.js/99.0.0/"+a.path+"',\n")
		assert.Contains(t, string(index), "'sha384-"+base64.StdEncoding.EncodeToString(sum384[:])+"'")
	}

	assert.NotContains(t, string(index), "/highlight.js/"+currentHLJS+"/")
	assert.Equal(t, 1, strings.Count(string(index), "/marked/"+currentMarked+"/"))
}

func TestRunUpToDate(t *testing.T) {
	t.Parallel()

	dockerfilePath, indexPath := copyRepoFiles(t)
	dockerfile := readFile(t, dockerfilePath)

	latest := map[string]string{}

	for _, lib := range libraries {
		version, err := argValue(string(dockerfile), lib.versionArg)
		require.NoError(t, err)

		latest[lib.name] = version
	}

	server := fakeCDNJS(t, latest, fakeOptions{})

	out := &bytes.Buffer{}
	require.NoError(t, run(t.Context(), dockerfilePath, indexPath, server.URL+"/api", server.URL+"/cdn", out))
	assert.Empty(t, out.String())

	after := readFile(t, dockerfilePath)
	assert.Equal(t, dockerfile, after)
}

func TestRunErrors(t *testing.T) {
	t.Parallel()

	// all libraries in their current version, except highlight.js, which has a newer one
	repoDockerfile, err := os.ReadFile("../../Dockerfile")
	require.NoError(t, err)

	newer := map[string]string{}

	for _, lib := range libraries {
		newer[lib.name], err = argValue(string(repoDockerfile), lib.versionArg)
		require.NoError(t, err)
	}

	newer["highlight.js"] = "99.0.0"

	tests := []struct {
		name    string
		latest  map[string]string
		opts    fakeOptions
		prepare func(t *testing.T, dockerfile, index string) // modifies the files before the run
		err     error
		errText string
	}{
		{name: "corrupt download", latest: newer, opts: fakeOptions{corrupt: true}, err: errSRIMismatch},
		{name: "no SRI published", latest: newer, opts: fakeOptions{noSRI: true}, err: errSRIMissing},
		{name: "API error", latest: newer, opts: fakeOptions{apiStatus: http.StatusBadGateway}, err: errStatus},
		{name: "file missing on CDN", latest: newer, opts: fakeOptions{cdnStatus: http.StatusNotFound}, err: errStatus},
		{name: "invalid JSON", latest: newer, opts: fakeOptions{invalidJSON: true}, errText: "could not decode"},
		{name: "no version", latest: map[string]string{}, err: errNoVersion},
		{
			name: "version argument missing", latest: newer, err: errNoArg,
			prepare: func(t *testing.T, dockerfile, _ string) {
				t.Helper()
				replaceInFile(t, dockerfile, "ARG HLJS_VER=", "ARG OTHER_VER=")
			},
		},
		{
			name: "checksum argument missing", latest: newer, err: errNoArg,
			prepare: func(t *testing.T, dockerfile, _ string) {
				t.Helper()
				replaceInFile(t, dockerfile, "ARG HLJS_CSS_SHA256=", "ARG OTHER_SHA256=")
			},
		},
		{
			name: "fallback URL missing", latest: newer, err: errNoURL,
			prepare: func(t *testing.T, _, index string) {
				t.Helper()
				replaceInFile(t, index, "/styles/github.min.css',", "/styles/other.min.css',")
			},
		},
		{
			name: "Dockerfile missing", latest: newer, err: os.ErrNotExist,
			prepare: func(t *testing.T, dockerfile, _ string) {
				t.Helper()
				require.NoError(t, os.Remove(dockerfile))
			},
		},
		{
			name: "index missing", latest: newer, err: os.ErrNotExist,
			prepare: func(t *testing.T, _, index string) {
				t.Helper()
				require.NoError(t, os.Remove(index))
			},
		},
		{
			name: "Dockerfile not writable", latest: newer, err: os.ErrPermission,
			prepare: func(t *testing.T, dockerfile, _ string) {
				t.Helper()
				skipIfRoot(t)
				require.NoError(t, os.Chmod(dockerfile, 0o400))
			},
		},
		{
			name: "index not writable", latest: newer, err: os.ErrPermission,
			prepare: func(t *testing.T, _, index string) {
				t.Helper()
				skipIfRoot(t)
				require.NoError(t, os.Chmod(index, 0o400))
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			dockerfilePath, indexPath := copyRepoFiles(t)

			if test.prepare != nil {
				test.prepare(t, dockerfilePath, indexPath)
			}

			server := fakeCDNJS(t, test.latest, test.opts)
			out := &bytes.Buffer{}

			err := run(t.Context(), dockerfilePath, indexPath, server.URL+"/api", server.URL+"/cdn", out)

			if test.errText != "" {
				require.ErrorContains(t, err, test.errText)
			} else {
				require.ErrorIs(t, err, test.err)
			}

			assert.Empty(t, out.String(), "no changes must be reported on errors")
		})
	}
}

func TestRunUnreachable(t *testing.T) {
	t.Parallel()

	dockerfilePath, indexPath := copyRepoFiles(t)
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()

	err := run(t.Context(), dockerfilePath, indexPath, server.URL+"/api", server.URL+"/cdn", &bytes.Buffer{})
	require.ErrorContains(t, err, "could not get")

	err = run(t.Context(), dockerfilePath, indexPath, "http://invalid\x7f", server.URL+"/cdn", &bytes.Buffer{})
	require.ErrorContains(t, err, "could not create request")
}

// replaceInFile replaces old exactly once by replacement in the file.
func replaceInFile(t *testing.T, path, old, replacement string) {
	t.Helper()

	content := readFile(t, path)
	require.Equal(t, 1, strings.Count(string(content), old), old)
	updated := strings.Replace(string(content), old, replacement, 1)
	require.NoError(t, os.WriteFile(path, []byte(updated), 0o600))
}

// skipIfRoot skips the test for root, who can write files without write permission.
func skipIfRoot(t *testing.T) {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
}

func TestVerifySRI(t *testing.T) {
	t.Parallel()

	content := []byte("content")
	sum256 := sha256.Sum256(content)
	sum384 := sha512.Sum384(content)
	sum512 := sha512.Sum512(content)

	require.NoError(t, verifySRI(content, "sha256-"+base64.StdEncoding.EncodeToString(sum256[:])))
	require.NoError(t, verifySRI(content, "sha384-"+base64.StdEncoding.EncodeToString(sum384[:])))
	require.NoError(t, verifySRI(content, "sha512-"+base64.StdEncoding.EncodeToString(sum512[:])))

	require.ErrorIs(t, verifySRI(content, ""), errSRIMissing)
	require.ErrorIs(t, verifySRI(content, "invalid"), errSRIInvalid)
	require.ErrorIs(t, verifySRI(content, "md5-abc"), errSRIInvalid)
	require.ErrorIs(t, verifySRI(content, "sha512-"+base64.StdEncoding.EncodeToString(sum384[:])), errSRIMismatch)
}

func TestNewer(t *testing.T) {
	t.Parallel()

	const current = "11.12.0"

	tests := []struct {
		version string
		current string
		newer   bool
	}{
		{"11.13.0", current, true},
		{"11.12.1", current, true},
		{"12.0.0", "11.99.99", true},
		{current, current, false},
		{"11.11.0", current, false},
		{"11.12.0.1", current, true},
		{"11.12", current, false},
		{"12.0.0-beta.1", current, false},
		{"99.0.0-beta.1", "5.9.0", false},
		{"12.0.0", "invalid", false},
	}

	for _, test := range tests {
		assert.Equal(t, test.newer, newer(test.version, test.current), "%s > %s", test.version, test.current)
	}
}

func TestArgs(t *testing.T) {
	t.Parallel()

	dockerfile := "ARG A=1\nARG AB=2\nRUN echo ARG A=3\n"

	value, err := argValue(dockerfile, "A")
	require.NoError(t, err)
	assert.Equal(t, "1", value)

	updated, err := setArg(dockerfile, "A", "4")
	require.NoError(t, err)
	assert.Equal(t, "ARG A=4\nARG AB=2\nRUN echo ARG A=3\n", updated)

	_, err = argValue(dockerfile, "C")
	require.ErrorIs(t, err, errNoArg)

	_, err = setArg("ARG A=1\nARG A=2\n", "A", "3")
	require.ErrorIs(t, err, errNoArg)
}

// TestMainFunction is not parallel, as it modifies the command line, the default logger and exitFunc.
func TestMainFunction(t *testing.T) {
	dockerfilePath, indexPath := copyRepoFiles(t)
	dockerfile := readFile(t, dockerfilePath)

	latest := map[string]string{}

	for _, lib := range libraries {
		version, err := argValue(string(dockerfile), lib.versionArg)
		require.NoError(t, err)

		latest[lib.name] = version
	}

	server := fakeCDNJS(t, latest, fakeOptions{})

	tests := []struct {
		name     string
		args     []string
		wantExit bool
	}{
		{
			name: "up to date",
			args: []string{"-dockerfile", dockerfilePath, "-index", indexPath,
				"-api", server.URL + "/api", "-cdn", server.URL + "/cdn"},
		},
		{
			name: "missing Dockerfile",
			args: []string{"-dockerfile", filepath.Join(t.TempDir(), "missing"), "-index", indexPath,
				"-api", server.URL + "/api", "-cdn", server.URL + "/cdn"},
			wantExit: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			previousArgs, previousFlags, previousLogger := os.Args, flag.CommandLine, slog.Default()

			t.Cleanup(func() {
				os.Args, flag.CommandLine, exitFunc = previousArgs, previousFlags, os.Exit

				slog.SetDefault(previousLogger)
			})

			os.Args = append([]string{"webassets"}, test.args...)
			flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ContinueOnError)

			exitCode := -1

			// exitFunc must not return, as main would continue
			exitFunc = func(code int) {
				exitCode = code

				panic("exit")
			}

			func() {
				defer func() {
					if r := recover(); r != nil && r != "exit" {
						panic(r)
					}
				}()

				main()
			}()

			if test.wantExit {
				assert.Equal(t, 1, exitCode)
			} else {
				assert.Equal(t, -1, exitCode, "main must not exit on success")
			}
		})
	}
}
