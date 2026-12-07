package middleware

import (
	"net/http"
	"net/url"
	"testing"

	expect "github.com/yusing/goutils/testing"
)

func newVarsTestRequest(t *testing.T, rawURL string, header http.Header) *http.Request {
	t.Helper()
	u, err := url.Parse(rawURL)
	expect.NoError(t, err)
	if header == nil {
		header = http.Header{}
	}
	return &http.Request{
		Method:     http.MethodGet,
		URL:        u,
		Host:       u.Host,
		Header:     header,
		RemoteAddr: "192.0.2.1:1234",
	}
}

func newVarsTestResponse(location string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusFound,
		Header:     http.Header{"Location": []string{location}},
	}
}

func TestVarReplaceURLComponents(t *testing.T) {
	req := newVarsTestRequest(t, "https://entry.example/orig?arg_1=b&Arg_2=c", http.Header{
		"Content-Type": []string{"text/plain"},
	})
	resp := newVarsTestResponse("https://origin.internal:8443/a%2Fb/?x=1")

	tests := []struct {
		name string
		expr string
		want string
	}{
		{
			name: "path_from_resp_location",
			expr: "https://entry.example$url_path($resp_header(Location))",
			want: "https://entry.example/a%2Fb/",
		},
		{
			name: "request_uri_from_resp_location",
			expr: "$url_request_uri($resp_header(Location))",
			want: "/a%2Fb/?x=1",
		},
		{
			name: "host_from_resp_location",
			expr: "$url_host($resp_header(Location))",
			want: "origin.internal:8443",
		},
		{
			name: "scheme_from_resp_location",
			expr: "$url_scheme($resp_header(Location))",
			want: "https",
		},
		{
			name: "literal_url_arg",
			expr: "$url_path(https://origin.internal:8443/a%2Fb/)",
			want: "/a%2Fb/",
		},
		{
			name: "quoted_arg_with_comma",
			expr: "$url_path(\"https://origin.internal:8443/a%2Fb/?a=1,b=2\")",
			want: "/a%2Fb/",
		},
		{
			name: "static_var_as_arg",
			expr: "$url_host($req_url)",
			want: "entry.example",
		},
		{
			name: "empty_path_of_absolute_url",
			expr: "$url_path(https://origin.internal)",
			want: "/",
		},
		{
			name: "empty_path_of_protocol_relative_url",
			expr: "$url_path(//origin.internal)",
			want: "/",
		},
		{
			name: "unknown_var_is_kept",
			expr: "$foo(bar)",
			want: "$foo(bar)",
		},
		{
			name: "bare_dollar_is_kept",
			expr: "price $100",
			want: "price $100",
		},
		{
			name: "missing_query_arg_is_empty",
			expr: "a$arg(missing)b",
			want: "ab",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expect.Equal(t, varReplace(req, resp, tt.expr), tt.want)
		})
	}
}

func TestVarReplaceNestedQuotedArgs(t *testing.T) {
	req := newVarsTestRequest(t, "https://entry.example/", nil)
	resp := newVarsTestResponse("/dir/")

	tests := []struct {
		name string
		expr string
		want string
	}{
		{
			// the inner call keeps its quotes, so the comma stays one argument
			name: "nested_call_keeps_inner_quotes",
			expr: "$url_path($url_request_uri(\"https://origin.example/a,b\"))",
			want: "/a,b",
		},
		{
			// quotes of the outer argument list are still stripped
			name: "outer_quotes_still_stripped",
			expr: "$url_path(\"https://origin.example/a,b\")",
			want: "/a,b",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expect.Equal(t, varReplace(req, resp, tt.expr), tt.want)
		})
	}
}

func TestVarReplaceRelativeLocation(t *testing.T) {
	req := newVarsTestRequest(t, "https://entry.example/", nil)
	resp := newVarsTestResponse("/dir/")

	expect.Equal(t, varReplace(req, resp, "$url_path($resp_header(Location))"), "/dir/")
	expect.Equal(t, varReplace(req, resp, "$url_request_uri($resp_header(Location))"), "/dir/")
	expect.Equal(t, varReplace(req, resp, "$url_host($resp_header(Location))"), "")
	expect.Equal(t, varReplace(req, resp, "$url_scheme($resp_header(Location))"), "")
}

