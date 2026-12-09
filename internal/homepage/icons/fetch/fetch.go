package iconfetch

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/gin-gonic/gin"
	"github.com/vincent-petithory/dataurl"
	"github.com/yusing/godoxy/internal/health"
	"github.com/yusing/godoxy/internal/homepage/icons"
	iconlist "github.com/yusing/godoxy/internal/homepage/icons/list"
	"github.com/yusing/godoxy/internal/net/gphttp"
	"github.com/yusing/godoxy/internal/route/routes"
	apitypes "github.com/yusing/goutils/apitypes"
	"github.com/yusing/goutils/cache"
	httputils "github.com/yusing/goutils/http"
	strutils "github.com/yusing/goutils/strings"
	"github.com/yusing/goutils/version"
)

type Result struct {
	Icon       []byte
	StatusCode int

	contentType string
} // @name IconFetchResult

func FetchResultWithErrorf(statusCode int, msgFmt string, args ...any) (Result, error) {
	return Result{StatusCode: statusCode}, fmt.Errorf(msgFmt, args...)
}

func FetchResultOK(icon []byte, contentType string) (Result, error) {
	return Result{Icon: icon, contentType: contentType}, nil
}

const (
	FaviconCSP = "default-src 'none'; style-src 'unsafe-inline'; sandbox"
)

// SetSecurityHeaders hardens HTTP responses that serve raw fetched icon bytes
// (especially image/svg+xml) against active script execution and MIME sniffing
// if navigated to directly as a top-level document.
func SetSecurityHeaders(h http.Header) {
	h.Set("Content-Security-Policy", FaviconCSP)
	h.Set("X-Content-Type-Options", "nosniff")
}

func GinError(c *gin.Context, statusCode int, err error) {
	if statusCode == 0 {
		statusCode = http.StatusInternalServerError
	}
	if statusCode == http.StatusInternalServerError {
		c.Error(apitypes.InternalServerError(err, "unexpected error"))
	} else {
		c.JSON(statusCode, apitypes.Error(err.Error()))
	}
}

const faviconFetchTimeout = 3 * time.Second

func (res *Result) ContentType() string {
	if res.contentType == "" {
		if bytes.HasPrefix(res.Icon, []byte("<svg")) || bytes.HasPrefix(res.Icon, []byte("<?xml")) {
			return "image/svg+xml"
		}
		return "image/x-icon"
	}
	return res.contentType
}

const maxRedirectDepth = 5

func FetchFavIconFromURL(ctx context.Context, iconURL *icons.URL) (Result, error) {
	switch iconURL.Source {
	case icons.SourceAbsolute:
		return FetchIconAbsolute(ctx, iconURL.URL())
	case icons.SourceRelative:
		return FetchResultWithErrorf(http.StatusBadRequest, "unexpected relative icon")
	case icons.SourceWalkXCode, icons.SourceSelfhSt:
		return fetchKnownIcon(ctx, iconURL)
	}
	return FetchResultWithErrorf(http.StatusBadRequest, "invalid icon source")
}

var fetchIconClient = http.Client{
	Timeout: faviconFetchTimeout,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec
		},
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

var FetchIconAbsolute = cache.NewKeyFunc(func(ctx context.Context, url string) (Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return FetchResultWithErrorf(http.StatusInternalServerError, "cannot create request: %w", err)
	}

	resp, err := fetchIconClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return FetchResultWithErrorf(http.StatusBadGateway, "request timeout")
		}
		return FetchResultWithErrorf(http.StatusBadGateway, "connection error: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return FetchResultWithErrorf(resp.StatusCode, "upstream error: http %d", resp.StatusCode)
	}

	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if ct != "" && !strings.HasPrefix(ct, "image/") {
		return FetchResultWithErrorf(http.StatusNotFound, "not an image")
	}

	icon, err := io.ReadAll(resp.Body)
	if err != nil {
		return FetchResultWithErrorf(http.StatusInternalServerError, "failed to read response body: %w", err)
	}

	if len(icon) == 0 {
		return FetchResultWithErrorf(http.StatusNotFound, "empty icon")
	}

	if ct == "" {
		ct = http.DetectContentType(icon)
		if !strings.HasPrefix(ct, "image/") {
			return FetchResultWithErrorf(http.StatusNotFound, "not an image")
		}
	}

	res := Result{Icon: icon,
		contentType: ct}
	// else leave it empty
	return res, nil
}).WithMaxEntries(200).WithRetriesExponentialBackoff(3).WithTTL(4 * time.Hour).Build()

