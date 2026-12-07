package rules_test

import (
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/yusing/godoxy/internal/net/hostaddr"
	nettypes "github.com/yusing/godoxy/internal/net/types"
	"github.com/yusing/godoxy/internal/route"
	"github.com/yusing/godoxy/internal/route/routes"
	. "github.com/yusing/godoxy/internal/route/rules"
	"github.com/yusing/godoxy/internal/routeimpl"
	httputils "github.com/yusing/goutils/http"
	expect "github.com/yusing/goutils/testing"
	"golang.org/x/crypto/bcrypt"
)

type testCorrectness struct {
	name    string
	checker string
	input   *http.Request
	want    bool
}

func genCorrectnessTestCases(field string, genRequest func(k, v string) *http.Request) []testCorrectness {
	return []testCorrectness{
		{
			name:    field + "_match",
			checker: field + " foo bar",
			input:   genRequest("foo", "bar"),
			want:    true,
		},
		{
			name:    field + "_no_match",
			checker: field + " foo baz",
			input:   genRequest("foo", "bar"),
			want:    false,
		},
		{
			name:    field + "_exists",
			checker: field + " foo",
			input:   genRequest("foo", "abcd"),
			want:    true,
		},
		{
			name:    field + "_not_exists",
			checker: field + " foo",
			input:   genRequest("bar", "abcd"),
			want:    false,
		},
		{
			name:    field + "_negated_match",
			checker: "!" + field + " foo",
			input:   genRequest("foo", "bar"),
			want:    false,
		},
		{
			name:    field + "_negated_no_match",
			checker: "!" + field + " foo",
			input:   genRequest("bar", "foo"),
			want:    true,
		},
	}
}

