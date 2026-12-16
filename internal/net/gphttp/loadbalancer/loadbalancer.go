package loadbalancer

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/yusing/godoxy/internal/health"
	idlewatcher "github.com/yusing/godoxy/internal/idlewatcher/runtime"
	lbconfig "github.com/yusing/godoxy/internal/loadbalancer"
	"github.com/yusing/godoxy/internal/types"
	gperr "github.com/yusing/goutils/errs"
	"github.com/yusing/goutils/events"
	"github.com/yusing/goutils/http/reverseproxy"
	"github.com/yusing/goutils/pool"
	"github.com/yusing/goutils/task"
)

// TODO: stats of each server.
// TODO: support weighted mode.
type (
	impl interface {
		OnAddServer(srv types.LoadBalancerServer)
		OnRemoveServer(srv types.LoadBalancerServer)
		ChooseServer(srvs types.LoadBalancerServers, r *http.Request) types.LoadBalancerServer
	}
	requestPreparer interface {
		PrepareRequest(rw http.ResponseWriter, r *http.Request) bool
	}
	serverServeWrapper interface {
		ServeServer(srv types.LoadBalancerServer, rw http.ResponseWriter, r *http.Request)
	}

	LoadBalancer struct {
		impl
		*lbconfig.Config

		task *task.Task

		pool   *pool.Pool[types.LoadBalancerServer]
		poolMu sync.Mutex

		memberConfigs map[string]lbconfig.Config

		sumWeight int
		startTime time.Time

		l zerolog.Logger
	}
)

const (
	maxWeight         int = 100
	maxConnectRetries int = 3
)

func New(cfg *lbconfig.Config) *LoadBalancer {
	initial := *cfg
	initial.Mode = lbconfig.ModeUnset
	lb := &LoadBalancer{
		Config:        &initial,
		pool:          pool.New[types.LoadBalancerServer]("loadbalancer."+cfg.Link, "loadbalancers"),
		memberConfigs: make(map[string]lbconfig.Config),
		l:             log.With().Str("name", cfg.Link).Logger(),
	}
	lb.UpdateConfigIfNeeded(cfg)
	return lb
}

// Start implements task.TaskStarter.
func (lb *LoadBalancer) Start(parent task.Parent) error {
	lb.startTime = time.Now()
	lb.task = parent.Subtask("loadbalancer."+lb.Link, true)
	lb.pool.SetEventHistory(events.FromCtx(parent.Context()))
	lb.task.OnCancel("cleanup", func() {
		if lb.impl != nil {
			for _, srv := range lb.pool.Iter {
				lb.impl.OnRemoveServer(srv)
			}
		}
		lb.task.Finish(nil)
	})
	return nil
}

// Task implements task.TaskStarter.
func (lb *LoadBalancer) Task() *task.Task {
	return lb.task
}

// Finish implements task.TaskFinisher.
func (lb *LoadBalancer) Finish(reason any) {
	lb.task.Finish(reason)
}

func (lb *LoadBalancer) updateImpl() {
	switch lb.Mode {
	case lbconfig.ModeUnset, lbconfig.ModeRoundRobin:
		lb.impl = lb.newRoundRobin()
	case lbconfig.ModeLeastConn:
		lb.impl = lb.newLeastConn()
	case lbconfig.ModeIPHash:
		lb.impl = lb.newIPHash()
	case lbconfig.ModeFailover:
		lb.impl = lb.newFailover()
	case lbconfig.ModeLowestLatency:
		lb.impl = lb.newLowestLatency()
	default: // should happen in test only
		lb.impl = lb.newRoundRobin()
	}
	for _, srv := range lb.pool.Iter {
		lb.impl.OnAddServer(srv)
	}
}

