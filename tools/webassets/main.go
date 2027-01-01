// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

// Command webassets updates the third party web assets of the example documentation site.
// It queries cdnjs for the latest version of each library and updates the versions and SHA-256
// checksums in the Dockerfile as well as the CDN fallback URLs and their SRI hashes in the index.html.
// Downloaded files are verified against the SRI hashes published by cdnjs. The updated libraries
// are printed to stdout as markdown list, one line per library.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// asset is a file of a library, together with the Dockerfile argument holding its SHA-256 checksum.
type asset struct {
	path   string
	shaArg string
}

// library is a library on cdnjs, together with the Dockerfile argument holding its version.
type library struct {
	name       string
	versionArg string
	assets     []asset
}

// libraries lists the web assets of the example documentation site.
var libraries = []library{ //nolint:gochecknoglobals // static table of the web assets
	{
		name:       "highlight.js",
		versionArg: "HLJS_VER",
		assets: []asset{
			{path: "highlight.min.js", shaArg: "HLJS_JS_SHA256"},
			{path: "styles/github.min.css", shaArg: "HLJS_CSS_SHA256"},
			{path: "styles/github-dark-dimmed.min.css", shaArg: "HLJS_DARK_CSS_SHA256"},
		},
	},
	{
		name:       "marked",
		versionArg: "MARKED_VER",
		assets:     []asset{{path: "lib/marked.umd.min.js", shaArg: "MARKED_SHA256"}},
	},
	{
		name:       "marked-highlight",
		versionArg: "MARKED_HL_VER",
		assets:     []asset{{path: "index.umd.min.js", shaArg: "MARKED_HL_SHA256"}},
	},
	{
		name:       "github-markdown-css",
		versionArg: "GHMD_VER",
		assets:     []asset{{path: "github-markdown.min.css", shaArg: "GHMD_SHA256"}},
	},
}

// fallbackBase is the base URL of the CDN fallback URLs in the index.
const fallbackBase = "https://cdnjs.cloudflare.com/ajax/libs"

// requestTimeout limits the duration of a single HTTP request.
const requestTimeout = 30 * time.Second

// exitFunc holds os.Exit for normal operations and is overridden for testing.
var exitFunc = os.Exit //nolint:gochecknoglobals // replaced by tests

// filePermissions are the permissions of the updated files, if they are created.
const filePermissions = 0o644

var (
	errStatus      = errors.New("unexpected HTTP status")
	errNoVersion   = errors.New("no version found")
	errNoArg       = errors.New("argument not found exactly once")
	errNoURL       = errors.New("fallback URL with SRI hash not found exactly once")
	errSRIMissing  = errors.New("no SRI hash published")
	errSRIInvalid  = errors.New("SRI hash invalid")
	errSRIMismatch = errors.New("SRI hash does not match the downloaded file")
)

// updater holds the configuration and the file contents being updated.
type updater struct {
	client     *http.Client
	apiBase    string
	cdnBase    string
	dockerfile string
	index      string
}

func main() {
	dockerfilePath := flag.String("dockerfile", "Dockerfile", "path of the Dockerfile")
	indexPath := flag.String("index", "docker_root/index.html", "path of the index.html")
	apiBase := flag.String("api", "https://api.cdnjs.com/libraries", "base URL of the cdnjs API")
	cdnBase := flag.String("cdn", fallbackBase, "base URL of the cdnjs CDN to download from")

	flag.Parse()

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	if err := run(context.Background(), *dockerfilePath, *indexPath, *apiBase, *cdnBase, os.Stdout); err != nil {
		slog.Error("could not update web assets", slog.String("error", err.Error()))
		exitFunc(1)
	}
}

