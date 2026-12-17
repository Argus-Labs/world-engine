package telemetry

import (
	"math"
	"os"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tracesExporterTarget follows the OTel env spec for precedence and URL schemes, except that a bare
// host:port defaults to plaintext so the stock jaeger:4317 collector keeps working.
func TestTracesExporterTarget(t *testing.T) {
	tests := []struct {
		name string
		cfg  envConfig
		want exporterTarget
	}{
		{
			name: "default bare endpoint is plaintext",
			cfg:  envConfig{Endpoint: "jaeger:4317"},
			want: exporterTarget{Endpoint: "jaeger:4317", Insecure: true},
		},
		{
			name: "traces endpoint wins over generic endpoint",
			cfg:  envConfig{Endpoint: "generic:4317", TracesEndpoint: "traces:4317"},
			want: exporterTarget{Endpoint: "traces:4317", Insecure: true},
		},
		{
			name: "https URL is secure",
			cfg:  envConfig{Endpoint: "https://otel.example.com:4317"},
			want: exporterTarget{Endpoint: "https://otel.example.com:4317", Insecure: false},
		},
		{
			name: "http URL is plaintext",
			cfg:  envConfig{Endpoint: "http://otel.example.com:4317"},
			want: exporterTarget{Endpoint: "http://otel.example.com:4317", Insecure: true},
		},
		{
			name: "https traces URL wins over generic bare endpoint",
			cfg:  envConfig{Endpoint: "jaeger:4317", TracesEndpoint: "https://otel.example.com/v1/traces"},
			want: exporterTarget{Endpoint: "https://otel.example.com/v1/traces", Insecure: false},
		},
		{
			name: "URL scheme ignores insecure flags",
			cfg:  envConfig{Endpoint: "https://otel.example.com:4317", Insecure: new(true), TracesInsecure: new(true)},
			want: exporterTarget{Endpoint: "https://otel.example.com:4317", Insecure: false},
		},
		{
			name: "insecure=false on bare endpoint selects TLS",
			cfg:  envConfig{Endpoint: "otel.example.com:4317", Insecure: new(false)},
			want: exporterTarget{Endpoint: "otel.example.com:4317", Insecure: false},
		},
		{
			name: "insecure=true on bare endpoint selects plaintext",
			cfg:  envConfig{Endpoint: "otel.example.com:4317", Insecure: new(true)},
			want: exporterTarget{Endpoint: "otel.example.com:4317", Insecure: true},
		},
		{
			name: "traces insecure=false wins over insecure=true",
			cfg:  envConfig{Endpoint: "otel.example.com:4317", Insecure: new(true), TracesInsecure: new(false)},
			want: exporterTarget{Endpoint: "otel.example.com:4317", Insecure: false},
		},
		{
			name: "traces insecure=true wins over insecure=false",
			cfg:  envConfig{Endpoint: "otel.example.com:4317", Insecure: new(false), TracesInsecure: new(true)},
			want: exporterTarget{Endpoint: "otel.example.com:4317", Insecure: true},
		},
		{
			name: "empty endpoint stays empty",
			cfg:  envConfig{Endpoint: ""},
			want: exporterTarget{Endpoint: "", Insecure: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.cfg.tracesExporterTarget())
		})
	}
}

// metricsExporterTarget shares the transport rules but never falls back to the generic endpoint,
// which the shard operator points at a traces-only collector.
func TestMetricsExporterTarget(t *testing.T) {
	tests := []struct {
		name string
		cfg  envConfig
		want exporterTarget
	}{
		{
			name: "generic endpoint does not enable metrics",
			cfg:  envConfig{Endpoint: "operator:4317", TracesEndpoint: "traces:4317"},
			want: exporterTarget{Endpoint: "", Insecure: true},
		},
		{
			name: "bare metrics endpoint is plaintext",
			cfg:  envConfig{Endpoint: "operator:4317", MetricsEndpoint: "collector:4317"},
			want: exporterTarget{Endpoint: "collector:4317", Insecure: true},
		},
		{
			name: "https metrics URL is secure",
			cfg:  envConfig{MetricsEndpoint: "https://otel.example.com:4317", MetricsInsecure: new(true)},
			want: exporterTarget{Endpoint: "https://otel.example.com:4317", Insecure: false},
		},
		{
			name: "generic insecure=false selects TLS",
			cfg:  envConfig{MetricsEndpoint: "otel.example.com:4317", Insecure: new(false)},
			want: exporterTarget{Endpoint: "otel.example.com:4317", Insecure: false},
		},
		{
			name: "metrics insecure wins over generic insecure",
			cfg:  envConfig{MetricsEndpoint: "otel.example.com:4317", Insecure: new(false), MetricsInsecure: new(true)},
			want: exporterTarget{Endpoint: "otel.example.com:4317", Insecure: true},
		},
		{
			name: "traces insecure does not apply to metrics",
			cfg:  envConfig{MetricsEndpoint: "otel.example.com:4317", TracesInsecure: new(false)},
			want: exporterTarget{Endpoint: "otel.example.com:4317", Insecure: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.cfg.metricsExporterTarget())
		})
	}
}

