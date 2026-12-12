package provider

import (
	"context"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/common"
	config "github.com/yusing/godoxy/internal/config/types"
	"github.com/yusing/godoxy/internal/docker"
	"github.com/yusing/godoxy/internal/health"
	idlewatcher "github.com/yusing/godoxy/internal/idlewatcher/runtime"
	"github.com/yusing/godoxy/internal/route"
	"github.com/yusing/godoxy/internal/types"
	"github.com/yusing/goutils/task"
	expect "github.com/yusing/goutils/testing"
)

var dummyNames = []string{"/a"}

const (
	testIP       = "192.168.2.100"
	testDockerIP = "172.17.0.123"
)

func makeRoutes(cont *container.Summary, dockerHostIP ...string) route.Routes {
	var p DockerProvider
	var host string
	if len(dockerHostIP) > 0 {
		host = "tcp://" + dockerHostIP[0] + ":2375"
	} else {
		host = client.DefaultDockerHost
	}
	cont.ID = "test"
	p.name = "test"
	routes := expect.Must(p.routesFromContainerLabels(docker.FromDocker(context.Background(), cont, types.DockerProviderConfig{URL: host})))
	for _, r := range routes {
		_ = r.Validate()
	}
	return routes
}

type dockerDefaultsState struct {
	config.State
	cfg config.Config
}

func (s dockerDefaultsState) Value() *config.Config { return &s.cfg }

func TestDockerLabelsInheritConfiguredDefaults(t *testing.T) {
	parent := task.GetTestTask(t)
	state := dockerDefaultsState{}
	var window health.SilenceWindow
	require.NoError(t, window.Parse("02:00-04:00"))
	state.cfg.Defaults.HealthCheck = health.HealthCheckConfig{
		Interval: 31 * time.Second, Timeout: 7 * time.Second, Retries: 9,
		Silence: []health.SilenceWindow{window},
	}
	state.cfg.Defaults.Idlewatcher.Notify = &idlewatcher.IdlewatcherNotifyConfig{To: []string{"gotify"}}
	config.SetCtx(parent, state)
	c := docker.FromDocker(parent.Context(), &container.Summary{
		ID: "test", Names: dummyNames, State: "running",
		Labels: map[string]string{
			docker.LabelAliases:            "a",
			docker.LabelIdleTimeout:        "10m",
			"proxy.a.alias":                "a",
			"proxy.a.port":                 "8080",
			"proxy.b.port":                 "8081",
			"proxy.b.healthcheck.silence":  "[]",
			"proxy.c.port":                 "8082",
			"proxy.c.healthcheck.interval": "17s",
			"proxy.c.healthcheck.timeout":  "3s",
			"proxy.c.healthcheck.retries":  "2",
			"proxy.c.healthcheck.silence":  "23:00-01:00",
		},
	}, types.DockerProviderConfig{URL: client.DefaultDockerHost})
	var p DockerProvider
	routes, err := p.routesFromContainerLabels(c)
	require.NoError(t, err)
	require.Len(t, routes, 3)
	for alias, r := range routes {
		// Match provider preparation, which supplies the alias and config context.
		r.Alias = alias
		require.NoError(t, r.ValidateContext(parent.Context()))
		want := state.cfg.Defaults.HealthCheck
		if alias == "c" {
			want = health.HealthCheckConfig{Interval: 17 * time.Second, Timeout: 3 * time.Second, Retries: 2}
		}
		require.Equal(t, want.Interval, r.HealthCheck.Interval, alias)
		require.Equal(t, want.Timeout, r.HealthCheck.Timeout, alias)
		require.Equal(t, want.Retries, r.HealthCheck.Retries, alias)
		switch alias {
		case "a":
			require.Equal(t, state.cfg.Defaults.HealthCheck.Silence, r.HealthCheck.Silence)
		case "b":
			require.NotNil(t, r.HealthCheck.Silence)
			require.Empty(t, r.HealthCheck.Silence)
		case "c":
			require.Len(t, r.HealthCheck.Silence, 1)
			require.Equal(t, "23:00-01:00", r.HealthCheck.Silence[0].String())
		}
		require.NotNil(t, r.Idlewatcher, alias)
		require.Equal(t, state.cfg.Defaults.Idlewatcher.Notify, r.Idlewatcher.Notify, alias)
	}
}

