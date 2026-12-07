package rules

import "net/url"

// URL component helpers parse their input as a URL and return "" on empty or unparsable input.

// URLPath returns the escaped path of s, or "/" when s has an authority/opaque part with no path.
func URLPath(s string) string {
	return urlPart(s, func(u *url.URL) string {
		if p := u.EscapedPath(); p != "" {
			return p
		}
		if u.Host != "" || u.Opaque != "" {
			return "/"
		}
		return ""
	})
}

// URLRequestURI returns the escaped path and query of s (or opaque part), without the fragment.
func URLRequestURI(s string) string { return urlPart(s, (*url.URL).RequestURI) }

// URLHost returns the host of s, including the port when present.
func URLHost(s string) string { return urlPart(s, func(u *url.URL) string { return u.Host }) }

// URLScheme returns the scheme of s.
func URLScheme(s string) string { return urlPart(s, func(u *url.URL) string { return u.Scheme }) }

func urlPart(s string, get func(*url.URL) string) string {
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return get(u)
}
