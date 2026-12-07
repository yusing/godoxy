package middleware

import (
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/yusing/godoxy/internal/route/routes"
)

type (
	reqVarGetter  func(*http.Request) string
	respVarGetter func(*http.Response) string
	// varFuncGetter resolves a "$name(arg, ...)" call after its args are expanded.
	// A false second return keeps the original text.
	varFuncGetter func(req *http.Request, resp *http.Response, args []string) (string, bool)
)

const (
	VarArg        = "$arg"
	VarHeader     = "$header"
	VarRespHeader = "$resp_header"

	VarURLPath       = "$url_path"
	VarURLRequestURI = "$url_request_uri"
	VarURLHost       = "$url_host"
	VarURLScheme     = "$url_scheme"

	VarRequestMethod      = "$req_method"
	VarRequestScheme      = "$req_scheme"
	VarRequestHost        = "$req_host"
	VarRequestPort        = "$req_port"
	VarRequestPath        = "$req_path"
	VarRequestAddr        = "$req_addr"
	VarRequestQuery       = "$req_query"
	VarRequestURL         = "$req_url"
	VarRequestURI         = "$req_uri"
	VarRequestContentType = "$req_content_type"
	VarRequestContentLen  = "$req_content_length"
	VarRemoteHost         = "$remote_host"
	VarRemotePort         = "$remote_port"
	VarRemoteAddr         = "$remote_addr"

	VarUpstreamName   = "$upstream_name"
	VarUpstreamScheme = "$upstream_scheme"
	VarUpstreamHost   = "$upstream_host"
	VarUpstreamPort   = "$upstream_port"
	VarUpstreamAddr   = "$upstream_addr"
	VarUpstreamURL    = "$upstream_url"

	VarRespContentType = "$resp_content_type"
	VarRespContentLen  = "$resp_content_length"
	VarRespStatusCode  = "$status_code"
)

var staticReqVarSubsMap = map[string]reqVarGetter{
	VarRequestMethod: func(req *http.Request) string { return req.Method },
	VarRequestScheme: func(req *http.Request) string {
		if req.TLS != nil {
			return "https"
		}
		if req.URL != nil && req.URL.Scheme != "" {
			return req.URL.Scheme
		}
		return "http"
	},
	VarRequestHost: func(req *http.Request) string {
		if req.Host == "" && req.URL != nil {
			return req.URL.Hostname()
		}
		reqHost, _, err := net.SplitHostPort(req.Host)
		if err != nil {
			return req.Host
		}
		return reqHost
	},
	VarRequestPort: func(req *http.Request) string {
		if req.Host == "" && req.URL != nil {
			return req.URL.Port()
		}
		_, reqPort, _ := net.SplitHostPort(req.Host)
		return reqPort
	},
	VarRequestAddr: func(req *http.Request) string {
		if req.Host != "" {
			return req.Host
		}
		if req.URL != nil {
			return req.URL.Host
		}
		return ""
	},
	VarRequestPath:        func(req *http.Request) string { return req.URL.Path },
	VarRequestQuery:       func(req *http.Request) string { return req.URL.RawQuery },
	VarRequestURL:         func(req *http.Request) string { return req.URL.String() },
	VarRequestURI:         func(req *http.Request) string { return req.URL.RequestURI() },
	VarRequestContentType: func(req *http.Request) string { return req.Header.Get("Content-Type") },
	VarRequestContentLen:  func(req *http.Request) string { return strconv.FormatInt(req.ContentLength, 10) },
	VarRemoteHost: func(req *http.Request) string {
		clientIP, _, err := net.SplitHostPort(req.RemoteAddr)
		if err == nil {
			return clientIP
		}
		return ""
	},
	VarRemotePort: func(req *http.Request) string {
		_, clientPort, err := net.SplitHostPort(req.RemoteAddr)
		if err == nil {
			return clientPort
		}
		return ""
	},
	VarRemoteAddr:     func(req *http.Request) string { return req.RemoteAddr },
	VarUpstreamName:   routes.TryGetUpstreamName,
	VarUpstreamScheme: routes.TryGetUpstreamScheme,
	VarUpstreamHost:   routes.TryGetUpstreamHost,
	VarUpstreamPort:   routes.TryGetUpstreamPort,
	VarUpstreamAddr:   routes.TryGetUpstreamAddr,
	VarUpstreamURL:    routes.TryGetUpstreamURL,
}

var staticRespVarSubsMap = map[string]respVarGetter{
	VarRespContentType: func(resp *http.Response) string { return resp.Header.Get("Content-Type") },
	VarRespContentLen:  func(resp *http.Response) string { return strconv.FormatInt(resp.ContentLength, 10) },
	VarRespStatusCode:  func(resp *http.Response) string { return strconv.Itoa(resp.StatusCode) },
}

// funcVarSubsMap holds "$name(arg, ...)" resolvers keyed by "$name".
var funcVarSubsMap = map[string]varFuncGetter{
	VarArg: func(req *http.Request, _ *http.Response, args []string) (string, bool) {
		if req == nil || req.URL == nil || len(args) != 1 {
			return "", false
		}
		for k, v := range req.URL.Query() {
			if len(v) == 0 || !strings.EqualFold(k, args[0]) {
				continue
			}
			return v[0], true
		}
		return "", true
	},
	VarHeader: func(req *http.Request, _ *http.Response, args []string) (string, bool) {
		if req == nil || len(args) != 1 {
			return "", false
		}
		return req.Header.Get(http.CanonicalHeaderKey(args[0])), true
	},
	VarRespHeader: func(_ *http.Request, resp *http.Response, args []string) (string, bool) {
		if resp == nil || len(args) != 1 {
			return "", false
		}
		return resp.Header.Get(http.CanonicalHeaderKey(args[0])), true
	},
	VarURLPath: func(_ *http.Request, _ *http.Response, args []string) (string, bool) {
		return urlPart(args, func(u *url.URL) string {
			if path := u.EscapedPath(); path != "" {
				return path
			}
			if u.Host != "" || u.Opaque != "" {
				return "/"
			}
			return ""
		})
	},
	VarURLRequestURI: func(_ *http.Request, _ *http.Response, args []string) (string, bool) {
		return urlPart(args, (*url.URL).RequestURI)
	},
	VarURLHost: func(_ *http.Request, _ *http.Response, args []string) (string, bool) {
		return urlPart(args, func(u *url.URL) string { return u.Host })
	},
	VarURLScheme: func(_ *http.Request, _ *http.Response, args []string) (string, bool) {
		return urlPart(args, func(u *url.URL) string { return u.Scheme })
	},
}