func TestExplicitOnly(t *testing.T) {
	p := NewDockerProvider("a!", types.DockerProviderConfig{})
	expect.True(t, p.IsExplicitOnly())
}

func TestApplyLabel(t *testing.T) {
	middlewaresExpect := map[string]map[string]any{
		"request": {
			"set_headers": map[string]any{
				"X-Header": "value1",
			},
			"add_headers": map[string]any{
				"X-Header2": "value2",
			},
		},
	}
	entries := makeRoutes(&container.Summary{
		Names: dummyNames,
		Labels: map[string]string{
			docker.LabelAliases:     "a,b",
			docker.LabelIdleTimeout: "10s",
			docker.LabelStopMethod:  "stop",
			docker.LabelStopSignal:  "SIGTERM",
			docker.LabelStopTimeout: "1h",
			docker.LabelWakeTimeout: "10s",
			"proxy.*.no_tls_verify": "true",
			"proxy.*.scheme":        "https",
			"proxy.*.host":          "app",
			"proxy.*.port":          "4567",
			"proxy.a.middlewares.request.set_headers.X-Header":  "value1",
			"proxy.a.middlewares.request.add_headers.X-Header2": "value2",
			"proxy.a.homepage.show":                             "true",
			"proxy.a.homepage.icon":                             "@selfhst/adguard-home.png",
			"proxy.a.healthcheck.path":                          "/ping",
			"proxy.a.healthcheck.interval":                      "10s",
		},
	})

	a, ok := entries["a"]
	expect.True(t, ok)
	b, ok := entries["b"]
	expect.True(t, ok)

	expect.Equal(t, a.Scheme, route.SchemeHTTPS)
	expect.Equal(t, b.Scheme, route.SchemeHTTPS)

	expect.Equal(t, a.Host, "app")
	expect.Equal(t, b.Host, "app")

	expect.Equal(t, a.Port.Proxy, 4567)
	expect.Equal(t, b.Port.Proxy, 4567)

	expect.True(t, a.NoTLSVerify)
	expect.True(t, b.NoTLSVerify)

	expect.Equal(t, a.Middlewares, middlewaresExpect)
	expect.Equal(t, len(b.Middlewares), 0)

	expect.NotNil(t, a.Container)
	expect.NotNil(t, b.Container)
	expect.NotNil(t, a.Container.IdlewatcherConfig)
	expect.NotNil(t, b.Container.IdlewatcherConfig)

	expect.Equal(t, a.Container.IdlewatcherConfig.IdleTimeout, 10*time.Second)
	expect.Equal(t, b.Container.IdlewatcherConfig.IdleTimeout, 10*time.Second)
	expect.Equal(t, a.Container.IdlewatcherConfig.StopTimeout, time.Hour)
	expect.Equal(t, b.Container.IdlewatcherConfig.StopTimeout, time.Hour)
	expect.Equal(t, a.Container.IdlewatcherConfig.StopMethod, "stop")
	expect.Equal(t, b.Container.IdlewatcherConfig.StopMethod, "stop")
	expect.Equal(t, a.Container.IdlewatcherConfig.WakeTimeout, 10*time.Second)
	expect.Equal(t, b.Container.IdlewatcherConfig.WakeTimeout, 10*time.Second)
	expect.Equal(t, a.Container.IdlewatcherConfig.StopSignal, "SIGTERM")
	expect.Equal(t, b.Container.IdlewatcherConfig.StopSignal, "SIGTERM")

	expect.Equal(t, a.Homepage.Show, true)
	expect.Equal(t, a.Homepage.Icon.Extra.FileType, "png")
	expect.Equal(t, a.Homepage.Icon.Extra.Ref, "adguard-home")

	expect.Equal(t, a.HealthCheck.Path, "/ping")
	expect.Equal(t, a.HealthCheck.Interval, 10*time.Second)
}