func TestOnCorrectness(t *testing.T) {
	tests := []testCorrectness{
		{
			name:    "proto_match_http",
			checker: "proto http",
			input:   &http.Request{TLS: nil},
			want:    true,
		},
		{
			name:    "proto_match_https",
			checker: "proto https",
			input:   &http.Request{TLS: &tls.ConnectionState{}},
			want:    true,
		},
		{
			name:    "proto_match_h3",
			checker: "proto h3",
			input:   &http.Request{TLS: &tls.ConnectionState{}, ProtoMajor: 3},
			want:    true,
		},
		{
			name:    "proto_no_match_h3",
			checker: "proto h3",
			input:   &http.Request{TLS: &tls.ConnectionState{}, ProtoMajor: 2},
			want:    false,
		},
		{
			name:    "method_match",
			checker: "method GET",
			input:   &http.Request{Method: http.MethodGet},
			want:    true,
		},
		{
			name:    "method_no_match",
			checker: "method GET",
			input:   &http.Request{Method: http.MethodPost},
			want:    false,
		},
		{
			name:    "method_negated_match",
			checker: "!method GET",
			input:   &http.Request{Method: http.MethodGet},
			want:    false,
		},
		{
			name:    "method_negated_no_match",
			checker: "!method GET",
			input:   &http.Request{Method: http.MethodPost},
			want:    true,
		},
		{
			name:    "host_match",
			checker: "host example.com",
			input: &http.Request{
				Host: "example.com",
			},
			want: true,
		},
		{
			name:    "host_no_match",
			checker: "host example.com",
			input: &http.Request{
				Host: "example.org",
			},
			want: false,
		},
		{
			name:    "host_negated_match",
			checker: "!host example.com",
			input: &http.Request{
				Host: "example.com",
			},
			want: false,
		},
		{
			name:    "host_negated_no_match",
			checker: "!host example.com",
			input: &http.Request{
				Host: "example.org",
			},
			want: true,
		},
		{
			name:    "path_exact_match",
			checker: "path /example",
			input: &http.Request{
				URL: &url.URL{Path: "/example"},
			},
			want: true,
		},
		{
			name:    "path_negated_match",
			checker: "!path /example",
			input: &http.Request{
				URL: &url.URL{Path: "/example"},
			},
			want: false,
		},
		{
			name:    "path_negated_no_match",
			checker: "!path /example",
			input: &http.Request{
				URL: &url.URL{Path: "/example/foo"},
			},
			want: true,
		},
		{
			name:    "remote_match",
			checker: "remote 192.168.1.0/24",
			input: &http.Request{
				RemoteAddr: "192.168.1.5",
			},
			want: true,
		},
		{
			name:    "remote_negated_match",
			checker: "!remote 192.168.1.0/24",
			input: &http.Request{
				RemoteAddr: "192.168.1.5",
			},
			want: false,
		},
		{
			name:    "remote_negated_no_match",
			checker: "!remote 192.168.1.0/24",
			input: &http.Request{
				RemoteAddr: "192.168.2.5",
			},
			want: true,
		},
		{
			name:    "remote_no_match",
			checker: "remote 192.168.1.0/24",
			input: &http.Request{
				RemoteAddr: "192.168.2.5",
			},
			want: false,
		},
		{
			name:    "remote_bare_ipv4_exact_match",
			checker: "remote 192.168.1.5",
			input: &http.Request{
				RemoteAddr: "192.168.1.5:1234",
			},
			want: true,
		},
		{
			name:    "remote_bare_ipv4_no_match",
			checker: "remote 192.168.1.5",
			input: &http.Request{
				RemoteAddr: "192.168.1.6:1234",
			},
			want: false,
		},
		{
			name:    "remote_bare_ipv6_exact_match",
			checker: "remote 2001:db8::1",
			input: &http.Request{
				RemoteAddr: "[2001:db8::1]:1234",
			},
			want: true,
		},
		{
			name:    "remote_bare_ipv6_no_match_in_same_32",
			checker: "remote 2001:db8::1",
			input: &http.Request{
				RemoteAddr: "[2001:db8:ffff::99]:1234",
			},
			want: false,
		},
		{
			name:    "remote_ipv6_prefix_match",
			checker: "remote 2001:db8::/32",
			input: &http.Request{
				RemoteAddr: "[2001:db8:ffff::99]:1234",
			},
			want: true,
		},
		{
			name:    "basic_auth_correct",
			checker: "basic_auth user " + string(expect.Must(bcrypt.GenerateFromPassword([]byte("password"), bcrypt.DefaultCost))),
			input: &http.Request{
				Header: http.Header{
					"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("user:password"))}, // "user:password"
				},
			},
			want: true,
		},
		{
			name:    "basic_auth_incorrect",
			checker: "basic_auth user " + string(expect.Must(bcrypt.GenerateFromPassword([]byte("password"), bcrypt.DefaultCost))),
			input: &http.Request{
				Header: http.Header{
					"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("user:incorrect"))}, // "user:wrong"
				},
			},
			want: false,
		},
		{
			name:    "basic_auth_negated_match",
			checker: "!basic_auth user " + string(expect.Must(bcrypt.GenerateFromPassword([]byte("password"), bcrypt.DefaultCost))),
			input: &http.Request{
				Header: http.Header{
					"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("user:password"))}, // "user:password"
				},
			},
			want: false,
		},
		{
			name:    "basic_auth_negated_no_match",
			checker: "!basic_auth user " + string(expect.Must(bcrypt.GenerateFromPassword([]byte("password"), bcrypt.DefaultCost))),
			input: &http.Request{
				Header: http.Header{
					"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("user:incorrect"))}, // "user:wrong"
				},
			},
			want: true,
		},
		{
			name:    "route_match",
			checker: "route example",
			input: routes.WithRouteContext(&http.Request{}, expect.Must(routeimpl.NewFileServer(&route.Route{
				Alias: "example",
				Root:  "/",
			}))),
			want: true,
		},
		{
			name:    "route_no_match",
			checker: "route example",
			input: &http.Request{
				Header: http.Header{},
			},
			want: false,
		},
		{
			name:    "route_negated_match",
			checker: "!route example",
			input: routes.WithRouteContext(&http.Request{}, expect.Must(routeimpl.NewFileServer(&route.Route{
				Alias: "example",
				Root:  "/",
			}))),
			want: false,
		},
		{
			name:    "route_negated_no_match",
			checker: "!route example",
			input: &http.Request{
				Header: http.Header{},
			},
			want: true,
		},
		{
			name:    "regex_match",
			checker: `host regex(example\w+\.com)`,
			input: &http.Request{
				Host: "exampleabc.com",
			},
			want: true,
		},
		{
			name:    "regex_no_match",
			checker: `host regex(example\w+\.com)`,
			input: &http.Request{
				Host: "example.org",
			},
			want: false,
		},
		{
			name:    "regex_negated_match",
			checker: `!host regex(example\w+\.com)`,
			input: &http.Request{
				Host: "example.org",
			},
			want: true,
		},
		{
			name:    "regex_negated_no_match",
			checker: `!host regex(example\w+\.com)`,
			input: &http.Request{
				Host: "exampleabc.com",
			},
			want: false,
		},
		{
			name:    "glob match",
			checker: `host glob(*.example.com)`,
			input: &http.Request{
				Host: "abc.example.com",
			},
			want: true,
		},
		{
			name:    "glob no match",
			checker: `host glob(*.example.com)`,
			input: &http.Request{
				Host: "example.com",
			},
			want: false,
		},
		{
			name:    "glob no match 2",
			checker: `host glob(*.example.com)`,
			input: &http.Request{
				Host: "example.org",
			},
			want: false,
		},
		{
			name:    "glob negated_match",
			checker: `!host glob(*.example.com)`,
			input: &http.Request{
				Host: "example.com",
			},
			want: true,
		},
		{
			name:    "glob negated_no_match",
			checker: `!host glob(*.example.com)`,
			input: &http.Request{
				Host: "a.example.com",
			},
			want: false,
		},
	}

	tests = append(tests, genCorrectnessTestCases("header", func(k, v string) *http.Request {
		return &http.Request{
			Header: http.Header{k: []string{v}},
		}
	})...)
	tests = append(tests, genCorrectnessTestCases("query", func(k, v string) *http.Request {
		return &http.Request{
			URL: &url.URL{
				RawQuery: fmt.Sprintf("%s=%s", k, v),
			},
		}
	})...)
	tests = append(tests, genCorrectnessTestCases("cookie", func(k, v string) *http.Request {
		return &http.Request{
			Header: http.Header{
				"Cookie": {fmt.Sprintf("%s=%s", k, v)},
			},
		}
	})...)
	tests = append(tests, genCorrectnessTestCases("form", func(k, v string) *http.Request {
		return &http.Request{
			Form: url.Values{
				k: []string{v},
			},
		}
	})...)
	tests = append(tests, genCorrectnessTestCases("postform", func(k, v string) *http.Request {
		return &http.Request{
			PostForm: url.Values{
				k: []string{v},
			},
		}
	})...)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httputils.NewResponseModifier(httptest.NewRecorder())
			var on RuleOn
			err := on.Parse(tt.checker)
			expect.NoError(t, err)
			got := on.Check(w, tt.input)
			expect.Equal(t, tt.want, got, fmt.Sprintf("expect %s to %v", tt.checker, tt.want))
		})
	}
}