// The same rules hold end to end through the environment variables and into resolvedConfig.
func TestResolveConfig_ExporterTargetFromEnv(t *testing.T) {
	tests := []struct {
		name         string
		env          map[string]string
		wantEndpoint string
		wantInsecure bool
	}{
		{
			name:         "unset endpoints disable trace export",
			env:          map[string]string{},
			wantEndpoint: "",
			wantInsecure: true,
		},
		{
			name:         "an explicitly empty endpoint disables tracing",
			env:          map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": ""},
			wantEndpoint: "",
			wantInsecure: true,
		},
		{
			name:         "only the signal-specific endpoint is set",
			env:          map[string]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "traces:4317"},
			wantEndpoint: "traces:4317",
			wantInsecure: true,
		},
		{
			name: "traces endpoint wins over generic endpoint",
			env: map[string]string{
				"OTEL_EXPORTER_OTLP_ENDPOINT":        "generic:4317",
				"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "traces:4317",
			},
			wantEndpoint: "traces:4317",
			wantInsecure: true,
		},
		{
			name:         "https URL is secure",
			env:          map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otel.example.com:4317"},
			wantEndpoint: "https://otel.example.com:4317",
			wantInsecure: false,
		},
		{
			name: "insecure=false on bare endpoint selects TLS",
			env: map[string]string{
				"OTEL_EXPORTER_OTLP_ENDPOINT": "otel.example.com:4317",
				"OTEL_EXPORTER_OTLP_INSECURE": "false",
			},
			wantEndpoint: "otel.example.com:4317",
			wantInsecure: false,
		},
		{
			name: "traces insecure wins over generic insecure",
			env: map[string]string{
				"OTEL_EXPORTER_OTLP_ENDPOINT":        "otel.example.com:4317",
				"OTEL_EXPORTER_OTLP_INSECURE":        "false",
				"OTEL_EXPORTER_OTLP_TRACES_INSECURE": "true",
			},
			wantEndpoint: "otel.example.com:4317",
			wantInsecure: true,
		},
		{
			name: "empty insecure value keeps the plaintext default",
			env: map[string]string{
				"OTEL_EXPORTER_OTLP_ENDPOINT": "otel.example.com:4317",
				"OTEL_EXPORTER_OTLP_INSECURE": "",
			},
			wantEndpoint: "otel.example.com:4317",
			wantInsecure: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, key := range []string{
				"OTEL_EXPORTER_OTLP_ENDPOINT",
				"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
				"OTEL_EXPORTER_OTLP_INSECURE",
				"OTEL_EXPORTER_OTLP_TRACES_INSECURE",
			} {
				t.Setenv(key, "")

				if _, ok := tt.env[key]; !ok {
					// t.Setenv registered the restore; clear the variable so the default applies.
					require.NoError(t, os.Unsetenv(key))
				}
			}

			for key, value := range tt.env {
				t.Setenv(key, value)
			}

			envCfg, err := loadEnvConfig()
			require.NoError(t, err)

			resolved, err := resolveConfig(envCfg, Options{ServiceName: "test"})
			require.NoError(t, err)

			require.Equal(t, tt.wantEndpoint, resolved.traces.Endpoint)
			require.Equal(t, tt.wantInsecure, resolved.traces.Insecure)
		})
	}
}