// run updates the files and prints the updated libraries to out.
func run(ctx context.Context, dockerfilePath, indexPath, apiBase, cdnBase string, out io.Writer) error {
	dockerfile, err := os.ReadFile(filepath.Clean(dockerfilePath))

	if err != nil {
		return fmt.Errorf("could not read Dockerfile: %w", err)
	}

	index, err := os.ReadFile(filepath.Clean(indexPath))

	if err != nil {
		return fmt.Errorf("could not read index: %w", err)
	}

	upd := &updater{
		client:     &http.Client{Timeout: requestTimeout},
		apiBase:    strings.TrimSuffix(apiBase, "/"),
		cdnBase:    strings.TrimSuffix(cdnBase, "/"),
		dockerfile: string(dockerfile),
		index:      string(index),
	}

	var changes []string

	for _, lib := range libraries {
		change, err := upd.update(ctx, lib)

		if err != nil {
			return fmt.Errorf("could not update %s: %w", lib.name, err)
		}

		if change != "" {
			changes = append(changes, change)
		}
	}

	if len(changes) == 0 {
		slog.Info("all web assets are up to date")
		return nil
	}

	if err := writeFile(dockerfilePath, upd.dockerfile); err != nil {
		return fmt.Errorf("could not write Dockerfile: %w", err)
	}

	if err := writeFile(indexPath, upd.index); err != nil {
		return fmt.Errorf("could not write index: %w", err)
	}

	for _, change := range changes {
		if _, err := fmt.Fprintln(out, change); err != nil {
			return fmt.Errorf("could not print changes: %w", err)
		}
	}

	return nil
}

// writeFile writes the content to the file at path.
func writeFile(path, content string) error {
	//nolint:gosec // the files are part of the repository and readable by everyone
	if err := os.WriteFile(filepath.Clean(path), []byte(content), filePermissions); err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}

	return nil
}

// update updates the library to its latest version, if it is newer than the current one.
// It returns a description of the change or an empty string, if nothing changed.
func (u *updater) update(ctx context.Context, lib library) (string, error) {
	current, err := argValue(u.dockerfile, lib.versionArg)

	if err != nil {
		return "", err
	}

	var info struct {
		Version string `json:"version"`
	}

	if err := u.getJSON(ctx, u.apiBase+"/"+lib.name+"?fields=version", &info); err != nil {
		return "", err
	}

	if info.Version == "" {
		return "", errNoVersion
	}

	if !newer(info.Version, current) {
		slog.Info("up to date", slog.String("library", lib.name), slog.String("version", current),
			slog.String("latest", info.Version))

		return "", nil
	}

	var sri struct {
		SRI map[string]string `json:"sri"`
	}

	if err := u.getJSON(ctx, u.apiBase+"/"+lib.name+"/"+info.Version+"?fields=sri", &sri); err != nil {
		return "", err
	}

	for _, file := range lib.assets {
		if err := u.updateAsset(ctx, lib.name, current, info.Version, file, sri.SRI[file.path]); err != nil {
			return "", fmt.Errorf("%s: %w", file.path, err)
		}
	}

	if u.dockerfile, err = setArg(u.dockerfile, lib.versionArg, info.Version); err != nil {
		return "", err
	}

	slog.Info("updated", slog.String("library", lib.name), slog.String("from", current),
		slog.String("to", info.Version))

	return fmt.Sprintf("- %s %s → %s", lib.name, current, info.Version), nil
}

// updateAsset downloads the asset in the given version, verifies it against the published SRI hash
// and updates its checksum in the Dockerfile as well as its fallback URL and SRI hash in the index.
func (u *updater) updateAsset(ctx context.Context, name, current, latest string, file asset, published string) error {
	content, err := u.get(ctx, u.cdnBase+"/"+name+"/"+latest+"/"+file.path)

	if err != nil {
		return err
	}

	if err := verifySRI(content, published); err != nil {
		return err
	}

	sum256 := sha256.Sum256(content)

	if u.dockerfile, err = setArg(u.dockerfile, file.shaArg, hex.EncodeToString(sum256[:])); err != nil {
		return err
	}

	sum384 := sha512.Sum384(content)
	fallback := regexp.MustCompile(
		`(` + regexp.QuoteMeta(fallbackBase+"/"+name+"/") + `)` + regexp.QuoteMeta(current) +
			`(` + regexp.QuoteMeta("/"+file.path) + `'\s*,\s*')sha384-[A-Za-z0-9+/=]+`)

	if len(fallback.FindAllStringIndex(u.index, -1)) != 1 {
		return errNoURL
	}

	u.index = fallback.ReplaceAllString(u.index,
		"${1}"+latest+"${2}sha384-"+base64.StdEncoding.EncodeToString(sum384[:]))

	return nil
}

