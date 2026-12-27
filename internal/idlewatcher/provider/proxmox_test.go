package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	goproxmox "github.com/luthermonson/go-proxmox"
	"github.com/stretchr/testify/require"
	"github.com/yusing/godoxy/internal/proxmox"
	watcherEvents "github.com/yusing/godoxy/internal/watcher/events"
)

func TestProxmoxWatchRecoversFromTransientStatusError(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/nodes/pve/lxc/101/status/current" {
			http.NotFound(w, r)
			return
		}

		switch calls.Add(1) {
		case 1:
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
		case 2:
			_, _ = io.WriteString(w, `{"data":{"status":"running"}}`)
		default:
			_, _ = io.WriteString(w, `{"data":{"status":"stopped"}}`)
		}
	}))
	t.Cleanup(server.Close)

	client := proxmox.NewClient(server.URL, goproxmox.WithHTTPClient(server.Client()))
	provider := &ProxmoxProvider{
		Node:               proxmox.NewNode(client, "pve", "node/pve"),
		vmid:               101,
		lxcName:            "app",
		stateCheckInterval: time.Millisecond,
	}

	ctx, cancel := context.WithCancel(t.Context())
	eventCh, errCh := provider.Watch(ctx)

	select {
	case err, ok := <-errCh:
		require.True(t, ok, "error stream closed after a transient status failure")
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("Proxmox watcher did not report the transient status failure")
	}

	select {
	case event, ok := <-eventCh:
		require.True(t, ok, "event stream closed instead of retrying")
		require.Equal(t, watcherEvents.ActionContainerStop, event.Action)
		require.Equal(t, "101", event.ActorID)
		require.Equal(t, "app", event.ActorName)
	case <-time.After(time.Second):
		t.Fatal("Proxmox watcher did not recover after the transient status failure")
	}

	cancel()
	waitForProxmoxWatchStreamsToClose(t, eventCh, errCh)
}

type statusTransport func(*http.Request) (*http.Response, error)

func (f statusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestProxmoxWatchBacksOffUntilRecoveryAndStopsOnMissingLXC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var polls []time.Duration
		transport := statusTransport(func(r *http.Request) (*http.Response, error) {
			polls = append(polls, time.Since(start))
			code := http.StatusInternalServerError
			body := `{"message":"Configuration file 'nodes/pve/lxc/102.conf' does not exist"}`
			switch len(polls) {
			case 1, 2:
				// A failure mentioning a different guest must remain retryable.
			case 3:
				code = http.StatusOK
				body = `{"data":{"status":"running"}}`
			case 4:
				// The same error after a successful poll must surface again.
			default:
				body = `{"message":"Configuration file 'nodes/pve/lxc/101.conf' does not exist"}`
			}
			return &http.Response{
				StatusCode: code, Status: strconv.Itoa(code) + " " + http.StatusText(code),
				Body: io.NopCloser(strings.NewReader(body)), Request: r,
			}, nil
		})
		client := proxmox.NewClient("http://pve", goproxmox.WithHTTPClient(&http.Client{Transport: transport}))
		p := &ProxmoxProvider{Node: proxmox.NewNode(client, "pve", "node/pve"), vmid: 101, lxcName: "app"}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		events, errs := p.Watch(ctx)
		for range 2 {
			require.ErrorContains(t, <-errs, "102.conf")
		}
		event := <-events
		require.Equal(t, watcherEvents.ActionContainerDestroy, event.Action)
		require.Equal(t, "101", event.ActorID)
		require.Equal(t, "app", event.ActorName)
		_, ok := <-events
		require.False(t, ok)
		_, ok = <-errs
		require.False(t, ok)
		require.NoError(t, ctx.Err())
		require.Equal(t, []time.Duration{0, 2 * time.Second, 6 * time.Second, 7 * time.Second, 9 * time.Second}, polls)
	})
}

func waitForProxmoxWatchStreamsToClose(
	t *testing.T,
	eventCh <-chan watcherEvents.Event,
	errCh <-chan error,
) {
	t.Helper()

	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	for eventCh != nil || errCh != nil {
		select {
		case _, ok := <-eventCh:
			if !ok {
				eventCh = nil
			}
		case _, ok := <-errCh:
			if !ok {
				errCh = nil
			}
		case <-timeout.C:
			t.Fatal("Proxmox watcher streams did not close after cancellation")
		}
	}
}