func fetchKnownIcon(ctx context.Context, url *icons.URL) (Result, error) {
	// if icon isn't in the list, no need to fetch
	if !url.HasIcon() {
		return Result{StatusCode: http.StatusNotFound}, errors.New("no such icon")
	}

	return FetchIconAbsolute(ctx, url.URL())
}

func fetchIcon(ctx context.Context, filename string) (Result, error) {
	for _, fileType := range []string{"svg", "webp", "png"} {
		result, err := fetchKnownIcon(ctx, icons.NewURL(icons.SourceSelfhSt, filename, fileType))
		if err == nil {
			return result, nil
		}
		result, err = fetchKnownIcon(ctx, icons.NewURL(icons.SourceWalkXCode, filename, fileType))
		if err == nil {
			return result, nil
		}
	}
	return FetchResultWithErrorf(http.StatusNotFound, "no icon found")
}

type contextValue struct {
	r   httpRoute
	uri string
}

type contextKey struct{}

func FindIcon(ctx context.Context, r route, uri string, variant icons.Variant) (Result, error) {
	for _, ref := range iconlist.ExpandRefs(r.References()) {
		if variant != icons.VariantNone {
			ref += "-" + string(variant)
		}
		result, err := fetchIcon(ctx, ref)
		if err == nil {
			return result, nil
		}
	}
	if r, ok := r.(httpRoute); ok {
		// Napping and starting are "good" for routing, but scraping "/" would
		// wake an idle container or re-enter the loading-page favicon handler.
		if mon := r.HealthMonitor(); mon != nil && mon.Status() != health.StatusHealthy {
			return FetchResultWithErrorf(http.StatusServiceUnavailable, "service unavailable")
		}
		// fallback to parse html
		ctx = context.WithValue(ctx, contextKey{}, contextValue{r: r, uri: uri})
		return findIconSlowCached(gphttp.WithNonUserRequest(ctx), r.Key())
	}
	return FetchResultWithErrorf(http.StatusNotFound, "no icon found")
}

var findIconSlowCached = cache.NewKeyFunc(func(ctx context.Context, key string) (Result, error) {
	v := ctx.Value(contextKey{}).(contextValue)
	result, err := findIconSlow(ctx, v.r, v.uri, nil)
	// A disconnected caller must not cache a failure for other dashboard requests.
	if cause := context.Cause(ctx); cause != nil {
		return result, cause
	}
	return result, err
}).WithMaxEntries(200).WithTTL(time.Minute).Build() // Cache failures too; retry only on a later request after expiry.