// get downloads the given URL.
func (u *updater) get(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)

	if err != nil {
		return nil, fmt.Errorf("could not create request: %w", err)
	}

	resp, err := u.client.Do(req)

	if err != nil {
		return nil, fmt.Errorf("could not get %s: %w", url, err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w %d for %s", errStatus, resp.StatusCode, url)
	}

	body, err := io.ReadAll(resp.Body)

	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", url, err)
	}

	return body, nil
}

// getJSON downloads the given URL and decodes the JSON content into target.
func (u *updater) getJSON(ctx context.Context, url string, target any) error {
	body, err := u.get(ctx, url)

	if err != nil {
		return err
	}

	if err := json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("could not decode %s: %w", url, err)
	}

	return nil
}

// verifySRI checks content against an SRI hash, e.g. sha512-<base64>.
func verifySRI(content []byte, sri string) error {
	if sri == "" {
		return errSRIMissing
	}

	algorithm, expected, found := strings.Cut(sri, "-")

	if !found {
		return fmt.Errorf("%w: %q", errSRIInvalid, sri)
	}

	var hasher hash.Hash

	switch algorithm {
	case "sha256":
		hasher = sha256.New()
	case "sha384":
		hasher = sha512.New384()
	case "sha512":
		hasher = sha512.New()
	default:
		return fmt.Errorf("%w: unsupported algorithm %q", errSRIInvalid, algorithm)
	}

	hasher.Write(content)

	if base64.StdEncoding.EncodeToString(hasher.Sum(nil)) != expected {
		return errSRIMismatch
	}

	return nil
}

// argRegexp returns the regular expression matching the given ARG line of the Dockerfile.
func argRegexp(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^(ARG ` + regexp.QuoteMeta(name) + `=)(\S+)$`)
}

// argValue returns the value of the given ARG of the Dockerfile.
func argValue(dockerfile, name string) (string, error) {
	matches := argRegexp(name).FindAllStringSubmatch(dockerfile, -1)

	if len(matches) != 1 {
		return "", fmt.Errorf("%w: %s", errNoArg, name)
	}

	return matches[0][2], nil
}

// setArg sets the value of the given ARG of the Dockerfile.
func setArg(dockerfile, name, value string) (string, error) {
	if _, err := argValue(dockerfile, name); err != nil {
		return "", err
	}

	return argRegexp(name).ReplaceAllString(dockerfile, "${1}"+value), nil
}

// versionRegexp matches versions consisting only of numeric parts separated by dots.
var versionRegexp = regexp.MustCompile(`^\d+(\.\d+)*$`)

// newer reports whether version is newer than current. Both have to consist of numeric parts
// separated by dots; other versions, e.g. pre-releases, are never considered newer.
func newer(version, current string) bool {
	if !versionRegexp.MatchString(version) || !versionRegexp.MatchString(current) {
		return false
	}

	versionParts := strings.Split(version, ".")
	currentParts := strings.Split(current, ".")

	for i := range max(len(versionParts), len(currentParts)) {
		if v, c := part(versionParts, i), part(currentParts, i); v != c {
			return v > c
		}
	}

	return false
}

// part returns the numeric version part at index i, missing parts are 0.
// The parts have to be validated to be numeric before.
func part(parts []string, i int) int {
	if i >= len(parts) {
		return 0
	}

	value, _ := strconv.Atoi(parts[i])

	return value
}
