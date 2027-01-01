// SPDX-FileCopyrightText: 2026 The SonicRed contributors.
// SPDX-License-Identifier: MPL-2.0

// Package main contains the server logic of SonicRed.
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/AlphaOne1/geany"
	"github.com/AlphaOne1/midgard"
	"github.com/AlphaOne1/midgard/defs"
	"github.com/AlphaOne1/midgard/handler/accesslog"
	"github.com/AlphaOne1/midgard/handler/accesslog/field"
	"github.com/AlphaOne1/midgard/handler/correlation"
	"github.com/AlphaOne1/midgard/helper"

	"github.com/AlphaOne1/sonicred/dirindex"
	"github.com/AlphaOne1/sonicred/instrumentation"
	"github.com/AlphaOne1/sonicred/service"
	"github.com/AlphaOne1/sonicred/utils"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	// Mozilla root certificates, only used if the system provides none (e.g. scratch
	// container images). Required for outgoing TLS, e.g. ACME or OTLP over HTTPS.
	_ "golang.org/x/crypto/x509roots/fallback"
)

// ServerName is the reported server name in the header.
const ServerName = "SonicRed"

// ReadTimeout is the timeout used to read header and body content.
const ReadTimeout = 2 * time.Second

// IdleTimeout is the maximum time to wait for the next request on a keep-alive connection.
const IdleTimeout = 30 * time.Second

// ServerShutdownTimeout is the timeout given to the server to do a controlled shutdown.
const ServerShutdownTimeout = 5 * time.Second

// ErrConversion is returned when a conversion fails.
var ErrConversion = errors.New("conversion error")

// ErrEmptyRootPath indicates that the root path configuration must not be empty.
var ErrEmptyRootPath = errors.New("root path must not be empty")

// ErrInvalidBasePath indicates that the base path configuration must start with a forward slash (/).
var ErrInvalidBasePath = errors.New("base path must start with /")

// ErrInvalidTrustedProxy indicates that a trusted proxy is neither an IP address nor a network in CIDR notation.
var ErrInvalidTrustedProxy = errors.New("trusted proxy must be an IP address or a network in CIDR notation")

// ErrInconsistentTraceParameters indicates that the trace-endpoint parameter is set while telemetry is disabled.
var ErrInconsistentTraceParameters = errors.New("trace-endpoint parameter is set, but telemetry is disabled")

// buildInfoTag holds the tag information of the version control system.
var buildInfoTag = "" //nolint:gochecknoglobals // set by the linker via -ldflags

// exitFunc holds os.Exit for normal operations and is overridden for testing.
var exitFunc = os.Exit //nolint:gochecknoglobals // replaced by tests

// startTime contains the time of the start of the executable.
var startTime = time.Now() //nolint:gochecknoglobals // process start time, set once at startup

//go:embed logo.tmpl
var logoTmpl string

// MultiStringValue is used for command line parsing, holding values of repeated parameter occurrences.
type MultiStringValue []string

// String returns the content as one string separated by comma, be careful, this is not a safe operation
// if the parameters may contain comma themselves.
func (m *MultiStringValue) String() string {
	return strings.Join(*m, ",")
}

// Set adds a new value.
func (m *MultiStringValue) Set(value string) error {
	*m = append(*m, value)
	return nil
}

// ServerConfig holds all server configuration options.
type ServerConfig struct {
	RootPath          string
	BasePath          string
	ListenPort        string
	ListenAddress     string
	TLSCert           string
	TLSKey            string
	ClientCAs         *MultiStringValue
	AcmeDomains       *MultiStringValue
	CertCache         string
	AcmeEndpoint      string
	IndexEnabled      bool
	Headers           *MultiStringValue
	HeadersFiles      *MultiStringValue
	TryFiles          *MultiStringValue
	WafCfg            *MultiStringValue
	TrustedProxies    *MultiStringValue
	InstrumentPort    string
	InstrumentAddress string
	EnableTelemetry   bool
	TraceEndpoint     string
	EnablePprof       bool
	LogLevel          string
	LogStyle          string
	PrintVersion      bool
}