func TestOnPathMatchesCanonicalRequestPath(t *testing.T) {
	var on RuleOn
	err := on.Parse("path /admin")
	expect.NoError(t, err)

	w := httputils.NewResponseModifier(httptest.NewRecorder())
	for _, target := range []string{
		"/admin",
		"/admin/.",
		"/./admin",
		"/admin/",
		"/%2e/admin",
		"/public/../admin",
		"/%2e%2e/admin",
	} {
		t.Run("matches_"+target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			expect.True(t, on.Check(w, req), target)
		})
	}

	for _, target := range []string{"/", "/admin/child", "/administrator"} {
		t.Run("does_not_match_"+target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			expect.False(t, on.Check(w, req), target)
		})
	}

	var trailingSlash RuleOn
	err = trailingSlash.Parse("path /admin/")
	expect.NoError(t, err)
	for _, target := range []string{"/admin/", "/admin/."} {
		t.Run("trailing_slash_pattern_matches_"+target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			expect.True(t, trailingSlash.Check(w, req), target)
		})
	}
	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	expect.False(t, trailingSlash.Check(w, req), "/admin")
}

func TestOnCompoundOrPhase(t *testing.T) {
	// A compound OR takes the union of its branches, so a request-phase branch
	// keeps the rule pre-phase while a response-phase branch makes it post-phase.
	var phaseNone RuleOn
	expect.NoError(t, phaseNone.Parse("path /health | path /status"))
	expect.Equal(t, PhaseNone, phaseNone.Phase())
	expect.False(t, phaseNone.Phase().IsPostRule())

	var phasePost RuleOn
	expect.NoError(t, phasePost.Parse("path /health | status 3xx"))
	expect.True(t, phasePost.Phase().IsPostRule())
}

func TestOnRemoteHost(t *testing.T) {
	records := map[string][]string{"dino.dyndns.example": {"203.0.113.7", "2001:db8::7"}}
	hostaddr.UseStaticRecordsForTest(t, records)

	var on RuleOn
	expect.NoError(t, on.Parse("remote host:dino.dyndns.example"))
	expect.Equal(t, on.String(), "remote host:dino.dyndns.example")

	check := func(remoteAddr string) bool {
		return on.Check(httptest.NewRecorder(), &http.Request{RemoteAddr: remoteAddr})
	}
	expect.True(t, check("203.0.113.7:1234"))
	expect.True(t, check("[2001:db8::7]:1234"))
	expect.False(t, check("198.51.100.9:1234"))

	records["dino.dyndns.example"] = []string{"198.51.100.9"}
	hostaddr.RefreshAllForTest(t)
	expect.True(t, check("198.51.100.9:1234"))
	expect.False(t, check("203.0.113.7:1234"))

	var composite RuleOn
	expect.NoError(t, composite.Parse("route plex & remote host:dino.dyndns.example"))

	var bad RuleOn
	expect.ErrorContains(t, bad.Parse("remote host:-bad.example"), "invalid hostname")
}

func TestOnRemoteAddressSet(t *testing.T) {
	nettypes.PublishAddressSets(nil)
	t.Cleanup(func() { nettypes.PublishAddressSets(nil) })

	var on RuleOn
	expect.NoError(t, on.Parse("route plex & remote set:family"))
	expect.True(t, on.UsesClientIP())
	var remote RuleOn
	expect.NoError(t, remote.Parse("remote set:family"))
	expect.True(t, remote.UsesClientIP())
	expect.Equal(t, remote.String(), "remote set:family")

	check := func(remoteAddr string) bool {
		return remote.Check(httptest.NewRecorder(), &http.Request{RemoteAddr: remoteAddr})
	}
	expect.False(t, check("10.1.2.3:1234"))

	var cidr nettypes.CIDR
	expect.NoError(t, cidr.Parse("10.0.0.0/8"))
	nettypes.PublishAddressSets(map[string][]*nettypes.CIDR{"family": {&cidr}})
	expect.True(t, check("10.1.2.3:1234"))
	expect.False(t, check("192.168.1.1:1234"))

	var bad RuleOn
	expect.HasError(t, bad.Parse("remote set:bad.name"))
}
