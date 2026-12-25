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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCDNJS serves the cdnjs API and CDN for the given latest versions. Each file has the
// content "<library>/<version>/<path>". If corrupt is set, the CDN serves different content
// than the published SRI hashes describe.
func fakeCDNJS(t *testing.T, latest map[string]string, corrupt bool) *httptest.Server {
	t.Helper()

	content := func(name, version, path string) []byte {
		return []byte(name + "/" + version + "/" + path)
	}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/{name}", func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"version": latest[r.PathValue("name")]}))
	})

	mux.HandleFunc("GET /api/{name}/{version}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		sri := map[string]string{}

		for _, lib := range libraries {
			if lib.name != name {
				continue
			}

			for _, a := range lib.assets {
				sum := sha512.Sum512(content(name, r.PathValue("version"), a.path))
				sri[a.path] = "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
			}
		}

		assert.NoError(t, json.NewEncoder(w).Encode(map[string]map[string]string{"sri": sri}))
	})

	mux.HandleFunc("GET /cdn/{name}/{version}/{path...}", func(w http.ResponseWriter, r *http.Request) {
		body := content(r.PathValue("name"), r.PathValue("version"), r.PathValue("path"))

		if corrupt {
			body = append(body, '!')
		}

		_, _ = w.Write(body)
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return server
}

// copyRepoFiles copies the Dockerfile and index.html of the repository into a temporary directory.
func copyRepoFiles(t *testing.T) (string, string) {
	t.Helper()

	dir := t.TempDir()
	dockerfile := filepath.Join(dir, "Dockerfile")
	index := filepath.Join(dir, "index.html")

	for src, dst := range map[string]string{"../../Dockerfile": dockerfile, "../../docker_root/index.html": index} {
		content, err := os.ReadFile(src)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(dst, content, 0o600))
	}

	return dockerfile, index
}

func TestRunUpdate(t *testing.T) {
	t.Parallel()

	dockerfilePath, indexPath := copyRepoFiles(t)
	original, err := os.ReadFile(dockerfilePath)
	require.NoError(t, err)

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
	}, false)

	out := &bytes.Buffer{}
	require.NoError(t, run(t.Context(), dockerfilePath, indexPath, server.URL+"/api", server.URL+"/cdn", out))

	assert.Equal(t, "- highlight.js "+currentHLJS+" → 99.0.0\n", out.String())

	dockerfile, err := os.ReadFile(dockerfilePath)
	require.NoError(t, err)

	index, err := os.ReadFile(indexPath)
	require.NoError(t, err)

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
	dockerfile, err := os.ReadFile(dockerfilePath)
	require.NoError(t, err)

	latest := map[string]string{}

	for _, lib := range libraries {
		latest[lib.name], err = argValue(string(dockerfile), lib.versionArg)
		require.NoError(t, err)
	}

	server := fakeCDNJS(t, latest, false)

	out := &bytes.Buffer{}
	require.NoError(t, run(t.Context(), dockerfilePath, indexPath, server.URL+"/api", server.URL+"/cdn", out))
	assert.Empty(t, out.String())

	after, err := os.ReadFile(dockerfilePath)
	require.NoError(t, err)
	assert.Equal(t, dockerfile, after)
}

func TestRunCorruptDownload(t *testing.T) {
	t.Parallel()

	dockerfilePath, indexPath := copyRepoFiles(t)
	dockerfile, err := os.ReadFile(dockerfilePath)
	require.NoError(t, err)

	server := fakeCDNJS(t, map[string]string{"highlight.js": "99.0.0"}, true)

	err = run(t.Context(), dockerfilePath, indexPath, server.URL+"/api", server.URL+"/cdn", &bytes.Buffer{})
	require.ErrorIs(t, err, errSRIMismatch)

	after, err := os.ReadFile(dockerfilePath)
	require.NoError(t, err)
	assert.Equal(t, dockerfile, after, "files must not be changed on errors")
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