// Keep the URL component semantics in sync with the rules package
// (internal/route/rules/url_vars.go).
// urlPart parses the single argument of a "$url_*" var and applies get.
// An empty or unparsable argument resolves to an empty string.
func urlPart(args []string, get func(*url.URL) string) (string, bool) {
	if len(args) != 1 {
		return "", false
	}
	if args[0] == "" {
		return "", true
	}
	u, err := url.Parse(args[0])
	if err != nil {
		return "", true
	}
	return get(u), true
}

// varReplace expands the "$..." variables in s.
// Unresolvable constructs are kept verbatim, as callers have no error channel.
func varReplace(req *http.Request, resp *http.Response, s string) string {
	if strings.IndexByte(s, '$') < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	expandVars(&b, req, resp, s)
	return b.String()
}

// expandVars expands every "$..." construct in s into b.
// It reports false when a construct could not be resolved, and still writes its
// original text so callers can decide what to do with it.
func expandVars(b *strings.Builder, req *http.Request, resp *http.Response, s string) (ok bool) {
	ok = true
	for i := 0; i < len(s); {
		if s[i] != '$' {
			b.WriteByte(s[i])
			i++
			continue
		}
		nameEnd := i + 1
		for nameEnd < len(s) && isVarNameChar(s[nameEnd]) {
			nameEnd++
		}
		if nameEnd == i+1 {
			// no name after "$": literal
			b.WriteByte(s[i])
			i++
			continue
		}
		token := s[i:nameEnd]

		if nameEnd < len(s) && s[nameEnd] == '(' {
			if getter, known := funcVarSubsMap[token]; known {
				args, end, argsOK := scanArgs(s, nameEnd)
				if !argsOK {
					// unterminated argument list: the rest cannot be parsed either
					b.WriteString(s[i:])
					return false
				}
				val, resolved := callFunc(getter, req, resp, args)
				if !resolved {
					// keep the whole "$name(...)" text
					b.WriteString(s[i:end])
					i = end
					ok = false
					continue
				}
				b.WriteString(val)
				i = end
				continue
			}
			// static vars never take parentheses, they stay literal text
		}

		if val, resolved := resolveStatic(req, resp, token); resolved {
			b.WriteString(val)
			i = nameEnd
			continue
		}

		b.WriteString(token)
		i = nameEnd
		ok = false
	}
	return ok
}

// callFunc expands the args of a function call and resolves it.
func callFunc(getter varFuncGetter, req *http.Request, resp *http.Response, args []string) (string, bool) {
	expanded := make([]string, len(args))
	for i, arg := range args {
		var b strings.Builder
		b.Grow(len(arg))
		if !expandVars(&b, req, resp, arg) {
			return "", false
		}
		expanded[i] = b.String()
	}
	return getter(req, resp, expanded)
}

// resolveStatic looks up an exact static var name.
// A nil req or resp disables its table, so the name stays literal.
func resolveStatic(req *http.Request, resp *http.Response, token string) (string, bool) {
	if req != nil {
		if getter, ok := staticReqVarSubsMap[token]; ok {
			return getter(req), true
		}
	}
	if resp != nil {
		if getter, ok := staticRespVarSubsMap[token]; ok {
			return getter(resp), true
		}
	}
	return "", false
}

// scanArgs parses the parenthesized argument list starting at s[i] == '('.
// Args are comma separated, may be wrapped in ", ' or ` and may contain nested
// parentheses. It returns the args, the index just past ')' and whether the list
// is well formed.
func scanArgs(s string, i int) (args []string, end int, ok bool) {
	var (
		quote   byte
		depth   int
		started bool
		arg     strings.Builder
	)
	flush := func() {
		args = append(args, arg.String())
		arg.Reset()
		started = false
	}
	i++ // skip '('
	for ; i < len(s); i++ {
		ch := s[i]
		switch {
		case quote != 0:
			if ch == quote {
				// a quote closing a nested call's string is data for the inner
				// parser, only quotes of this argument list are removed
				if depth > 0 {
					arg.WriteByte(ch)
				}
				quote = 0
			} else {
				arg.WriteByte(ch)
			}
		case ch == '"' || ch == '\'' || ch == '`':
			// inside a nested call the quote belongs to it, keep it verbatim
			if depth > 0 {
				arg.WriteByte(ch)
			}
			quote = ch
			started = true
		case ch == '(':
			depth++
			arg.WriteByte(ch)
			started = true
		case ch == ')':
			if depth == 0 {
				if started {
					flush()
				}
				return args, i + 1, true
			}
			depth--
			arg.WriteByte(ch)
			started = true
		case ch == ',' && depth == 0:
			if started {
				flush()
			}
		case depth == 0 && (ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'):
			// skip whitespace outside quotes
		default:
			arg.WriteByte(ch)
			started = true
		}
	}
	return nil, 0, false
}

func isVarNameChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}