func (lb *LoadBalancer) UpdateConfigIfNeeded(cfg *lbconfig.Config) {
	if cfg != nil {
		lb.poolMu.Lock()
		defer lb.poolMu.Unlock()

		lb.Link = cfg.Link

		if lb.Mode == lbconfig.ModeUnset && cfg.Mode != lbconfig.ModeUnset {
			lb.Mode = cfg.Mode
			if !lb.Mode.ValidateUpdate() {
				lb.l.Error().Msgf("invalid mode %q, fallback to %q", cfg.Mode, lb.Mode)
			}
			lb.updateImpl()
		}

		if len(lb.Options) == 0 && len(cfg.Options) > 0 {
			lb.Options = cfg.Options
		}
		if !lb.Sticky && cfg.Sticky {
			lb.Sticky = true
		}
		if lb.StickyMaxAge == 0 && cfg.StickyMaxAge > 0 {
			lb.StickyMaxAge = cfg.StickyMaxAge
		}
		if lb.Sticky && lb.StickyMaxAge == 0 {
			lb.StickyMaxAge = lbconfig.StickyMaxAgeDefault
		}
		if !lb.PreferLocal && cfg.PreferLocal {
			lb.PreferLocal = true
		}
		if lb.RetryOnConnect == nil && cfg.RetryOnConnect != nil {
			v := *cfg.RetryOnConnect
			lb.RetryOnConnect = &v
		}
		if lb.FailbackDelay == 0 && cfg.FailbackDelay > 0 {
			lb.FailbackDelay = cfg.FailbackDelay
		}
	}

	if lb.impl == nil {
		lb.updateImpl()
	}
}

func (lb *LoadBalancer) AddServer(srv types.LoadBalancerServer) {
	lb.AddServerWithConfig(srv, nil)
}

func (lb *LoadBalancer) AddServerWithConfig(srv types.LoadBalancerServer, cfg *lbconfig.Config) {
	lb.poolMu.Lock()
	defer lb.poolMu.Unlock()

	if old, ok := lb.pool.Get(srv.Key()); ok { // FIXME: this should be a warning
		lb.sumWeight -= old.Weight()
		lb.impl.OnRemoveServer(old)
		lb.pool.Del(old)
	}
	lb.pool.Add(srv)
	lb.sumWeight += srv.Weight()
	if cfg != nil {
		cp := *cfg
		if cfg.RetryOnConnect != nil {
			v := *cfg.RetryOnConnect
			cp.RetryOnConnect = &v
		}
		lb.memberConfigs[srv.Key()] = cp
		lb.recomputeMemberConfigsLocked()
	}

	lb.rebalance()
	lb.impl.OnAddServer(srv)
}

func (lb *LoadBalancer) RemoveServer(srv types.LoadBalancerServer) {
	lb.poolMu.Lock()
	defer lb.poolMu.Unlock()

	if current, ok := lb.pool.Get(srv.Key()); !ok || current != srv {
		return
	}

	lb.pool.Del(srv)
	if _, ok := lb.memberConfigs[srv.Key()]; ok {
		delete(lb.memberConfigs, srv.Key())
		lb.recomputeMemberConfigsLocked()
	}

	lb.sumWeight -= srv.Weight()
	remaining := lb.rebalance()
	lb.impl.OnRemoveServer(srv)

	lb.l.Debug().
		Str("action", "remove").
		Str("server", srv.Name()).
		Msgf("%d servers left", remaining)

	if remaining == 0 {
		lb.task.Finish("no server left")
		return
	}
}