// withGlobalOIDC configures global OIDC for the duration of the test. A
// route-local `middlewares.oidc` entry compiles only when the global settings
// supply the issuer and credentials it does not carry itself, which is the
// setup a bypass overlay is written for.
func withGlobalOIDC(t *testing.T) {
	t.Helper()

	issuerURL, clientID := common.OIDCIssuerURL, common.OIDCClientID
	clientSecret, allowedUsers := common.OIDCClientSecret, common.OIDCAllowedUsers
	t.Cleanup(func() {
		common.OIDCIssuerURL, common.OIDCClientID = issuerURL, clientID
		common.OIDCClientSecret, common.OIDCAllowedUsers = clientSecret, allowedUsers
	})

	common.OIDCIssuerURL = "https://auth.example.com"
	common.OIDCClientID = "test-client-id"
	common.OIDCClientSecret = "test-client-secret"
	common.OIDCAllowedUsers = []string{"user@example.com"}
}

func TestApplyLabelParsesMiddlewareBypassOverlay(t *testing.T) {
	withGlobalOIDC(t)

	entries := makeRoutes(&container.Summary{
		Names: dummyNames,
		Labels: map[string]string{
			docker.LabelAliases:               "a",
			"proxy.a.scheme":                  "http",
			"proxy.a.port":                    "4567",
			"proxy.a.middlewares.oidc.bypass": "\n- path glob(/public/*)\n- path /health"[1:],
		},
	})

	a, ok := entries["a"]
	expect.True(t, ok)
	expect.Equal(t, a.Middlewares, map[string]map[string]any{
		"oidc": {
			"bypass": "- path glob(/public/*)\n- path /health",
		},
	})
}

func TestApplyLabelWithMixedObjectAndFlatMiddlewareFields(t *testing.T) {
	withGlobalOIDC(t)

	entries := makeRoutes(&container.Summary{
		Names: dummyNames,
		State: "running",
		Labels: map[string]string{
			"proxy.universal.port":                      "8080",
			"proxy.universal.middlewares.oidc":          "allowed_groups: [everyone]",
			"proxy.universal.middlewares.oidc.bypass":   "- path glob(/geheimenvan/*)",
			"proxy.universal.middlewares.oidc.priority": "5",
		},
	})

	universal, ok := entries["universal"]
	expect.True(t, ok)
	expect.Equal(t, universal.Port.Proxy, 8080)

	oidc, ok := universal.Middlewares["oidc"]
	expect.True(t, ok)

	allowedGroups, ok := oidc["allowed_groups"].([]any)
	expect.True(t, ok)
	expect.Equal(t, allowedGroups, []any{"everyone"})

	bypass, ok := oidc["bypass"].(string)
	expect.True(t, ok)
	expect.Equal(t, bypass, "- path glob(/geheimenvan/*)")

	priority, ok := oidc["priority"].(string)
	expect.True(t, ok)
	expect.Equal(t, priority, "5")
}

func TestApplyLabelWithAlias(t *testing.T) {
	entries := makeRoutes(&container.Summary{
		Names: dummyNames,
		State: "running",
		Labels: map[string]string{
			docker.LabelAliases:     "a,b,c",
			"proxy.a.no_tls_verify": "true",
			"proxy.a.port":          "3333",
			"proxy.b.port":          "1234",
			"proxy.c.scheme":        "https",
		},
	})
	a, ok := entries["a"]
	expect.True(t, ok)
	b, ok := entries["b"]
	expect.True(t, ok)
	c, ok := entries["c"]
	expect.True(t, ok)

	expect.Equal(t, a.Scheme, route.SchemeHTTP)
	expect.Equal(t, a.Port.Proxy, 3333)
	expect.Equal(t, a.NoTLSVerify, true)
	expect.Equal(t, b.Scheme, route.SchemeHTTP)
	expect.Equal(t, b.Port.Proxy, 1234)
	expect.Equal(t, c.Scheme, route.SchemeHTTPS)
}

