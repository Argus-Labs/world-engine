package telemetry

import (
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/caarlos0/env/v11"
	"github.com/rotisserie/eris"
	"github.com/rs/zerolog"
)

// Options configures a [Telemetry] instance. Deployment settings (OTLP endpoints, Sentry DSN and
// environment, PostHog API key, and defaults for logging and trace sampling) are loaded from
// environment variables; non-zero fields here override those defaults where applicable.
type Options struct {
	ServiceName           string            // Name of the service for telemetry (required)
	LogOutput             io.Writer         // Defaults to stdout
	LogLevel              string            // Overrides LOG_LEVEL when non-empty
	LogFormat             LogFormat         // Overrides LOG_FORMAT when non-zero
	TraceSampleRate       *float64          // Overrides OTEL_TRACE_SAMPLE_RATE when non-nil
	SentryTags            map[string]string // Default tags attached to Sentry events
	PosthogDistinctID     string            // Distinct ID for PostHog events (required when POSTHOG_API_KEY is set)
	PosthogBaseProperties map[string]any    // Base properties merged into every PostHog event
}

type envConfig struct {
	// Endpoint is the OTLP gRPC collector endpoint, either a bare host:port or a URL with a scheme.
	// The default targets the groundcover sensor inside a Kubernetes cluster. A bare host:port is
	// sent in plaintext unless OTEL_EXPORTER_OTLP_INSECURE says otherwise; an https:// URL enables
	// TLS with the host's root CAs, which is what groundcover's BYOC ingestion endpoint needs.
	// Auth headers such as groundcover's ingestion key come from the standard
	// OTEL_EXPORTER_OTLP_HEADERS variable (for example "apikey=<ingestion-key>"). Setting the
	// variable to an empty string disables tracing; the default is applied in loadEnvConfig because
	// the env parser would otherwise substitute it for an explicitly empty value.
	Endpoint string `env:"OTEL_EXPORTER_OTLP_ENDPOINT"`

	// TracesEndpoint is the signal-specific OTLP endpoint; when set it takes precedence over Endpoint.
	TracesEndpoint string `env:"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"`

	// Insecure selects plaintext gRPC for a bare host:port endpoint. Ignored for URL endpoints,
	// where the scheme decides. Unset keeps the plaintext default.
	Insecure *bool `env:"OTEL_EXPORTER_OTLP_INSECURE"`

	// TracesInsecure is the signal-specific form of Insecure; when set it takes precedence.
	TracesInsecure *bool `env:"OTEL_EXPORTER_OTLP_TRACES_INSECURE"`

	// MetricsEndpoint is the OTLP gRPC endpoint for metrics, in the same forms as Endpoint. Metrics
	// are exported only when it is set. Unlike traces they never fall back to Endpoint: the cardinal
	// operator points Endpoint at a collector that accepts traces only, so falling back would fail
	// every export from operator-managed shards.
	MetricsEndpoint string `env:"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"`

	// MetricsInsecure is the metrics form of TracesInsecure; when set it takes precedence over Insecure.
	MetricsInsecure *bool `env:"OTEL_EXPORTER_OTLP_METRICS_INSECURE"`

	// TraceSampleRate is the sampling rate for traces (0.0 to 1.0).
	TraceSampleRate float64 `env:"OTEL_TRACE_SAMPLE_RATE" envDefault:"1.0"`

	// LogLevel is the log level ("debug", "info", "warn", "error").
	LogLevel string `env:"LOG_LEVEL" envDefault:"info"`

	// LogFormat is the log format ("json", "pretty").
	LogFormat string `env:"LOG_FORMAT" envDefault:"json"`

	// SentryDsn is the Sentry DSN.
	SentryDsn string `env:"SENTRY_DSN"`

	// SentryEnvironment indicates the deployment environment (e.g. DEV/PROD).
	SentryEnvironment string `env:"SENTRY_ENVIRONMENT"`

	// PosthogAPIKey is the PostHog API key.
	PosthogAPIKey string `env:"POSTHOG_API_KEY"`
}