func (lb *LoadBalancer) recomputeMemberConfigsLocked() {
	if len(lb.memberConfigs) == 0 {
		return
	}
	keys := make([]string, 0, len(lb.memberConfigs))
	for k := range lb.memberConfigs {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var (
		preferLocal    bool
		retryOnConnect *bool
		failbackDelay  time.Duration
	)
	for _, k := range keys {
		cfg := lb.memberConfigs[k]
		if cfg.PreferLocal {
			preferLocal = true
		}
		if retryOnConnect == nil && cfg.RetryOnConnect != nil {
			v := *cfg.RetryOnConnect
			retryOnConnect = &v
		}
		if failbackDelay == 0 && cfg.FailbackDelay > 0 {
			failbackDelay = cfg.FailbackDelay
		}
	}
	lb.PreferLocal = preferLocal
	lb.RetryOnConnect = retryOnConnect
	lb.FailbackDelay = failbackDelay
}

func (lb *LoadBalancer) rebalance() (poolSize int) {
	// Pool.Size includes recently removed entries. Only live servers
	// take a share of the weight or keep the balancer running.
	for range lb.pool.Iter {
		poolSize++
	}
	if poolSize == 0 || lb.sumWeight == maxWeight {
		return
	}
	if lb.sumWeight == 0 { // distribute evenly
		weightEach := maxWeight / poolSize
		remainder := maxWeight % poolSize
		for _, srv := range lb.pool.Iter {
			w := weightEach
			if remainder > 0 {
				w++
				remainder--
			}
			srv.SetWeight(w)
			lb.sumWeight += w
		}
		return
	}

	// scale evenly
	scaleFactor := float64(maxWeight) / float64(lb.sumWeight)
	lb.sumWeight = 0

	for _, srv := range lb.pool.Iter {
		srv.SetWeight(int(float64(srv.Weight()) * scaleFactor))
		lb.sumWeight += srv.Weight()
	}

	delta := maxWeight - lb.sumWeight
	if delta == 0 {
		return
	}
	for _, srv := range lb.pool.Iter {
		if delta == 0 {
			break
		}
		if delta > 0 {
			srv.SetWeight(srv.Weight() + 1)
			lb.sumWeight++
			delta--
		} else {
			srv.SetWeight(srv.Weight() - 1)
			lb.sumWeight--
			delta++
		}
	}
	return poolSize
}

func (lb *LoadBalancer) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	allAvail := lb.availServers()
	if len(allAvail) == 0 {
		if tf, ok := lb.impl.(tierFilter); ok {
			tf.EligibleServers(nil)
		}
		http.Error(rw, "Service unavailable", http.StatusServiceUnavailable)
		return
	}

	srvs := allAvail
	if tf, ok := lb.impl.(tierFilter); ok {
		srvs = tf.EligibleServers(allAvail)
		if len(srvs) == 0 {
			http.Error(rw, "Service unavailable", http.StatusServiceUnavailable)
			return
		}
	}

	if r.URL.Path == idlewatcher.WakeEventsPath {
		var errs gperr.Group
		// wake only eligible servers (e.g., active failover tier)
		for _, srv := range srvs {
			errs.Go(func() error {
				err := srv.TryWake()
				if err != nil {
					return fmt.Errorf("failed to wake server %q: %w", srv.Name(), err)
				}
				return nil
			})
		}
		if err := errs.Wait().Error(); err != nil {
			lb.l.Warn().Err(err).Msg("failed to wake some servers")
		}
	}

	if prep, ok := lb.impl.(requestPreparer); ok {
		if !prep.PrepareRequest(rw, r) {
			return
		}
	}

	useSticky := lb.Sticky || isIdlewatcherRequest(r)
	maxAttempts := 1
	if lb.RetryOnConnectEnabled() && len(allAvail) > 1 {
		maxAttempts = min(len(allAvail), maxConnectRetries)
	}

	var bodyDetector *readDetectReader
	if maxAttempts > 1 && r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 {
		bodyDetector = &readDetectReader{ReadCloser: r.Body}
		r.Body = bodyDetector
	}

	remainingTier := srvs
	remainingAll := allAvail
	tried := make(map[string]struct{}, maxAttempts)

	for attempt := range maxAttempts {
		var (
			selectedServer    types.LoadBalancerServer
			wroteStickyCookie bool
		)

		if len(remainingTier) > 0 {
			if attempt == 0 && useSticky {
				selectedServer = getStickyServer(r, remainingTier)
			}
			if selectedServer == nil {
				selectedServer = lb.impl.ChooseServer(remainingTier, r)
				if selectedServer != nil && useSticky {
					setStickyCookie(rw, r, selectedServer, lb.StickyMaxAge)
					wroteStickyCookie = true
				}
			}
		} else if len(remainingAll) > 0 {
			selectedServer = chooseFallbackServer(remainingAll, lb.PreferLocal)
			if selectedServer != nil && useSticky {
				setStickyCookie(rw, r, selectedServer, lb.StickyMaxAge)
				wroteStickyCookie = true
			}
		}

		if selectedServer == nil {
			http.Error(rw, "Service unavailable", http.StatusServiceUnavailable)
			return
		}

		tried[selectedServer.Key()] = struct{}{}
		nextRemainingTier := excludeServers(remainingTier, tried)
		nextRemainingAll := excludeServers(remainingAll, tried)
		isFinal := attempt == maxAttempts-1 || (len(nextRemainingTier) == 0 && len(nextRemainingAll) == 0)

		attemptReq := r
		if maxAttempts > 1 {
			attemptReq = r.Clone(r.Context())
			attemptReq.Body = r.Body
		}
		attemptRW := rw
		var retryRW *retryResponseWriter
		shouldRetry := false
		if !isFinal {
			retryRW = newRetryResponseWriter(rw)
			attemptRW = retryRW
			attemptReq = attemptReq.WithContext(reverseproxy.WithOnTransportError(attemptReq.Context(), func(err error) bool {
				if isRetryableTransportError(err, r, bodyDetector) {
					retryRW.suppressed.Store(true)
					shouldRetry = true
					return true
				}
				return false
			}))
		}

		if wrapper, ok := lb.impl.(serverServeWrapper); ok {
			wrapper.ServeServer(selectedServer, attemptRW, attemptReq)
		} else {
			selectedServer.ServeHTTP(attemptRW, attemptReq)
		}

		if !shouldRetry {
			return
		}

		if wroteStickyCookie {
			removeStickySetCookie(rw)
		}
		if bodyDetector != nil && bodyDetector.read.Load() {
			if r.GetBody == nil {
				return
			}
			newBody, err := r.GetBody()
			if err != nil {
				return
			}
			bodyDetector = &readDetectReader{ReadCloser: newBody}
			r.Body = bodyDetector
		}

		remainingTier = nextRemainingTier
		remainingAll = nextRemainingAll
	}
}