func TestApplyLabelWithRef(t *testing.T) {
	entries := makeRoutes(&container.Summary{
		Names: dummyNames,
		State: "running",
		Labels: map[string]string{
			docker.LabelAliases: "a,b,c",
			"proxy.#1.host":     "localhost",
			"proxy.#1.port":     "4444",
			"proxy.#2.port":     "9999",
			"proxy.#3.port":     "1111",
			"proxy.#3.scheme":   "https",
		},
	})
	a, ok := entries["a"]
	expect.True(t, ok)
	b, ok := entries["b"]
	expect.True(t, ok)
	c, ok := entries["c"]
	expect.True(t, ok)

	expect.Equal(t, a.Scheme, route.SchemeHTTP)
	expect.Equal(t, a.Host, "localhost")
	expect.Equal(t, a.Port.Proxy, 4444)
	expect.Equal(t, b.Port.Proxy, 9999)
	expect.Equal(t, c.Scheme, route.SchemeHTTPS)
	expect.Equal(t, c.Port.Proxy, 1111)
}

func TestApplyLabelWithScalarShortcuts(t *testing.T) {
	entries := makeRoutes(&container.Summary{
		Names: dummyNames,
		State: "running",
		Labels: map[string]string{
			docker.LabelAliases:      "a,b,c",
			"proxy.ports":            "4444, 9999,443:1111",
			"proxy.protos":           "http, https,tcp",
			"proxy.hosts":            "app-a, app-b, app-c",
			"proxy.no_tls_verifies":  "false, true, true",
			"proxy.tls_terminations": "false, false, true",
		},
	})
	a, ok := entries["a"]
	expect.True(t, ok)
	b, ok := entries["b"]
	expect.True(t, ok)
	c, ok := entries["c"]
	expect.True(t, ok)

	expect.Equal(t, a.Port.Proxy, 4444)
	expect.Equal(t, b.Port.Proxy, 9999)
	expect.Equal(t, c.Port.Proxy, 1111)
	expect.Equal(t, a.Scheme, route.SchemeHTTP)
	expect.Equal(t, b.Scheme, route.SchemeHTTPS)
	expect.Equal(t, c.Scheme, route.SchemeTCP)
	expect.Equal(t, a.Host, "app-a")
	expect.Equal(t, b.Host, "app-b")
	expect.Equal(t, c.Host, "app-c")
	expect.Equal(t, a.NoTLSVerify, false)
	expect.Equal(t, b.NoTLSVerify, true)
	expect.Equal(t, c.NoTLSVerify, true)
	expect.Equal(t, a.TLSTermination, false)
	expect.Equal(t, b.TLSTermination, false)
	expect.Equal(t, c.TLSTermination, true)
}

func TestApplyLabelWithRefH2C(t *testing.T) {
	entries := makeRoutes(&container.Summary{
		Names: []string{"/netbird-server"},
		State: "running",
		NetworkSettings: &container.NetworkSettingsSummary{
			Networks: map[string]*network.EndpointSettings{
				"network": {
					IPAddress: testDockerIP,
				},
			},
		},
		Labels: map[string]string{
			docker.LabelAliases: "netbird-api, netbird-grpc",
			"proxy.#1.port":     "80",
			"proxy.#1.scheme":   "http",
			"proxy.#2.port":     "80",
			"proxy.#2.scheme":   "h2c",
		},
	})
	api, ok := entries["netbird-api"]
	expect.True(t, ok)
	grpc, ok := entries["netbird-grpc"]
	expect.True(t, ok)

	expect.Equal(t, api.Scheme, route.SchemeHTTP)
	expect.Equal(t, grpc.Scheme, route.SchemeH2C)
	expect.NoError(t, grpc.Validate())
	expect.Equal(t, grpc.TargetURL().Scheme, "h2c")
}

