package rules

import "net/url"

// URL component helpers parse their input as a URL and never fail:
// an empty or unparsable input yields an empty string so response handling is not interrupted.

// urlPath returns the escaped path of s.
// A URL with an authority or opaque part but no path yields "/".
func urlPath(s string) string {
	u, ok := parseURLVar(s)
	if !ok {
		return ""
	}
	if p := u.EscapedPath(); p != "" {
		return p
	}
	if u.Host != "" || u.Opaque != "" {
		return "/"
	}
	return ""
}

// urlRequestURI returns the escaped path and query of s, without the fragment.
func urlRequestURI(s string) string {
	u, ok := parseURLVar(s)
	if !ok {
		return ""
	}
	return u.RequestURI()
}

// urlHost returns the host of s, including the port when present.
func urlHost(s string) string {
	u, ok := parseURLVar(s)
	if !ok {
		return ""
	}
	return u.Host
}

// urlScheme returns the scheme of s.
func urlScheme(s string) string {
	u, ok := parseURLVar(s)
	if !ok {
		return ""
	}
	return u.Scheme
}

func parseURLVar(s string) (*url.URL, bool) {
	if s == "" {
		return nil, false
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, false
	}
	return u, true
}
