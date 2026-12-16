package loadbalancer

import (
	"encoding/hex"
	"net/http"
	"strings"
	"time"
	"unsafe"

	"github.com/bytedance/gopkg/util/xxhash3"
	"github.com/yusing/godoxy/internal/types"
)

const stickyCookieName = "godoxy_lb_sticky"

func hashServerKey(key string) string {
	h := xxhash3.HashString(key)
	as8bytes := *(*[8]byte)(unsafe.Pointer(&h))
	return hex.EncodeToString(as8bytes[:])
}

// getStickyServer extracts the sticky session cookie and returns the corresponding server
func getStickyServer(r *http.Request, srvs []types.LoadBalancerServer) types.LoadBalancerServer {
	cookie, err := r.Cookie(stickyCookieName)
	if err != nil {
		return nil
	}

	serverKeyHash := cookie.Value
	for _, srv := range srvs {
		if hashServerKey(srv.Key()) == serverKeyHash {
			return srv
		}
	}
	return nil
}

// setStickyCookie sets a cookie to maintain sticky session with a specific server
func setStickyCookie(rw http.ResponseWriter, r *http.Request, srv types.LoadBalancerServer, maxAge time.Duration) {
	http.SetCookie(rw, &http.Cookie{
		Name:     stickyCookieName,
		Value:    hashServerKey(srv.Key()),
		Path:     "/",
		MaxAge:   int(maxAge.Seconds()),
		SameSite: http.SameSiteLaxMode,
		HttpOnly: true,
		Secure:   isSecure(r),
	})
}

func removeStickySetCookie(rw http.ResponseWriter) {
	cookies := rw.Header().Values("Set-Cookie")
	if len(cookies) == 0 {
		return
	}
	rw.Header().Del("Set-Cookie")
	for _, c := range cookies {
		if !strings.HasPrefix(c, stickyCookieName+"=") {
			rw.Header().Add("Set-Cookie", c)
		}
	}
}

func isSecure(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}
