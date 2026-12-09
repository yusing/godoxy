package idlewatcher

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/rs/zerolog/log"
	"github.com/yusing/godoxy/internal/homepage/icons"
	iconfetch "github.com/yusing/godoxy/internal/homepage/icons/fetch"
	idlewatcher "github.com/yusing/godoxy/internal/idlewatcher/runtime"
	"github.com/yusing/godoxy/internal/net/gphttp"
	httputils "github.com/yusing/goutils/http"

	_ "unsafe"
)

// ServeHTTP implements http.Handler.
func (w *Watcher) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	shouldNext := w.wakeFromHTTP(rw, r)
	if !shouldNext {
		return
	}
	select {
	case <-r.Context().Done():
		return
	default:
		w.rp.ServeHTTP(rw, r)
	}
}

func (w *Watcher) handleWakeEventsSSE(rw http.ResponseWriter, r *http.Request) {
	// Set SSE headers
	rw.Header().Set("Content-Type", "text/event-stream")
	setNoStoreHeaders(rw.Header())
	rw.Header().Set("Connection", "keep-alive")
	rw.Header().Set("Access-Control-Allow-Origin", "*")
	rw.Header().Set("Access-Control-Allow-Headers", "Cache-Control")

	controller := http.NewResponseController(rw)
	ctx := r.Context()

	current, ch, cancel := w.events.SnapshotAndListen()
	defer cancel()

	// Send historical events first
	for _, evt := range current {
		select {
		case <-ctx.Done():
			return
		default:
			err := errors.Join(writeSSE(rw, evt), controller.Flush())
			if err != nil {
				log.Err(err).Msg("Failed to write SSE event")
				return
			}
		}
	}

	// Listen for new events and send them to client
	for {
		select {
		case evt := <-ch:
			err := errors.Join(writeSSE(rw, evt), controller.Flush())
			if err != nil {
				log.Err(err).Msg("Failed to write SSE event")
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func (w *Watcher) getFavIcon(ctx context.Context) (result iconfetch.Result, err error) {
	hp := w.route.HomepageItem()
	if hp.Icon != nil && hp.Icon.Source != icons.SourceRelative {
		result, err = iconfetch.FetchFavIconFromURL(ctx, hp.Icon)
	} else {
		result, err = iconfetch.FetchResultWithErrorf(http.StatusNotFound, "no icon found")
	}
	if result.StatusCode == 0 {
		if err != nil {
			result.StatusCode = http.StatusInternalServerError
		} else {
			result.StatusCode = http.StatusOK
		}
	}
	return result, err
}

func serveStaticContent(rw http.ResponseWriter, status int, contentType string, content []byte) {
	rw.Header().Set("Content-Type", contentType)
	rw.Header().Set("Content-Length", strconv.Itoa(len(content)))
	rw.WriteHeader(status)
	rw.Write(content)
}

func (w *Watcher) wakeFromHTTP(rw http.ResponseWriter, r *http.Request) (shouldNext bool) {
	// FindIcon scrapes through ServeHTTP. Do not treat that as user traffic:
	// GET / has no Accept header and would otherwise wake the container, and
	// a follow-up /favicon.ico would re-enter getFavIcon.
	if gphttp.IsNonUserRequest(r.Context()) {
		if w.ready() {
			return true
		}
		http.Error(rw, "service unavailable", http.StatusServiceUnavailable)
		return false
	}

	w.resetIdleTimer()

	// handle static files
	switch r.URL.Path {
	case idlewatcher.FavIconPath:
		if w.ready() {
			return true
		}
		setNoStoreHeaders(rw.Header())
		iconfetch.SetSecurityHeaders(rw.Header())
		result, err := w.getFavIcon(r.Context())
		if err != nil {
			http.Error(rw, http.StatusText(result.StatusCode), result.StatusCode)
			return false
		}
		serveStaticContent(rw, result.StatusCode, result.ContentType(), result.Icon)
		return false
	case idlewatcher.LoadingPageCSSPath:
		setNoStoreHeaders(rw.Header())
		serveStaticContent(rw, http.StatusOK, "text/css", cssBytes)
		return false
	case idlewatcher.LoadingPageJSPath:
		setNoStoreHeaders(rw.Header())
		serveStaticContent(rw, http.StatusOK, "application/javascript", jsBytes)
		return false
	case idlewatcher.WakeEventsPath:
		w.handleWakeEventsSSE(rw, r)
		return false
	}

	// Allow ready requests to proceed without joining an active wake operation.
	// This check occurs after serving static files because a container can become ready quickly;
	// otherwise, requests for assets may get a 404, leaving the user stuck on the loading screen.
	if w.ready() {
		return true
	}

	// Check if start endpoint is configured and request path matches
	if w.cfg.StartEndpoint != "" && r.URL.Path != w.cfg.StartEndpoint {
		http.Error(rw, "Forbidden: Container can only be started via configured start endpoint", http.StatusForbidden)
		return false
	}

	accept := httputils.GetAccept(r.Header)
	acceptHTML := (r.Method == http.MethodGet && accept.AcceptHTML() || r.RequestURI == "/" && accept.IsEmpty())

	if acceptHTML && !w.cfg.NoLoadingPage {
		w.wakeForLoadingPage()

		// Send the loading response before provider startup or dependency health waits complete.
		rw.Header().Set("Content-Type", "text/html; charset=utf-8")
		setNoStoreHeaders(rw.Header())
		rw.Header().Add("Connection", "close")
		_ = w.writeLoadingPage(rw)
		return false
	}

	// request cancelling should not abort wake
	// avoid partial wake state
	err := w.Wake(context.Background())
	if err != nil {
		log.Err(err).Msg("Failed to wake container")
		if !acceptHTML {
			http.Error(rw, "Failed to wake container", http.StatusInternalServerError)
			return false
		}
	}

	// send a continue response to prevent client wait-header timeout
	rw.WriteHeader(http.StatusContinue)
	ready := w.waitForReady(r.Context())
	if !ready {
		serveStaticContent(rw, http.StatusInternalServerError, "text/plain", []byte("Timeout waiting for container to become ready"))
		return false
	}
	return true
}

func (w *Watcher) wakeForLoadingPage() {
	// The browser opens the SSE stream after this handler returns. Remove a
	// terminal error before then so the new stream cannot replay the previous
	// attempt's result while the asynchronous retry is being scheduled. Keep
	// current-attempt progress intact when this request joins an active wake.
	w.clearTerminalEventHistory()
	w.startWake()
}