func findIconSlow(ctx context.Context, r httpRoute, uri string, stack []string) (Result, error) {
	select {
	case <-ctx.Done():
		return FetchResultWithErrorf(http.StatusBadGateway, "request timeout")
	default:
	}

	if len(stack) > maxRedirectDepth {
		return FetchResultWithErrorf(http.StatusBadGateway, "too many redirects")
	}

	ctx, cancel := context.WithTimeoutCause(ctx, faviconFetchTimeout, errors.New("favicon request timeout"))
	defer cancel()

	newReq, err := http.NewRequestWithContext(ctx, http.MethodGet, r.TargetURL().String(), nil)
	if err != nil {
		return FetchResultWithErrorf(http.StatusInternalServerError, "cannot create request: %w", err)
	}
	newReq.Header.Set("User-Agent", "GoDoxy/"+version.Get().String())
	newReq.Header.Set("Accept-Encoding", "identity") // disable compression

	u, err := url.ParseRequestURI(strutils.SanitizeURI(uri))
	if err != nil {
		return FetchResultWithErrorf(http.StatusInternalServerError, "cannot parse uri: %w", err)
	}
	newReq.URL.Path = u.Path
	newReq.URL.RawPath = u.RawPath
	newReq.URL.RawQuery = u.RawQuery
	newReq.RequestURI = u.String()
	newReq = routes.WithRouteContext(newReq, r)

	c := newContent()
	r.ServeHTTP(c, newReq)
	if c.status != http.StatusOK {
		switch c.status {
		case 0:
			return FetchResultWithErrorf(http.StatusBadGateway, "connection error")
		default:
			if loc := c.Header().Get("Location"); loc != "" {
				loc = strutils.SanitizeURI(loc)
				if loc == "/" || loc == newReq.URL.Path || slices.Contains(stack, loc) {
					return FetchResultWithErrorf(http.StatusBadGateway, "circular redirect")
				}
				// append current path to stack
				// handles redirect to the same path with different query
				return findIconSlow(ctx, r, loc, append(stack, newReq.URL.Path))
			}
		}
		return FetchResultWithErrorf(c.status, "upstream error: status %d", c.status)
	}
	// return icon data
	if !httputils.GetContentType(c.header).IsHTML() {
		contentType, ok := validateIconResponse(c.header.Get("Content-Type"), c.data)
		if !ok {
			return FetchResultWithErrorf(http.StatusNotFound, "not an image")
		}
		return FetchResultOK(c.data, contentType)
	}
	// try extract from "link[rel=icon]" from path "/"
	doc, err := goquery.NewDocumentFromReader(bytes.NewBuffer(c.data))
	if err != nil {
		return FetchResultWithErrorf(http.StatusInternalServerError, "failed to parse html: %w", err)
	}
	ele := doc.Find("head > link[rel=icon]").First()
	if ele.Length() == 0 {
		return FetchResultWithErrorf(http.StatusNotFound, "icon element not found")
	}
	href := ele.AttrOr("href", "")
	if href == "" {
		return FetchResultWithErrorf(http.StatusNotFound, "icon href not found")
	}
	// https://en.wikipedia.org/wiki/Data_URI_scheme
	if strings.HasPrefix(href, "data:image/") {
		dataURI, err := dataurl.DecodeString(href)
		if err != nil {
			return FetchResultWithErrorf(http.StatusInternalServerError, "failed to decode favicon: %w", err)
		}
		return FetchResultOK(dataURI.Data, dataURI.ContentType())
	}
	switch {
	case strings.HasPrefix(href, "http://"), strings.HasPrefix(href, "https://"):
		return FetchIconAbsolute(ctx, href)
	default:
		return findIconSlow(ctx, r, href, append(stack, newReq.URL.Path))
	}
}

// validateIconResponse returns the content type to serve a scraped icon with,
// or false when the payload is not an image. Upstreams often mislabel icons
// (application/x-icon, text/plain, ...), so a non-image declared type defers
// to the payload, which is then served under the detected image type rather
// than the declared one.
func validateIconResponse(rawContentType string, data []byte) (string, bool) {
	if len(data) == 0 {
		return "", false
	}
	ct, _, _ := mime.ParseMediaType(rawContentType)
	if strings.HasPrefix(ct, "image/") {
		return rawContentType, true
	}
	if isSVGPayload(data) {
		return "image/svg+xml", true
	}
	detected := http.DetectContentType(data)
	if strings.HasPrefix(detected, "image/") {
		return detected, true
	}
	return "", false
}

func isSVGPayload(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return false
	}
	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		if se, ok := tok.(xml.StartElement); ok {
			return strings.EqualFold(se.Name.Local, "svg")
		}
	}
}
