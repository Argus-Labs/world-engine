package playerauth_test

import (
	"testing"

	"github.com/argus-labs/world-engine/internal/playerauth"
	"github.com/stretchr/testify/require"
)

func TestBaseURL(t *testing.T) {
	t.Parallel()

	valid := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "https root",
			raw:  "https://auth.example.com",
			want: "https://auth.example.com",
		},
		{
			name: "http localhost with port",
			raw:  "http://127.0.0.1:8080",
			want: "http://127.0.0.1:8080",
		},
		{
			name: "strips trailing slashes",
			raw:  "https://auth.example.com/v1///",
			want: "https://auth.example.com/v1",
		},
		{
			name: "ipv6 host with port",
			raw:  "http://[::1]:8443/prefix/",
			want: "http://[::1]:8443/prefix",
		},
		{
			name: "max valid port",
			raw:  "https://auth.example.com:65535",
			want: "https://auth.example.com:65535",
		},
	}

	for _, tt := range valid {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := playerauth.BaseURL(tt.raw)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}

	invalid := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "empty",
			raw:     "",
			wantErr: "http or https URL",
		},
		{
			name:    "non-http scheme",
			raw:     "ftp://auth.example.com",
			wantErr: "http or https URL",
		},
		{
			name:    "missing host",
			raw:     "https://",
			wantErr: "http or https URL",
		},
		{
			name:    "embedded userinfo",
			raw:     "https://user:pass@auth.example.com",
			wantErr: "embedded credentials",
		},
		{
			name:    "embedded username only",
			raw:     "https://token@auth.example.com",
			wantErr: "embedded credentials",
		},
		{
			name:    "query string",
			raw:     "https://auth.example.com?foo=bar",
			wantErr: "query or fragment",
		},
		{
			name:    "empty query delimiter",
			raw:     "https://auth.example.com?",
			wantErr: "query or fragment",
		},
		{
			name:    "fragment",
			raw:     "https://auth.example.com#section",
			wantErr: "query or fragment",
		},
		{
			name:    "empty fragment delimiter",
			raw:     "https://auth.example.com#",
			wantErr: "query or fragment",
		},
		{
			name:    "space in path",
			raw:     "https://auth.example.com/a b",
			wantErr: "whitespace",
		},
		{
			name:    "leading whitespace",
			raw:     " https://auth.example.com",
			wantErr: "whitespace",
		},
		{
			name:    "newline in URL",
			raw:     "https://auth.example.com\n",
			wantErr: "whitespace",
		},
		{
			name:    "port zero",
			raw:     "https://auth.example.com:0",
			wantErr: "valid port number",
		},
		{
			name:    "port above 65535",
			raw:     "https://auth.example.com:99999",
			wantErr: "valid port number",
		},
		{
			name:    "non-numeric port",
			raw:     "https://auth.example.com:abc",
			wantErr: "http or https URL",
		},
	}

	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := playerauth.BaseURL(tt.raw)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
