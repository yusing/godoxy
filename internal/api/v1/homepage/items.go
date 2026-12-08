package homepageapi

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lithammer/fuzzysearch/fuzzy"
	entrypoint "github.com/yusing/godoxy/internal/entrypoint"
	"github.com/yusing/godoxy/internal/homepage"
	"github.com/yusing/godoxy/internal/routing"
	apitypes "github.com/yusing/goutils/apitypes"
	"github.com/yusing/goutils/http/httpheaders"
	"github.com/yusing/goutils/http/websocket"
)

type HomepageItemsRequest struct {
	SearchQuery string `form:"search"`   // Search query
	Category    string `form:"category"` // Category filter
	Provider    string `form:"provider"` // Provider filter
	// Sort method
	SortMethod homepage.SortMethod `form:"sort_method" default:"alphabetical" binding:"omitempty,oneof=clicks alphabetical custom"`
} //	@name	HomepageItemsRequest

// @x-id				"items"
// @BasePath		/api/v1
// @Summary		Homepage items
// @Description	Homepage items
// @Tags			homepage,websocket
// @Accept			json
// @Produce		json
// @Param			query		query		HomepageItemsRequest	false	"Query parameters"
// @Success		200			{object}	homepage.Homepage
// @Failure		400			{object}	apitypes.ErrorResponse
// @Failure		403			{object}	apitypes.ErrorResponse
// @Failure		500			{object}	apitypes.ErrorResponse
// @Router			/homepage/items [get]
func Items(c *gin.Context) {
	var request HomepageItemsRequest
	if err := c.ShouldBindQuery(&request); err != nil {
		c.JSON(http.StatusBadRequest, apitypes.Error("invalid request", err))
		return
	}

	proto := "http"
	if c.Request.TLS != nil || c.GetHeader("X-Forwarded-Proto") == "https" {
		proto = "https"
	}
	hostname := c.Request.Host
	if host := c.GetHeader("X-Forwarded-Host"); host != "" {
		hostname = host
	}

	ep := entrypoint.FromCtx(c.Request.Context())
	if ep == nil {
		c.JSON(http.StatusInternalServerError, apitypes.Error("entrypoint not found in context", nil))
		return
	}

	if httpheaders.IsWebsocket(c.Request.Header) {
		websocket.PeriodicWrite(c, 2*time.Second, func() (any, error) {
			return HomepageItems(ep, proto, hostname, &request), nil
		})
	} else {
		c.JSON(http.StatusOK, HomepageItems(ep, proto, hostname, &request))
	}
}

func HomepageItems(ep routing.Entrypoint, proto, hostname string, request *HomepageItemsRequest) homepage.Homepage {
	switch proto {
	case "http", "https":
	default:
		proto = "http"
	}

	hp := homepage.NewHomepageMap(ep.HTTPRoutes().Size())

	matchDomains := normalizedMatchDomains(ep.MatchDomains())
	reqHost, reqPort := splitRequestHostPort(hostname)
	isIPOrLocalhost := reqHost == "" || strings.EqualFold(reqHost, "localhost") || net.ParseIP(reqHost) != nil

	baseHostPort := ""
	if !isIPOrLocalhost {
		baseHost := resolveBaseDomain(reqHost, matchDomains)
		if reqPort != "" {
			baseHostPort = net.JoinHostPort(baseHost, reqPort)
		} else {
			baseHostPort = baseHost
		}
	}

	for _, r := range ep.HTTPRoutes().Iter {
		if request.Provider != "" && r.ProviderName() != request.Provider {
			continue
		}
		item := r.HomepageItem()
		if request.Category != "" && item.Category != request.Category {
			continue
		}
		if request.SearchQuery != "" && !fuzzy.MatchFold(request.SearchQuery, item.Name) {
			continue
		}

		// clear url if invalid
		_, err := url.Parse(item.URL)
		if err != nil {
			item.URL = ""
		}

		if item.URL == "" {
			if isIPOrLocalhost {
				if urls := ep.PublicURLs(r); len(urls) > 0 {
					item.URL = urls[0]
				} else if hostname != "" {
					if isFQDNAlias(item.Alias, matchDomains) {
						item.URL = fmt.Sprintf("%s://%s", proto, item.Alias)
					} else {
						item.URL = fmt.Sprintf("%s://%s.%s", proto, item.Alias, hostname)
					}
				}
			} else if isFQDNAlias(item.Alias, matchDomains) {
				item.URL = fmt.Sprintf("%s://%s", proto, item.Alias)
			} else {
				item.URL = fmt.Sprintf("%s://%s.%s", proto, item.Alias, baseHostPort)
			}
		}

		// prepend protocol if not exists
		if !strings.HasPrefix(item.URL, "http://") && !strings.HasPrefix(item.URL, "https://") {
			item.URL = fmt.Sprintf("%s://%s", proto, item.URL)
		}

		hp.Add(&item)
	}

	ret := hp.Values()
	// sort items in each category
	for _, category := range ret {
		category.Sort(request.SortMethod)
	}
	// sort categories
	overrides := homepage.GetOverrideConfig()
	slices.SortStableFunc(ret, func(a, b *homepage.Category) int {
		// if category is "Hidden", move it to the end of the list
		if a.Name == homepage.CategoryHidden {
			return 1
		}
		if b.Name == homepage.CategoryHidden {
			return -1
		}
		// sort categories by order in config
		return overrides.CategoryOrder[a.Name] - overrides.CategoryOrder[b.Name]
	})
	return ret
}

func normalizedMatchDomains(domains []string) []string {
	if len(domains) == 0 {
		return nil
	}
	normalized := make([]string, 0, len(domains))
	for _, domain := range domains {
		domain = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(domain)), ".")
		if domain != "" {
			normalized = append(normalized, domain)
		}
	}
	return normalized
}

func splitRequestHostPort(hostport string) (host, port string) {
	if first, _, ok := strings.Cut(hostport, ","); ok {
		hostport = first
	}
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return "", ""
	}
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		return strings.TrimRight(h, "."), p
	}
	return strings.TrimRight(strings.Trim(hostport, "[]"), "."), ""
}

func resolveBaseDomain(reqHost string, matchDomains []string) string {
	reqHostLower := strings.ToLower(reqHost)
	for _, domain := range matchDomains {
		if reqHostLower == domain || strings.HasSuffix(reqHostLower, "."+domain) {
			return domain
		}
	}
	if strings.Count(reqHost, ".") > 1 {
		_, base, _ := strings.Cut(reqHost, ".")
		return base
	}
	return reqHost
}

func isFQDNAlias(alias string, matchDomains []string) bool {
	if len(matchDomains) == 0 {
		return strings.Contains(alias, ".")
	}
	aliasLower := strings.ToLower(alias)
	for _, domain := range matchDomains {
		if aliasLower == domain || strings.HasSuffix(aliasLower, "."+domain) {
			return true
		}
	}
	return false
}
