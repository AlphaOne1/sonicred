// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/AlphaOne1/midgard/handler/addheader"
	"github.com/AlphaOne1/midgard/helper"

	"github.com/AlphaOne1/sonicred/utils"

	"golang.org/x/net/http/httpguts"
)

// ErrInvalidHeader indicates an additional header with an invalid name or value.
var ErrInvalidHeader = errors.New("invalid header")

// headerParamToHeaders takes additional headers in the form of curl, e.g., "Content-Type: application/json",
// and generates key-value pairs of them. Names and values are validated according to RFC 9110, all invalid
// headers are reported together.
func headerParamToHeaders(param []string) ([][2]string, error) {
	headers := make([][2]string, 0, len(param))

	var errs []error

	for _, header := range param {
		slog.Info("adding header", slog.String("header", header))
		s := strings.SplitN(header, ":", 2)

		if len(s) != 2 {
			s = append(s, "")
		}

		// surrounding whitespace is not part of a header value (RFC 9110, section 5.5), so it is removed completely
		name, value := s[0], strings.TrimSpace(s[1])

		if !httpguts.ValidHeaderFieldName(name) {
			errs = append(errs, fmt.Errorf("%w: invalid name in %q", ErrInvalidHeader, header))
			continue
		}

		if !httpguts.ValidHeaderFieldValue(value) {
			errs = append(errs, fmt.Errorf("%w: invalid value in %q", ErrInvalidHeader, header))
			continue
		}

		headers = append(headers, [2]string{name, value})
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return headers, nil
}

// headerFilesToHeaders reads the additional header information from the given files
// and generates key-value pairs of them.
func headerFilesToHeaders(files []string) ([][2]string, error) {
	var allLines []string

	for _, filePath := range files {
		slog.Info("reading additional header file", slog.String("file", filePath))

		lines, err := readHeaderFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("could not process header file %v: %w", filePath, err)
		}

		allLines = append(allLines, lines...)
	}

	headers, err := headerParamToHeaders(allLines)

	if err != nil {
		return nil, fmt.Errorf("could not process header files: %w", err)
	}

	return headers, nil
}

// readHeaderFile opens and reads a header file, returning the parsed header lines.
func readHeaderFile(filePath string) ([]string, error) {
	fh, err := os.Open(filepath.Clean(filePath))

	if err != nil {
		return nil, fmt.Errorf("could not open file %v: %w", filePath, err)
	}

	defer func() { _ = fh.Close() }()

	return parseHeaderLines(fh)
}

// parseHeaderLines scans the reader and extracts header lines, handling comments
// and multi-line headers.
func parseHeaderLines(reader io.Reader) ([]string, error) {
	var lines []string
	scanner := bufio.NewScanner(reader)

	for scanner.Scan() {
		line := scanner.Text()

		if len(line) == 0 {
			continue
		}

		// Skip comments
		if strings.HasPrefix(line, "#") {
			continue
		}

		// Handle multi-line header content, continuation lines start with a space or a tab. As header values cannot
		// contain line breaks, the lines are joined with a space, like receivers do with folded header lines.
		if (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) && len(lines) > 0 {
			lines[len(lines)-1] = lines[len(lines)-1] + " " + strings.TrimSpace(line)
			continue
		}

		lines = append(lines, strings.TrimSpace(line))
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error scanning file: %w", err)
	}

	return lines, nil
}

// addHeaders generates the header-adding middleware. It adds the Server header and all the
// additional headers given as parameters.
func addHeaders(headers [][2]string) func(http.Handler) http.Handler {
	serverVal := ServerName

	if len(buildInfoTag) > 0 {
		serverVal = serverVal + "/" + buildInfoTag
	}

	return helper.Must(addheader.New(
		addheader.WithHeaders(
			append([][2]string{{"Server", serverVal}}, headers...),
		),
	))
}

// preprocessTryFiles sanitizes and pre-processes a list of try-file patterns,
// ensuring paths are adjusted for specific environments.
func preprocessTryFiles(tries []string) []string {
	result := make([]string, 0, len(tries))
	windowsDriveRe := regexp.MustCompile(`(?i)^(?:[A-Z]:[\\/]|\\\\|//)`)

	for _, tryFile := range tries {
		slog.Info("registering try-files", slog.String("pattern", tryFile))

		// preventing endless loops due to file handlers redirecting /index.html to /, also for index.html given
		// without leading /, as the result is used as request path as well
		if tryFile == "index.html" || strings.HasSuffix(tryFile, "/index.html") {
			tryFile = tryFile[:len(tryFile)-len("index.html")]
		}

		if runtime.GOOS == "windows" {
			if windowsDriveRe.MatchString(tryFile) {
				slog.Warn("found try-file that looks like an absolute windows path",
					slog.String("path", tryFile))
			}
		}

		result = append(result, tryFile)
	}

	return result
}

// addTryFiles looks if the given URI matches an existing file.
// If there is no file, a series of other files is tried instead.
func addTryFiles(tries []string, fileSystem fs.StatFS) func(http.Handler) http.Handler {
	tryFiles := preprocessTryFiles(tries)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			expandFunc := func(s string) string {
				switch s {
				case "uri":
					return r.URL.Path
				// case "query_params":
				//		return r.URL.RawQuery
				default:
					slog.Warn("unknown variable in tryfile", slog.String("name", s))
				}

				return ""
			}

			for _, filename := range tryFiles {
				path := os.Expand(filename, expandFunc)

				if len(path) == 0 {
					// since we operate on os.Root, we can have leading /
					path = "/"
				}

				if _, statErr := fileSystem.Stat(strings.TrimPrefix(path, "/")); statErr != nil {
					if strings.HasSuffix(path, "/") {
						if _, statErr2 := fileSystem.Stat(strings.TrimPrefix(path, "/") + "index.html"); statErr2 != nil {
							// path does not exist, has / suffix, and also path/index.html does not exist
							continue
						}
					} else {
						// path does not have /-suffix, and does not exist
						continue
					}
				}

				slog.Debug("using try file",
					slog.String("pattern", filename),
					slog.String("path", path))

				r.URL.Path = path

				next.ServeHTTP(w, r)

				return
			}

			slog.Debug("no try-files matched")
			next.ServeHTTP(w, r)
		})
	}
}

// checkValidFilePath validates incoming request file paths for length and format, ensuring they are safe and compliant.
func checkValidFilePath() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			const MaxPathPartLength = 255

			path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/")

			// Enforce a conservative limit for each path segment (common FS limit: 255 bytes)
			// This guards against overly long filenames like a single 256-char component.
			if path != "" {
				for part := range strings.SplitSeq(path, "/") {
					if part == "" {
						continue
					}

					if len(part) > MaxPathPartLength {
						http.Error(w, "name too long", http.StatusBadRequest)

						// we trim the path and parts to avoid logging overflows
						slog.Warn("filename too long, truncated",
							slog.Int("length", len(part)),
							slog.String("part", utils.CutLog(part)),
							slog.String("path", utils.CutLog(path)))

						return
					}
				}
			}

			if path != "" && !fs.ValidPath(path) {
				http.Error(w, "invalid path", http.StatusBadRequest)
				// we do not trim the path here, as it is already reasonably short and we want to see the error
				slog.Warn("invalid path", slog.String("path", path))

				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
