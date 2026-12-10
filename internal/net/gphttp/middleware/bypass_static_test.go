package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsStaticAssetPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		want bool
	}{
		{name: "exact favicon", path: "/favicon.ico", want: true},
		{name: "glob favicon", path: "/favicon-32x32.png", want: true},
		{name: "glob workbox", path: "/workbox-abc123.js", want: true},
		{name: "glob sitemap", path: "/sitemap-posts.xml", want: true},
		{name: "nested path traversal png", path: "/favicon-x/../admin/report.png", want: false},
		{name: "nested path traversal xml", path: "/sitemap-a/../../admin/export.xml", want: false},
		{name: "servlet path parameter", path: "/workbox-/../admin;.js", want: false},
		{name: "single segment path parameter", path: "/workbox-abc;jsessionid=1.js", want: false},
		{name: "backslash traversal", path: "/favicon-x\\..\\admin.png", want: false},
		{name: "percent-encoded slash traversal", path: "/favicon-x%2f..%2fadmin%2freport.png", want: false},
		{name: "percent-encoded semicolon", path: "/workbox-abc%3b.js", want: false},
		{name: "protected path", path: "/admin/report.png", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.com"+tc.path, nil)
			require.Equal(t, tc.want, isStaticAssetPath(req))
		})
	}
}