// setupFlags defines and parses all command line flags.
func setupFlags() ServerConfig {
	config := ServerConfig{
		ClientCAs:      &MultiStringValue{},
		AcmeDomains:    &MultiStringValue{},
		Headers:        &MultiStringValue{},
		HeadersFiles:   &MultiStringValue{},
		TryFiles:       &MultiStringValue{},
		WafCfg:         &MultiStringValue{},
		TrustedProxies: &MultiStringValue{},
	}

	flag.StringVar(&config.RootPath, "root", "/www", "root directory for webserver")
	flag.StringVar(&config.BasePath, "base", "/", "base path for serving")
	flag.StringVar(&config.ListenPort, "port", "8080", "port to listen on")
	flag.StringVar(&config.ListenAddress, "address", "", "address to listen on")
	flag.StringVar(&config.TLSCert, "tlscert", "", "tls certificate file")
	flag.StringVar(&config.TLSKey, "tlskey", "", "tls key file")
	flag.Var(config.ClientCAs, "clientca", "client certificate authority file for mTLS")
	flag.Var(config.AcmeDomains, "acmedomain", "domain for automatic certificate retrieval")
	flag.StringVar(&config.CertCache, "certcache", "",
		"directory for certificate cache, defaults to the user cache directory")
	flag.StringVar(&config.AcmeEndpoint, "acmeendpoint", "", " acme endpoint to use")
	flag.BoolVar(&config.IndexEnabled, "index", true, "enable directory listing")
	flag.Var(config.Headers, "header", "additional HTTP header")
	flag.Var(config.HeadersFiles, "headerfile", "file containing additional HTTP headers")
	flag.Var(config.TryFiles, "tryfile", "always try to load file expression first")
	flag.Var(config.WafCfg, "wafcfg", "waf configuration file")
	flag.Var(config.TrustedProxies, "trustedproxy",
		"trusted proxy address or network, whose X-Forwarded-For header is used to log the client IP")
	flag.StringVar(&config.InstrumentPort, "iport", "8081", "port to listen on for instrumentation")
	flag.StringVar(&config.InstrumentAddress, "iaddress", "", "address to listen on for instrumentation")
	flag.BoolVar(&config.EnableTelemetry, "telemetry", true, "enable telemetry support")
	flag.StringVar(&config.TraceEndpoint, "trace-endpoint", "", "deprecated, endpoint for tracing data")
	flag.BoolVar(&config.EnablePprof, "pprof", false, "enable pprof support")
	flag.StringVar(&config.LogLevel, "log", "info", "log level, valid options are debug, info, warn and error")
	flag.StringVar(&config.LogStyle, "logstyle", "auto", "log style, valid options are auto, text and json")
	flag.BoolVar(&config.PrintVersion, "version", false, "print version and exit")

	flag.Parse()

	return config
}

// parseTrustedProxies converts the given IP addresses and networks in CIDR notation to prefixes.
// A single IP address is converted to a prefix containing only this address.
func parseTrustedProxies(proxies []string) ([]netip.Prefix, error) {
	result := make([]netip.Prefix, 0, len(proxies))

	for _, proxy := range proxies {
		if prefix, err := netip.ParsePrefix(proxy); err == nil {
			result = append(result, prefix.Masked())
			continue
		}

		addr, err := netip.ParseAddr(proxy)

		// a zone is not supported, it would hide e.g. a prefix length ("fe80::1%eth0/64")
		if err != nil || addr.Zone() != "" {
			return nil, fmt.Errorf("%w: %q", ErrInvalidTrustedProxy, proxy)
		}

		result = append(result, netip.PrefixFrom(addr, addr.BitLen()))
	}

	return result, nil
}

