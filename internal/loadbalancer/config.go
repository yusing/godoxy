package loadbalancer

import (
	"time"

	strutils "github.com/yusing/goutils/strings"
)

type Config struct {
	Link           string         `json:"link"`
	Mode           Mode           `json:"mode"`
	Weight         int            `json:"weight"`
	Priority       int            `json:"priority,omitempty"`
	PreferLocal    bool           `json:"prefer_local,omitempty"`
	RetryOnConnect *bool          `json:"retry_on_connect,omitempty"`
	FailbackDelay  time.Duration  `json:"failback_delay,omitempty" swaggertype:"primitive,integer"`
	Sticky         bool           `json:"sticky"`
	StickyMaxAge   time.Duration  `json:"sticky_max_age"`
	Options        map[string]any `json:"options,omitempty"`
} // @name LoadBalancerConfig

type Mode string // @name LoadBalancerMode

const (
	ModeUnset         Mode = ""
	ModeRoundRobin    Mode = "roundrobin"
	ModeLeastConn     Mode = "leastconn"
	ModeIPHash        Mode = "iphash"
	ModeFailover      Mode = "failover"
	ModeLowestLatency Mode = "lowestlatency"
)

const StickyMaxAgeDefault = 1 * time.Hour

func (c *Config) RetryOnConnectEnabled() bool {
	if c == nil || c.RetryOnConnect == nil {
		return true
	}
	return *c.RetryOnConnect
}

func (mode *Mode) ValidateUpdate() bool {
	switch strutils.ToLowerNoSnake(string(*mode)) {
	case "":
		return true
	case string(ModeRoundRobin):
		*mode = ModeRoundRobin
		return true
	case string(ModeLeastConn):
		*mode = ModeLeastConn
		return true
	case string(ModeIPHash):
		*mode = ModeIPHash
		return true
	case string(ModeFailover):
		*mode = ModeFailover
		return true
	case string(ModeLowestLatency):
		*mode = ModeLowestLatency
		return true
	}
	*mode = ModeRoundRobin
	return false
}
