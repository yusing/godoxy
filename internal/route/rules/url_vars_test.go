package rules

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestURLVars(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantPath   string
		wantURI    string
		wantHost   string
		wantScheme string
	}{
		{
			name:       "absolute URL with encoded path query and fragment",
			input:      "http://origin.example:8080/a%2Fb/c?x=1&y=2#frag",
			wantPath:   "/a%2Fb/c",
			wantURI:    "/a%2Fb/c?x=1&y=2",
			wantHost:   "origin.example:8080",
			wantScheme: "http",
		},
		{
			name:     "relative path",
			input:    "/dir/",
			wantPath: "/dir/",
			wantURI:  "/dir/",
		},
		{
			name:       "absolute URL without path",
			input:      "https://h:8443",
			wantPath:   "/",
			wantURI:    "/",
			wantHost:   "h:8443",
			wantScheme: "https",
		},
		{
			name:       "absolute URL without path or port",
			input:      "http://h",
			wantPath:   "/",
			wantURI:    "/",
			wantHost:   "h",
			wantScheme: "http",
		},
		{
			name:       "protocol relative URL without path",
			input:      "//origin.example",
			wantPath:   "/",
			wantURI:    "/",
			wantHost:   "origin.example",
			wantScheme: "",
		},
		{
			name:  "invalid URL",
			input: "://bad",
		},
		{
			name:  "empty",
			input: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.wantPath, URLPath(tc.input), "URLPath")
			require.Equal(t, tc.wantURI, URLRequestURI(tc.input), "URLRequestURI")
			require.Equal(t, tc.wantHost, URLHost(tc.input), "URLHost")
			require.Equal(t, tc.wantScheme, URLScheme(tc.input), "URLScheme")
		})
	}
}

func TestURLVarsRegistered(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{VarURLPath, "url_path"},
		{VarURLRequestURI, "url_request_uri"},
		{VarURLHost, "url_host"},
		{VarURLScheme, "url_scheme"},
	}

	for _, tc := range tests {
		t.Run(tc.want, func(t *testing.T) {
			require.Equal(t, tc.want, tc.name)
			getter, ok := dynamicVarSubsMap[tc.name]
			require.True(t, ok, "variable %q is not registered", tc.name)
			require.Equal(t, PhaseNone, getter.phase)

			got, err := getter.get([]string{"https://h:8443/a%2Fb?x=1#f"}, nil, nil)
			require.NoError(t, err)
			require.NotEmpty(t, got)

			_, err = getter.get(nil, nil, nil)
			require.ErrorIs(t, err, ErrExpectOneArg)

			_, err = getter.get([]string{"a", "b"}, nil, nil)
			require.ErrorIs(t, err, ErrExpectOneArg)
		})
	}
}