func checkConfigConsistency(config ServerConfig) error {
	var errs []error

	if config.RootPath == "" {
		errs = append(errs, ErrEmptyRootPath)
	}

	if !strings.HasPrefix(config.BasePath, "/") {
		errs = append(errs, ErrInvalidBasePath)
	}

	if !config.EnableTelemetry && config.TraceEndpoint != "" {
		errs = append(errs, ErrInconsistentTraceParameters)
	}

	return errors.Join(errs...)
}

func setupTelemetryEnvVars(traceEndpoint string) error {
	defaults := map[string]string{
		"OTEL_EXPORTER_OTLP_COMPRESSION": "gzip",
		"OTEL_EXPORTER_OTLP_PROTOCOL":    instrumentation.OTLPProtocolHTTP,
	}

	if len(traceEndpoint) > 0 {
		if value, isSet := os.LookupEnv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"); isSet {
			if value != traceEndpoint {
				slog.Warn("deprecated trace-endpoint parameter is set, "+
					"differs from OTEL_EXPORTER_OTLP_TRACES_ENDPOINT, and takes precedence",
					slog.String("trace-endpoint", traceEndpoint),
					slog.String("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", value))
			}
		}

		if err := os.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", traceEndpoint); err != nil {
			return fmt.Errorf("could not set OTEL_EXPORTER_OTLP_TRACES_ENDPOINT: %w", err)
		}

		slog.Warn("trace-endpoint parameter is deprecated, " +
			"please use environment variable OTEL_EXPORTER_OTLP_TRACES_ENDPOINT instead")

		defaults["OTEL_TRACES_EXPORTER"] = instrumentation.OTLPExporterOTLP
	}

	var errs []error

	for k, v := range defaults {
		if val, isSet := os.LookupEnv(k); !isSet || strings.TrimSpace(val) == "" {
			if err := os.Setenv(k, v); err != nil {
				errs = append(errs, fmt.Errorf("failed to set default environment variable %s=%s: %w",
					k, v, err))
			}
		}
	}

	return errors.Join(errs...)
}

// generateFileHandler generates the handlers to serve the files, initializing all necessary middlewares.
func generateFileHandler( //nolint:funlen // linear setup of the middleware chain
	enableTelemetry bool,
	basePath string,
	rootPath string,
	indexEnabled bool,
	additionalHeaders [][2]string,
	tryFiles []string,
	wafCfg []string,
	trustedProxies []netip.Prefix) (http.Handler, func(), error) {

	mwStack := make([]defs.Middleware, 0, 4)

	if enableTelemetry {
		mwStack = append(mwStack, otelhttp.NewMiddleware("fileserver"))
	}

	root, rootErr := os.OpenRoot(rootPath)

	if rootErr != nil {
		return nil, func() {}, fmt.Errorf("could not open root: %w", rootErr)
	}

	if len(wafCfg) > 0 {
		wafMW, wafMWErr := wafMiddleware(wafCfg, trustedProxies)

		if wafMWErr != nil {
			if err := root.Close(); err != nil {
				slog.Error("failed to close root filesystem",
					slog.String("error", err.Error()))
			}

			return nil, func() {}, fmt.Errorf("could not initialize waf middleware: %w", wafMWErr)
		}

		mwStack = append(mwStack, wafMW)
	}

	statFS, statFSOK := root.FS().(fs.StatFS)

	if !statFSOK {
		if err := root.Close(); err != nil {
			slog.Error("failed to close root filesystem",
				slog.String("error", err.Error()))
		}

		return nil, func() {}, fmt.Errorf("could not get StatFS from RootFS: %w", ErrConversion)
	}

	accessLogOptions := []func(*accesslog.Handler) error{
		accesslog.WithStandardLogs(),
		accesslog.WithFields(traceIDField{}),
	}

	if len(trustedProxies) > 0 {
		accessLogOptions = append(accessLogOptions, accesslog.WithFields(field.ClientIP(trustedProxies)))
	}

	mwStack = append(mwStack,
		// handlers that see the basePath prefix
		addHeaders(additionalHeaders),
		helper.Must(correlation.New()),
		helper.Must(accesslog.New(accessLogOptions...)),
		func(next http.Handler) http.Handler {
			return http.StripPrefix(basePath, next)
		},
		// handlers that operate on the filesystem, no basePath prefix
		addTryFiles(tryFiles, statFS),
		checkValidFilePath(),
		helper.Must(dirindex.DirIndex(statFS, indexEnabled, basePath, rootPath)))

	return midgard.StackMiddlewareHandler(
			mwStack,
			http.FileServerFS(
				root.FS(),
			),
		),
		func() {
			if err := root.Close(); err != nil {
				slog.Error("failed to close root filesystem",
					slog.String("error", err.Error()))
			}
		},
		nil
}