// A URL endpoint that the exporter would silently replace with its built-in default is rejected up front.
func TestResolveConfig_RejectsInvalidURLEndpoints(t *testing.T) {
	tests := []struct {
		name    string
		envKey  string
		value   string
		wantErr string
	}{
		{
			name:    "traces URL without host",
			envKey:  "OTEL_EXPORTER_OTLP_ENDPOINT",
			value:   "https://",
			wantErr: `invalid OTLP endpoint URL "https://": missing host`,
		},
		{
			name:    "metrics URL without host",
			envKey:  "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
			value:   "https://",
			wantErr: `invalid OTLP endpoint URL "https://": missing host`,
		},
		{
			name:    "traces URL with non-http scheme",
			envKey:  "OTEL_EXPORTER_OTLP_ENDPOINT",
			value:   "grpc://collector:4317",
			wantErr: `unsupported scheme "grpc"`,
		},
		{
			name:    "metrics URL with non-http scheme",
			envKey:  "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
			value:   "ftp://collector:4317",
			wantErr: `unsupported scheme "ftp"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(tt.envKey, tt.value)

			envCfg, err := loadEnvConfig()
			require.NoError(t, err)

			_, err = resolveConfig(envCfg, Options{ServiceName: "test"})
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestResolveConfig_OptionsMergeAndValidation(t *testing.T) {
	baseEnv := envConfig{
		Endpoint:          "collector:4317",
		TraceSampleRate:   1.0,
		LogLevel:          "info",
		LogFormat:         "json",
		SentryDsn:         "https://key@sentry.example.com/1",
		SentryEnvironment: "PROD",
	}

	t.Run("caller options override env defaults including zero sample rate", func(t *testing.T) {
		tags := map[string]string{"shard": "s1"}

		resolved, err := resolveConfig(baseEnv, Options{
			ServiceName:     "world",
			LogLevel:        "DEBUG",
			LogFormat:       LogFormatPretty,
			TraceSampleRate: new(0.0),
			SentryTags:      tags,
		})
		require.NoError(t, err)

		assert.Equal(t, "world", resolved.serviceName)
		assert.Equal(t, zerolog.DebugLevel, resolved.logLevel)
		assert.Equal(t, LogFormatPretty, resolved.logFormat)
		assert.InDelta(t, 0.0, resolved.traceSampleRate, 0)
		assert.Equal(t, baseEnv.SentryDsn, resolved.sentry.dsn)
		assert.Equal(t, baseEnv.SentryEnvironment, resolved.sentry.environment)
		assert.Equal(t, tags, resolved.sentry.tags)
	})

	t.Run("accepts documented log levels", func(t *testing.T) {
		for _, tc := range []struct {
			raw  string
			want zerolog.Level
		}{
			{"trace", zerolog.TraceLevel},
			{"debug", zerolog.DebugLevel},
			{"info", zerolog.InfoLevel},
			{"warn", zerolog.WarnLevel},
			{"error", zerolog.ErrorLevel},
		} {
			resolved, err := resolveConfig(baseEnv, Options{ServiceName: "world", LogLevel: tc.raw})
			require.NoError(t, err, tc.raw)
			assert.Equal(t, tc.want, resolved.logLevel, tc.raw)
		}
	})

	t.Run("rejects empty service name", func(t *testing.T) {
		_, err := resolveConfig(baseEnv, Options{})
		require.ErrorContains(t, err, "service name cannot be empty")
	})

	t.Run("rejects empty or invalid log level", func(t *testing.T) {
		for _, bad := range []string{"", "loud", "fatal", "panic", "disabled"} {
			envCopy := baseEnv
			envCopy.LogLevel = bad
			_, err := resolveConfig(envCopy, Options{ServiceName: "world"})
			require.ErrorContains(t, err, "invalid log level", bad)
		}
	})

	t.Run("rejects invalid env log format", func(t *testing.T) {
		badEnv := baseEnv
		badEnv.LogFormat = "xml"
		_, err := resolveConfig(badEnv, Options{ServiceName: "world"})
		require.ErrorContains(t, err, "invalid log format")
	})

	t.Run("rejects invalid option log format", func(t *testing.T) {
		_, err := resolveConfig(baseEnv, Options{
			ServiceName: "world",
			LogFormat:   LogFormat(99),
		})
		require.ErrorContains(t, err, "invalid log format")
	})

	t.Run("rejects out of range sample rate", func(t *testing.T) {
		for _, rate := range []float64{-0.1, 1.5, math.NaN()} {
			_, err := resolveConfig(baseEnv, Options{
				ServiceName:     "world",
				TraceSampleRate: new(rate),
			})
			require.ErrorContains(t, err, "trace sample rate")
		}
	})
}