const defaultEndpoint = "groundcover-sensor.groundcover.svc.cluster.local:4317"

func loadEnvConfig() (envConfig, error) {
	var cfg envConfig
	if err := env.Parse(&cfg); err != nil {
		return envConfig{}, eris.Wrap(err, "failed to parse telemetry config")
	}

	if _, set := os.LookupEnv("OTEL_EXPORTER_OTLP_ENDPOINT"); !set {
		cfg.Endpoint = defaultEndpoint
	}

	return cfg, nil
}

// resolvedConfig is the single validated configuration derived from envConfig and caller Options.
type resolvedConfig struct {
	serviceName     string
	traces          exporterTarget
	metrics         exporterTarget
	traceSampleRate float64
	logOutput       io.Writer
	logLevel        zerolog.Level
	logFormat       LogFormat
	sentry          sentryOptions
	posthog         posthogOptions
}

func resolveConfig(envCfg envConfig, opts Options) (resolvedConfig, error) {
	if opts.ServiceName == "" {
		return resolvedConfig{}, eris.New("service name cannot be empty")
	}

	logLevelStr := envCfg.LogLevel
	if opts.LogLevel != "" {
		logLevelStr = opts.LogLevel
	}

	logLevel, err := zerolog.ParseLevel(strings.ToLower(logLevelStr))
	if err != nil {
		return resolvedConfig{}, eris.Errorf(
			"invalid log level: %s (must be 'debug', 'info', 'warn', or 'error')",
			logLevelStr,
		)
	}

	var logFormat LogFormat

	if opts.LogFormat != LogFormatUndefined {
		if opts.LogFormat != LogFormatJSON && opts.LogFormat != LogFormatPretty {
			return resolvedConfig{}, eris.Errorf("invalid log format: %d (must be 'json' or 'pretty')", opts.LogFormat)
		}

		logFormat = opts.LogFormat
	} else {
		logFormat = ParseLogFormat(envCfg.LogFormat)
		if logFormat == LogFormatUndefined {
			return resolvedConfig{}, eris.Errorf(
				"invalid log format: %s (must be 'json' or 'pretty')",
				envCfg.LogFormat,
			)
		}
	}

	sampleRate := envCfg.TraceSampleRate
	if opts.TraceSampleRate != nil {
		sampleRate = *opts.TraceSampleRate
	}

	traces := envCfg.tracesExporterTarget()
	if traces.Endpoint != "" {
		if !(sampleRate >= 0.0 && sampleRate <= 1.0) {
			return resolvedConfig{}, eris.New("trace sample rate must be between 0.0 and 1.0")
		}

		if err := traces.validate(); err != nil {
			return resolvedConfig{}, err
		}
	}

	metrics := envCfg.metricsExporterTarget()
	if err := metrics.validate(); err != nil {
		return resolvedConfig{}, err
	}

	if envCfg.PosthogAPIKey != "" && opts.PosthogDistinctID == "" {
		return resolvedConfig{}, eris.New("posthog distinctID is required")
	}

	return resolvedConfig{
		serviceName:     opts.ServiceName,
		traces:          traces,
		metrics:         metrics,
		traceSampleRate: sampleRate,
		logOutput:       opts.LogOutput,
		logLevel:        logLevel,
		logFormat:       logFormat,
		sentry: sentryOptions{
			dsn:         envCfg.SentryDsn,
			environment: envCfg.SentryEnvironment,
			tags:        opts.SentryTags,
		},
		posthog: posthogOptions{
			apiKey:         envCfg.PosthogAPIKey,
			distinctID:     opts.PosthogDistinctID,
			baseProperties: opts.PosthogBaseProperties,
		},
	}, nil
}