// setupInstrumentation configures the OpenTelemetry SDK and returns the metric handler and a cleanup function.
// Note: If the OTEL SDK provides a logger, this function will replace the global slog default logger with a
// multi-handler that fans out to both the existing default and the OTEL logger.
func setupInstrumentation(
	ctx context.Context,
	config ServerConfig) (http.Handler, func(context.Context), error) {

	// handling of deprecated trace-endpoint parameter
	if err := setupTelemetryEnvVars(config.TraceEndpoint); err != nil {
		return nil, nil, fmt.Errorf("could not setup telemetry environment variables: %w", err)
	}

	otelShutdown, metricHandler, logger, err := instrumentation.SetupOTelSDK(
		ctx,
		ServerName,
		buildInfoTag,
		slog.Default())

	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize OTEL SDK: %w", err)
	}

	if logger != nil {
		slog.SetDefault(
			slog.New(slog.NewMultiHandler(
				slog.Default().Handler(),
				logger.Handler())))
	}

	cleanup := func(ctx context.Context) {
		shutdownCtx, shutdownCancel := context.WithTimeout(ctx, ServerShutdownTimeout)
		defer shutdownCancel()

		if err := otelShutdown(shutdownCtx); err != nil {
			slog.Warn("failed to shutdown OTEL SDK", slog.String("error", err.Error()))
		}
	}

	return metricHandler, cleanup, nil
}