// MarshalJSON implements health.HealthMonitor.
func (lb *LoadBalancer) MarshalJSON() ([]byte, error) {
	extra := make(map[string]any)
	for _, srv := range lb.pool.Iter {
		extra[srv.Key()] = srv
	}

	status, numHealthy, total := lb.status()

	return (&health.HealthJSONRepr{
		Name:    lb.Name(),
		Status:  status,
		Detail:  fmt.Sprintf("%d/%d servers are healthy", numHealthy, total),
		Started: lb.startTime,
		Uptime:  lb.Uptime(),
		Latency: lb.Latency(),
		Extra: &health.HealthExtra{
			Config: lb.Config,
			Pool:   extra,
		},
	}).MarshalJSON()
}

// Name implements health.HealthMonitor.
func (lb *LoadBalancer) Name() string {
	return lb.Link
}

// Status implements health.HealthMonitor.
func (lb *LoadBalancer) Status() health.HealthStatus {
	status, _, _ := lb.status()
	return status
}

// Detail implements health.HealthMonitor.
func (lb *LoadBalancer) Detail() string {
	_, numHealthy, total := lb.status()
	return fmt.Sprintf("%d/%d servers are healthy", numHealthy, total)
}

func (lb *LoadBalancer) status() (status health.HealthStatus, numHealthy, total int) {
	for _, srv := range lb.pool.Iter {
		total++
		if srv.Status().Good() {
			numHealthy++
		}
	}
	if total == 0 {
		return health.StatusUnknown, 0, 0
	}
	if numHealthy == 0 {
		return health.StatusUnhealthy, 0, total
	}
	return health.StatusHealthy, numHealthy, total
}

// Uptime implements health.HealthMonitor.
func (lb *LoadBalancer) Uptime() time.Duration {
	return time.Since(lb.startTime)
}

// Latency implements health.HealthMonitor.
func (lb *LoadBalancer) Latency() time.Duration {
	srvs := lb.availServers()
	if len(srvs) == 0 {
		return 0
	}
	if f, ok := lb.impl.(*failover); ok {
		srvs = f.activeTierServers(srvs)
	}
	var sum time.Duration
	var count int64
	for _, srv := range srvs {
		if lat := srv.Latency(); lat > 0 {
			sum += lat
			count++
		}
	}
	if count == 0 {
		return 0
	}
	return time.Duration(int64(sum) / count)
}