func TestApplyLabelWithRefIndexError(t *testing.T) {
	c := docker.FromDocker(t.Context(), &container.Summary{
		Names: dummyNames,
		State: "running",
		Labels: map[string]string{
			docker.LabelAliases: "a,b",
			"proxy.#1.host":     "localhost",
			"proxy.*.port":      "4444",
			"proxy.#4.scheme":   "https",
		},
	}, types.DockerProviderConfig{})
	var p DockerProvider
	_, err := p.routesFromContainerLabels(c)
	expect.ErrorIs(t, ErrAliasRefIndexOutOfRange, err)

	c = docker.FromDocker(t.Context(), &container.Summary{
		Names: dummyNames,
		State: "running",
		Labels: map[string]string{
			docker.LabelAliases: "a,b",
			"proxy.#0.host":     "localhost",
		},
	}, types.DockerProviderConfig{})
	_, err = p.routesFromContainerLabels(c)
	expect.ErrorIs(t, ErrAliasRefIndexOutOfRange, err)
}

func TestDynamicAliases(t *testing.T) {
	c := &container.Summary{
		Names: []string{"app1"},
		State: "running",
		Labels: map[string]string{
			"proxy.app1.port":         "1234",
			"proxy.app1_backend.port": "5678",
		},
	}

	entries := makeRoutes(c)

	r, ok := entries["app1"]
	expect.True(t, ok)
	expect.Equal(t, r.Scheme, route.SchemeHTTP)
	expect.Equal(t, r.Port.Proxy, 1234)

	r, ok = entries["app1_backend"]
	expect.True(t, ok)
	expect.Equal(t, r.Scheme, route.SchemeHTTP)
	expect.Equal(t, r.Port.Proxy, 5678)
}

func TestDisableHealthCheckKeepsDockerHealthMonitoring(t *testing.T) {
	c := &container.Summary{
		Names:  dummyNames,
		State:  "running",
		Status: "Up 10 seconds (healthy)",
		Labels: map[string]string{
			"proxy.a.healthcheck.disable": "true",
			"proxy.a.port":                "1234",
		},
	}
	r, ok := makeRoutes(c)["a"]
	expect.True(t, ok)
	expect.True(t, r.UseHealthCheck())
	expect.True(t, r.HealthCheck.Disable)
}

func TestDisableHealthCheckWithoutDockerHealthDisablesMonitoring(t *testing.T) {
	c := &container.Summary{
		Names: dummyNames,
		State: "running",
		Labels: map[string]string{
			"proxy.a.healthcheck.disable": "true",
			"proxy.a.port":                "1234",
		},
	}
	r, ok := makeRoutes(c)["a"]
	expect.True(t, ok)
	expect.False(t, r.UseHealthCheck())
}

func TestPublicIPLocalhost(t *testing.T) {
	c := &container.Summary{Names: dummyNames, State: "running"}
	r, ok := makeRoutes(c)["a"]
	expect.True(t, ok)
	expect.Equal(t, r.Container.PublicHostname, "127.0.0.1")
	expect.Equal(t, r.Host, r.Container.PublicHostname)
}

func TestNoPortExcludedDockerRouteDisablesHealthCheck(t *testing.T) {
	c := &container.Summary{Names: dummyNames, State: "running"}
	r, ok := makeRoutes(c)["a"]
	expect.True(t, ok)
	expect.True(t, r.ShouldExclude())
	expect.False(t, r.UseHealthCheck())
}