// exporterTarget is the resolved destination of one OTLP exporter.
type exporterTarget struct {
	// Endpoint is either a bare host:port or a URL with a scheme.
	Endpoint string
	// Insecure reports whether the exporter dials plaintext gRPC.
	Insecure bool
}

// isURL reports whether the endpoint carries a scheme, in which case the scheme decides transport security.
func (t exporterTarget) isURL() bool {
	return strings.Contains(t.Endpoint, "://")
}

// validate rejects URL endpoints that the exporter would silently replace with its built-in default.
func (t exporterTarget) validate() error {
	if !t.isURL() {
		return nil
	}

	u, err := url.Parse(t.Endpoint)
	if err != nil {
		return eris.Wrapf(err, "invalid OTLP endpoint URL %q", t.Endpoint)
	}

	if u.Host == "" {
		return eris.Errorf("invalid OTLP endpoint URL %q: missing host", t.Endpoint)
	}

	return nil
}

// tracesExporterTarget resolves the endpoint and transport security for the trace exporter following the
// OTel SDK environment variable spec, with one deliberate deviation: a bare host:port defaults to plaintext
// (the spec defaults to TLS) because the default endpoint and in-cluster collectors speak plaintext gRPC.
//
//   - OTEL_EXPORTER_OTLP_TRACES_ENDPOINT wins over OTEL_EXPORTER_OTLP_ENDPOINT.
//   - A URL endpoint is secure iff its scheme is https; the insecure flags are ignored.
//   - A bare host:port honors OTEL_EXPORTER_OTLP_TRACES_INSECURE, then OTEL_EXPORTER_OTLP_INSECURE.
func (cfg *envConfig) tracesExporterTarget() exporterTarget {
	endpoint := cfg.Endpoint
	if cfg.TracesEndpoint != "" {
		endpoint = cfg.TracesEndpoint
	}

	return resolveExporterTarget(endpoint, cfg.Insecure, cfg.TracesInsecure)
}

// metricsExporterTarget resolves the metric exporter's destination like tracesExporterTarget, except
// that the endpoint is OTEL_EXPORTER_OTLP_METRICS_ENDPOINT alone (see MetricsEndpoint). An empty
// endpoint disables metrics.
func (cfg *envConfig) metricsExporterTarget() exporterTarget {
	return resolveExporterTarget(cfg.MetricsEndpoint, cfg.Insecure, cfg.MetricsInsecure)
}

// resolveExporterTarget applies the transport security rules shared by every signal: a URL's scheme
// decides, otherwise the signal's insecure flag wins over the generic one, defaulting to plaintext.
func resolveExporterTarget(endpoint string, insecure, signalInsecure *bool) exporterTarget {
	target := exporterTarget{Endpoint: endpoint, Insecure: true}
	if target.isURL() {
		target.Insecure = !strings.HasPrefix(strings.ToLower(target.Endpoint), "https://")
		return target
	}

	if insecure != nil {
		target.Insecure = *insecure
	}

	if signalInsecure != nil {
		target.Insecure = *signalInsecure
	}

	return target
}

// LogFormat represents the log output format.
type LogFormat uint8

const (
	LogFormatUndefined LogFormat = iota // Used as the zero value
	LogFormatJSON                       // Outputs structured JSON logs
	LogFormatPretty                     // Outputs human-readable console logs
)

const (
	jsonFormatString      = "json"
	prettyFormatString    = "pretty"
	undefinedFormatString = "undefined"
)

func (f LogFormat) String() string {
	switch f {
	case LogFormatUndefined:
		return undefinedFormatString
	case LogFormatJSON:
		return jsonFormatString
	case LogFormatPretty:
		return prettyFormatString
	default:
		return undefinedFormatString
	}
}

// ParseLogFormat converts a string to LogFormat enum.
func ParseLogFormat(s string) LogFormat {
	switch strings.ToLower(s) {
	case jsonFormatString:
		return LogFormatJSON
	case prettyFormatString:
		return LogFormatPretty
	default:
		return LogFormatUndefined
	}
}
