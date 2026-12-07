package config

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	gperr "github.com/yusing/goutils/errs"
	strutils "github.com/yusing/goutils/strings"
)

func TestLifecycleErrorsNeedNoCustomJSONMarshalers(t *testing.T) {
	_, issueMarshalsItself := any(ActivationIssue{}).(json.Marshaler)
	_, componentMarshalsItself := any(ComponentActivation{}).(json.Marshaler)
	require.False(t, issueMarshalsItself)
	require.False(t, componentMarshalsItself)

	sentinel := errors.New("activation failed")
	result := ReloadResult{
		Committed: true,
		Status:    RuntimeDegraded,
		Issues: []ActivationIssue{{
			Component: "provider",
			Err:       gperr.Wrap(sentinel),
		}},
		Metrics: ComponentActivation{
			Configured: true,
			Err:        gperr.Wrap(sentinel),
		},
	}

	encoded, err := strutils.MarshalJSON(result)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"error":"activation failed"`)
	require.ErrorIs(t, result.Issues[0].Err, sentinel)
	require.ErrorIs(t, result.Metrics.Err, sentinel)

	encoded, err = strutils.MarshalJSON(ComponentActivation{})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), `"error"`)
}

func TestReloadResultOK(t *testing.T) {
	tests := []struct {
		name   string
		result ReloadResult
		ok     bool
	}{
		{
			name:   "healthy committed runtime",
			result: ReloadResult{Committed: true, Status: RuntimeHealthy},
			ok:     true,
		},
		{
			name: "degraded committed runtime retains lifecycle diagnostics",
			result: ReloadResult{
				Committed: true,
				Status:    RuntimeDegraded,
				Issues: []ActivationIssue{{
					Component: "provider",
					Err:       gperr.New("agent not found"),
				}},
			},
			ok: true,
		},
		{
			name:   "failed runtime",
			result: ReloadResult{Committed: true, Status: RuntimeFailed},
		},
		{
			name:   "uncommitted runtime",
			result: ReloadResult{Status: RuntimeHealthy},
		},
		{
			name:   "malformed zero result",
			result: ReloadResult{},
		},
		{
			name:   "activating status fails closed",
			result: ReloadResult{Committed: true, Status: RuntimeActivating},
		},
		{
			name:   "stopping status fails closed",
			result: ReloadResult{Committed: true, Status: RuntimeStopping},
		},
		{
			name: "unrelated issue does not override healthy committed status",
			result: ReloadResult{
				Committed: true,
				Status:    RuntimeHealthy,
				Issues: []ActivationIssue{{
					Component: "diagnostics",
					Err:       gperr.New("historical diagnostic"),
				}},
			},
			ok: true,
		},
		{
			name:   "unknown future status fails closed",
			result: ReloadResult{Committed: true, Status: RuntimeStatus("future")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.ok, tt.result.OK())
		})
	}
}

func TestReloadResultIssueErrorPreservesIdentity(t *testing.T) {
	require.NoError(t, (ReloadResult{}).IssueError())

	first := errors.New("same message")
	unrelated := errors.New("same message")
	second := errors.New("future component failure")
	result := ReloadResult{Issues: []ActivationIssue{
		{Component: "first", Err: gperr.Wrap(first)},
		{Component: "empty"},
		{Component: "fatal", Fatal: true, Err: gperr.Wrap(second)},
	}}

	err := result.IssueError()
	require.ErrorIs(t, err, first)
	require.ErrorIs(t, err, second)
	require.NotErrorIs(t, err, unrelated)
}