// String implements health.HealthMonitor.
func (lb *LoadBalancer) String() string {
	return lb.Name()
}

func (lb *LoadBalancer) availServers() []types.LoadBalancerServer {
	avail := make([]types.LoadBalancerServer, 0, lb.pool.Size())
	for _, srv := range lb.pool.Iter {
		if srv == nil {
			continue
		}
		if srv.Status().Good() {
			avail = append(avail, srv)
		}
	}
	return avail
}

type readDetectReader struct {
	io.ReadCloser

	read atomic.Bool
}

func (r *readDetectReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
		r.read.Store(true)
	}
	return n, err
}

func isRetryableTransportError(err error, r *http.Request, bodyDetector *readDetectReader) bool {
	if err == nil || r.Context().Err() != nil {
		return false
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		if bodyDetector == nil || !bodyDetector.read.Load() || r.GetBody != nil {
			return true
		}
		return false
	}

	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) {
		if !isIdempotentMethod(r.Method) {
			return false
		}
		if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 || r.GetBody != nil {
			return true
		}
	}

	return false
}

type retryResponseWriter struct {
	inner      http.ResponseWriter
	header     http.Header
	suppressed atomic.Bool
	committed  bool
}

func newRetryResponseWriter(inner http.ResponseWriter) *retryResponseWriter {
	return &retryResponseWriter{
		inner:  inner,
		header: make(http.Header),
	}
}

func (w *retryResponseWriter) Header() http.Header {
	if w.committed {
		return w.inner.Header()
	}
	return w.header
}

func (w *retryResponseWriter) commitHeaders() {
	if w.committed {
		return
	}
	dst := w.inner.Header()
	for k, vals := range w.header {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
	w.committed = true
}

func (w *retryResponseWriter) WriteHeader(code int) {
	if w.suppressed.Load() {
		return
	}
	w.commitHeaders()
	w.inner.WriteHeader(code)
}

func (w *retryResponseWriter) Write(p []byte) (int, error) {
	if w.suppressed.Load() {
		return len(p), nil
	}
	w.commitHeaders()
	return w.inner.Write(p)
}

func (w *retryResponseWriter) Flush() {
	if w.suppressed.Load() {
		return
	}
	w.commitHeaders()
	if f, ok := w.inner.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *retryResponseWriter) Unwrap() http.ResponseWriter {
	return w.inner
}

func isIdempotentMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace, http.MethodPut, http.MethodDelete:
		return true
	default:
		return false
	}
}

func excludeServers(srvs types.LoadBalancerServers, excluded map[string]struct{}) types.LoadBalancerServers {
	if len(srvs) == 0 {
		return nil
	}
	out := make(types.LoadBalancerServers, 0, len(srvs))
	for _, srv := range srvs {
		if _, skip := excluded[srv.Key()]; !skip {
			out = append(out, srv)
		}
	}
	return out
}

func chooseFallbackServer(srvs types.LoadBalancerServers, preferLocal bool) types.LoadBalancerServer {
	if len(srvs) == 0 {
		return nil
	}
	sorted := make(types.LoadBalancerServers, len(srvs))
	copy(sorted, srvs)
	slices.SortFunc(sorted, func(a, b types.LoadBalancerServer) int {
		if c := cmp.Compare(a.Priority(), b.Priority()); c != 0 {
			return c
		}
		if preferLocal && a.IsLocal() != b.IsLocal() {
			if a.IsLocal() {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Key(), b.Key())
	})
	return sorted[0]
}

// isIdlewatcherRequest checks if this is an idlewatcher-related request
func isIdlewatcherRequest(r *http.Request) bool {
	// Check for explicit idlewatcher paths
	if r.URL.Path == idlewatcher.WakeEventsPath ||
		r.URL.Path == idlewatcher.FavIconPath ||
		r.URL.Path == idlewatcher.LoadingPageCSSPath ||
		r.URL.Path == idlewatcher.LoadingPageJSPath {
		return true
	}

	return false
}