func TestVarReplaceInvalidLocation(t *testing.T) {
	req := newVarsTestRequest(t, "https://entry.example/", nil)
	resp := newVarsTestResponse("://bad")

	for _, name := range []string{"$url_path", "$url_request_uri", "$url_host", "$url_scheme"} {
		expect.Equal(t, varReplace(req, resp, name+"($resp_header(Location))"), "")
	}

	resp.Header.Set("Location", "")
	expect.Equal(t, varReplace(req, resp, "$url_path($resp_header(Location))"), "")
}

func TestVarReplaceStaticVars(t *testing.T) {
	req := newVarsTestRequest(t, "https://my.app/path?a=b", http.Header{
		"Content-Type": []string{"application/json"},
		"X-Raw":        []string{"$req_path"},
	})
	req.Host = "my.app:8080"
	req.ContentLength = 42

	resp := newVarsTestResponse("https://origin.internal:8443/a%2Fb/?x=1")
	resp.Header.Set("Content-Type", "text/html")
	resp.ContentLength = 7

	tests := []struct {
		name string
		expr string
		want string
	}{
		{"method", "$req_method", http.MethodGet},
		{"scheme", "$req_scheme", "https"},
		{"host", "$req_host", "my.app"},
		{"port", "$req_port", "8080"},
		{"addr", "$req_addr", "my.app:8080"},
		{"path", "$req_path", "/path"},
		{"query", "$req_query", "a=b"},
		{"uri", "$req_uri", "/path?a=b"},
		{"content_length", "$req_content_length", "42"},
		{"header", "$header(content-type)", "application/json"},
		{"arg", "$arg(a)", "b"},
		{"arg_case_insensitive", "$arg(A)", "b"},
		{"resp_content_type", "$resp_content_type", "text/html"},
		{"resp_content_length", "$resp_content_length", "7"},
		{"status_code", "$status_code", "302"},
		{"mixed_text", "x-$req_path-y", "x-/path-y"},
		// an inserted value is never expanded a second time
		{"no_second_pass", "$header(X-Raw)", "$req_path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expect.Equal(t, varReplace(req, resp, tt.expr), tt.want)
		})
	}
}

func TestVarReplaceNilReqResp(t *testing.T) {
	resp := newVarsTestResponse("/dir/")

	// nil req: request scoped vars stay literal, response ones still resolve
	expect.Equal(t, varReplace(nil, resp, "$arg(a)"), "$arg(a)")
	expect.Equal(t, varReplace(nil, resp, "$header(X-Test)"), "$header(X-Test)")
	expect.Equal(t, varReplace(nil, resp, "$req_path"), "$req_path")
	expect.Equal(t, varReplace(nil, resp, "$resp_header(Location)"), "/dir/")
	expect.Equal(t, varReplace(nil, resp, "$status_code"), "302")

	// nil resp: response scoped vars stay literal
	req := newVarsTestRequest(t, "https://my.app/path?a=b", http.Header{"X-Test": []string{"v"}})
	expect.Equal(t, varReplace(req, nil, "$arg(a)"), "b")
	expect.Equal(t, varReplace(req, nil, "$resp_header(Location)"), "$resp_header(Location)")
	expect.Equal(t, varReplace(req, nil, "$status_code"), "$status_code")
	expect.Equal(t, varReplace(req, nil, "$url_path($resp_header(Location))"), "$url_path($resp_header(Location))")
}

func TestVarReplaceMalformedVars(t *testing.T) {
	req := newVarsTestRequest(t, "https://my.app/path?a=b", http.Header{"X-Test": []string{"v"}})

	// unterminated argument list is kept as-is
	expect.Equal(t, varReplace(req, nil, "x$url_path($header(X-Test)"), "x$url_path($header(X-Test)")
	// a function name without an argument list is not a call
	expect.Equal(t, varReplace(req, nil, "$url_path"), "$url_path")
	// an empty argument list does not resolve
	expect.Equal(t, varReplace(req, nil, "$url_path()"), "$url_path()")
	// an arity mismatch keeps the call literal
	expect.Equal(t, varReplace(req, nil, "$header(X-Test, 1)"), "$header(X-Test, 1)")
	// trailing dollar signs are kept
	expect.Equal(t, varReplace(req, nil, "cost: 5$"), "cost: 5$")
}

func TestVarReplaceResponseHeaderKeepsFragment(t *testing.T) {
	req := newVarsTestRequest(t, "https://entry.example/", nil)
	resp := newVarsTestResponse("http://origin.internal:8443/a#frag")

	expect.Equal(t, varReplace(req, resp, "$resp_header(Location)"), "http://origin.internal:8443/a#frag")
	expect.Equal(t, varReplace(req, resp, "$url_path($resp_header(Location))"), "/a")
}