func TestStoppedIdlewatcherRouteRemainsVisibleWithoutDockerNetworkOrPorts(t *testing.T) {
	c := &container.Summary{
		Names: dummyNames,
		State: "exited",
		Labels: map[string]string{
			docker.LabelIdleTimeout: "10m",
		},
	}

	r, ok := makeRoutes(c)["a"]
	expect.True(t, ok)
	expect.True(t, r.UseIdleWatcher())
	expect.False(t, r.ShouldExclude())
	expect.True(t, r.Homepage.Show)
}

func TestPublicIPRemote(t *testing.T) {
	c := &container.Summary{Names: dummyNames, State: "running"}
	raw, ok := makeRoutes(c, testIP)["a"]
	expect.True(t, ok)
	expect.Equal(t, raw.Container.PublicHostname, testIP)
	expect.Equal(t, raw.Host, raw.Container.PublicHostname)
}

func TestPrivateIPLocalhost(t *testing.T) {
	c := &container.Summary{
		Names: dummyNames,
		NetworkSettings: &container.NetworkSettingsSummary{
			Networks: map[string]*network.EndpointSettings{
				"network": {
					IPAddress: testDockerIP,
				},
			},
		},
	}
	r, ok := makeRoutes(c)["a"]
	expect.True(t, ok)
	expect.Equal(t, r.Container.PrivateHostname, testDockerIP)
	expect.Equal(t, r.Host, r.Container.PrivateHostname)
}

func TestPrivateIPRemote(t *testing.T) {
	c := &container.Summary{
		Names: dummyNames,
		State: "running",
		NetworkSettings: &container.NetworkSettingsSummary{
			Networks: map[string]*network.EndpointSettings{
				"network": {
					IPAddress: testDockerIP,
				},
			},
		},
	}
	r, ok := makeRoutes(c, testIP)["a"]
	expect.True(t, ok)
	expect.Equal(t, r.Container.PrivateHostname, "")
	expect.Equal(t, r.Container.PublicHostname, testIP)
	expect.Equal(t, r.Host, r.Container.PublicHostname)
}

func TestStreamDefaultValues(t *testing.T) {
	privPort := uint16(1234)
	pubPort := uint16(4567)
	cont := &container.Summary{
		Names: []string{"a"},
		State: "running",
		NetworkSettings: &container.NetworkSettingsSummary{
			Networks: map[string]*network.EndpointSettings{
				"network": {
					IPAddress: testDockerIP,
				},
			},
		},
		Ports: []container.Port{
			{Type: "udp", PrivatePort: privPort, PublicPort: pubPort},
		},
	}

	t.Run("local", func(t *testing.T) {
		r, ok := makeRoutes(cont)["a"]
		expect.True(t, ok)
		expect.NoError(t, r.Validate())
		expect.Equal(t, r.Scheme, route.SchemeUDP)
		expect.Equal(t, r.TargetURL().Hostname(), testDockerIP)
		expect.Equal(t, r.Port.Listening, 0)
		expect.Equal(t, r.Port.Proxy, int(privPort))
	})

	t.Run("remote", func(t *testing.T) {
		r, ok := makeRoutes(cont, testIP)["a"]
		expect.True(t, ok)
		expect.NoError(t, r.Validate())
		expect.Equal(t, r.Scheme, route.SchemeUDP)
		expect.Equal(t, r.TargetURL().Hostname(), testIP)
		expect.Equal(t, r.Port.Listening, 0)
		expect.Equal(t, r.Port.Proxy, int(pubPort))
	})
}

func TestExplicitExclude(t *testing.T) {
	r, ok := makeRoutes(&container.Summary{
		Names: dummyNames,
		Labels: map[string]string{
			docker.LabelAliases:     "a",
			docker.LabelExclude:     "true",
			"proxy.a.no_tls_verify": "true",
		},
	}, "")["a"]
	expect.True(t, ok)
	expect.True(t, r.ShouldExclude())
}