// run initializes all necessary parts and starts the server.
// It returns the desired process exit code.
func run(signalShutdown context.Context) int { //nolint:funlen // linear startup sequence
	_ = geany.PrintLogo(logoTmpl, map[string]string{"Tag": buildInfoTag, "ExeTime": utils.ExecutableTime()})

	// Parse command line flags
	config := setupFlags()

	if config.PrintVersion {
		// we already printed the logo that contains all the necessary information
		return 0
	}

	if err := checkConfigConsistency(config); err != nil {
		slog.Error("invalid configuration", slog.String("error", err.Error()))
		return 1
	}

	trustedProxies, trustedProxiesErr := parseTrustedProxies(*config.TrustedProxies)

	if trustedProxiesErr != nil {
		slog.Error("invalid configuration", slog.String("error", trustedProxiesErr.Error()))
		return 1
	}

	if err := setupLogging(config.LogLevel, config.LogStyle); err != nil {
		slog.Error("error setting up logging", slog.String("error", err.Error()))
		return 1
	}

	slog.Info("logging", slog.String("level", config.LogLevel))

	slog.Info("using root directory", slog.String("root", config.RootPath))

	if _, statErr := os.Stat(config.RootPath); statErr != nil {
		slog.Error("could not get info of root path",
			slog.String("path", config.RootPath),
			slog.String("error", statErr.Error()))

		return 1
	}

	slog.Info("using base path", slog.String("path", config.BasePath))

	var metricHandler http.Handler

	if config.EnableTelemetry {
		metricHandlerLocal, cleanup, err := setupInstrumentation(signalShutdown, config)

		if err != nil {
			slog.Error("failed to initialize telemetry", slog.String("error", err.Error()))
			return 1
		}

		metricHandler = metricHandlerLocal

		defer cleanup(context.WithoutCancel(signalShutdown))

		slog.Info("telemetry initialized")
	} else {
		slog.Info("telemetry disabled")
	}

	slog.Info("registering handlers for FileServer")

	if len(*config.AcmeDomains) > 0 {
		certCache, certCacheErr := prepareCertCache(config.CertCache, config.RootPath)

		if certCacheErr != nil {
			slog.Error("invalid certificate cache", slog.String("error", certCacheErr.Error()))
			return 1
		}

		config.CertCache = certCache
	}

	tlsConfig, tlsConfigErr := generateTLSConfig(
		config.TLSCert,
		config.TLSKey,
		*config.AcmeDomains,
		config.CertCache,
		config.AcmeEndpoint,
		*config.ClientCAs)

	if tlsConfigErr != nil {
		slog.Error("invalid TLS configuration", slog.String("error", tlsConfigErr.Error()))
		return 1
	}

	server := http.Server{
		Addr:              net.JoinHostPort(config.ListenAddress, config.ListenPort),
		ReadHeaderTimeout: ReadTimeout,
		ReadTimeout:       ReadTimeout,
		IdleTimeout:       IdleTimeout,
		TLSConfig:         tlsConfig,
	}

	defer func() { _ = server.Close() }()

	paramHeaders, paramHeadersErr := headerParamToHeaders(*config.Headers)

	if paramHeadersErr != nil {
		slog.Error("invalid header parameter", slog.String("error", paramHeadersErr.Error()))
		return 1
	}

	fileHeaders, fileHeadersErr := headerFilesToHeaders(*config.HeadersFiles)

	if fileHeadersErr != nil {
		slog.Error("could not process headers file",
			slog.Any("files", *config.HeadersFiles),
			slog.String("error", fileHeadersErr.Error()))

		return 1
	}

	handler, handlerCleanup, handlerErr := generateFileHandler(
		config.EnableTelemetry,
		config.BasePath,
		config.RootPath,
		config.IndexEnabled,
		append(paramHeaders, fileHeaders...),
		*config.TryFiles,
		*config.WafCfg,
		trustedProxies)

	if handlerErr != nil {
		slog.Error("could not generate file handlers", slog.String("error", handlerErr.Error()))
		return 1
	}

	defer handlerCleanup()

	if !strings.HasSuffix(config.BasePath, "/") {
		slog.Warn("base path does not end with a slash, just serving the exact file",
			slog.String("path", config.BasePath))
	}

	// remove all implicitly registered handlers
	serverMux := http.NewServeMux()
	serverMux.Handle("GET "+config.BasePath, handler)
	server.Handler = serverMux

	monitoringServer, monitoringServerErr := instrumentation.Server(
		config.InstrumentAddress,
		config.InstrumentPort,
		metricHandler,
		config.EnablePprof,
		slog.Default())

	if monitoringServerErr != nil {
		slog.Error("failed to initialize monitoring server", slog.String("error", monitoringServerErr.Error()))
		return 1
	}

	serviceOptions := []service.Option{
		service.WithLogger(slog.Default()),
		service.WithShutdownTimeout(ServerShutdownTimeout),
		service.WithServer(&server, ServerName),
	}

	if monitoringServer != nil {
		serviceOptions = append(serviceOptions, service.WithServer(monitoringServer, "instrumentation"))
	}

	services, servicesErr := service.NewGroup(serviceOptions...)

	if servicesErr != nil {
		slog.Error("failed to initialize service group", slog.String("error", servicesErr.Error()))
		return 1
	}

	if serveErr := services.StartAll(signalShutdown); serveErr != nil {
		slog.Error("failed to start server", slog.String("error", serveErr.Error()))
		return 1
	}

	slog.Info("started server",
		slog.String("address", server.Addr),
		slog.Duration("t_init", time.Since(startTime)))

	services.WaitAllServersShutdown()

	return 0
}

// main only wires signals and exits with the run() result.
func main() {
	signalShutdown, signalShutdownFunc := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer signalShutdownFunc()

	go func() {
		<-signalShutdown.Done()
		slog.Info("received shutdown signal, shutting down")
	}()

	exitFunc(run(signalShutdown))
}
