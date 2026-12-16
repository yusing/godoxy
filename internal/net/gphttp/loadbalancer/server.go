package loadbalancer

import (
	"context"
	"net/http"
	"time"

	"github.com/yusing/godoxy/internal/health"
	idlewatcher "github.com/yusing/godoxy/internal/idlewatcher/runtime"
	nettypes "github.com/yusing/godoxy/internal/net/types"
	"github.com/yusing/godoxy/internal/types"
)

type server struct {
	name      string
	agentAddr string
	url       *nettypes.URL
	weight    int
	priority  int

	http.Handler `json:"-"`
	health.HealthMonitor
}

func NewServer(name, agentAddr string, url *nettypes.URL, weight, priority int, handler http.Handler, healthMon health.HealthMonitor) types.LoadBalancerServer {
	srv := &server{
		name:          name,
		agentAddr:     agentAddr,
		url:           url,
		weight:        weight,
		priority:      priority,
		Handler:       handler,
		HealthMonitor: healthMon,
	}
	return srv
}

func (srv *server) Name() string {
	return srv.name
}

func (srv *server) URL() *nettypes.URL {
	return srv.url
}

func (srv *server) Key() string {
	if srv.agentAddr != "" {
		return srv.agentAddr + "/" + srv.url.Host
	}
	return srv.url.Host
}

func (srv *server) Weight() int {
	return srv.weight
}

func (srv *server) SetWeight(weight int) {
	srv.weight = weight
}

func (srv *server) Priority() int {
	return srv.priority
}

func (srv *server) IsLocal() bool {
	return srv.agentAddr == ""
}

func (srv *server) AgentAddr() string {
	return srv.agentAddr
}

func (srv *server) Status() health.HealthStatus {
	if srv.HealthMonitor == nil {
		return health.StatusHealthy
	}
	return srv.HealthMonitor.Status()
}

func (srv *server) Latency() time.Duration {
	if srv.HealthMonitor == nil {
		return 0
	}
	return srv.HealthMonitor.Latency()
}

func (srv *server) String() string {
	return srv.name
}

func (srv *server) TryWake() error {
	waker, ok := srv.Handler.(idlewatcher.Waker)
	if ok {
		return waker.Wake(context.Background())
	}
	return nil
}