func TestExcludeModes(t *testing.T) {
	t.Run("proxy preserves health monitoring", func(t *testing.T) {
		r, ok := makeRoutes(&container.Summary{
			Names: dummyNames,
			State: "running",
			Labels: map[string]string{
				docker.LabelExclude: "proxy",
				"proxy.a.port":      "1234",
			},
		})["a"]
		expect.True(t, ok)
		expect.True(t, r.ShouldExclude())
		expect.False(t, r.HealthCheck.Disable)
		expect.True(t, r.UseHealthCheck())
	})

	t.Run("healthcheck applies to every alias", func(t *testing.T) {
		routes := makeRoutes(&container.Summary{
			Names: dummyNames,
			State: "running",
			Labels: map[string]string{
				docker.LabelAliases:                 "a,b",
				docker.LabelExclude:                 "healthcheck",
				"proxy.a.healthcheck.disable":       "false",
				"proxy.dynamic.healthcheck.disable": "false",
				"proxy.a.port":                      "1234",
				"proxy.b.port":                      "1234",
				"proxy.dynamic.port":                "1234",
				"proxy.dynamic.no_tls_verify":       "true",
			},
		})

		for _, alias := range []string{"a", "b", "dynamic"} {
			r, ok := routes[alias]
			expect.True(t, ok)
			expect.False(t, r.ShouldExclude())
			expect.True(t, r.HealthCheck.Disable)
			expect.False(t, r.UseHealthCheck())
		}
	})

	t.Run("all excludes proxy and fallback healthcheck", func(t *testing.T) {
		r, ok := makeRoutes(&container.Summary{
			Names: dummyNames,
			State: "running",
			Labels: map[string]string{
				docker.LabelExclude: "all",
				"proxy.a.port":      "1234",
			},
		})["a"]
		expect.True(t, ok)
		expect.True(t, r.ShouldExclude())
		expect.True(t, r.HealthCheck.Disable)
		expect.False(t, r.UseHealthCheck())
	})

	t.Run("docker healthcheck remains enabled", func(t *testing.T) {
		r, ok := makeRoutes(&container.Summary{
			Names:  dummyNames,
			State:  "running",
			Status: "Up 10 seconds (healthy)",
			Labels: map[string]string{
				docker.LabelExclude: "healthcheck",
				"proxy.a.port":      "1234",
			},
		})["a"]
		expect.True(t, ok)
		expect.True(t, r.HealthCheck.Disable)
		expect.True(t, r.UseHealthCheck())
	})
}

func TestImplicitExcludeDatabase(t *testing.T) {
	t.Run("mount path detection", func(t *testing.T) {
		r, ok := makeRoutes(&container.Summary{
			Names: dummyNames,
			Mounts: []container.MountPoint{
				{Destination: "/var/lib/postgresql/data"},
			},
		})["a"]
		expect.True(t, ok)
		expect.True(t, r.ShouldExclude())
	})
	t.Run("exposed port detection", func(t *testing.T) {
		r, ok := makeRoutes(&container.Summary{
			Names: dummyNames,
			Ports: []container.Port{
				{Type: "tcp", PrivatePort: 5432, PublicPort: 5432},
			},
		})["a"]
		expect.True(t, ok)
		expect.True(t, r.ShouldExclude())
	})
}

func TestWildcardLoadBalanceObject(t *testing.T) {
	c := docker.FromDocker(t.Context(), &container.Summary{
		Names: []string{"/whoami"},
		State: "running",
		Labels: map[string]string{
			"proxy.aliases":        "first,second",
			"proxy.*.load_balance": "link: whoami\nmode: round_robin\nsticky: true\nsticky_max_age: 2h\n",
		},
	}, types.DockerProviderConfig{})
	routes, err := new(DockerProvider).routesFromContainerLabels(c)
	require.NoError(t, err)
	require.Len(t, routes, 2)
	for _, r := range routes {
		require.True(t, r.UseLoadBalance())
		require.Equal(t, "whoami", r.LoadBalance.Link)
		require.True(t, r.LoadBalance.Sticky)
		require.Equal(t, 2*time.Hour, r.LoadBalance.StickyMaxAge)
	}
}
