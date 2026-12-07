package config

import (
	"errors"

	"github.com/yusing/godoxy/internal/routing"
	gperr "github.com/yusing/goutils/errs"
)

type RuntimeStatus string

const (
	RuntimeActivating RuntimeStatus = "activating"
	RuntimeHealthy    RuntimeStatus = "healthy"
	RuntimeDegraded   RuntimeStatus = "degraded"
	RuntimeFailed     RuntimeStatus = "failed"
	RuntimeStopping   RuntimeStatus = "stopping"
)

type ActivationIssue struct {
	Component string      `json:"component"`
	Subject   string      `json:"subject,omitempty"`
	Fatal     bool        `json:"fatal,omitempty"`
	Err       gperr.Error `json:"error"`
}

type ComponentActivation struct {
	Configured bool        `json:"configured"`
	Required   bool        `json:"required"`
	Ready      bool        `json:"ready"`
	Err        gperr.Error `json:"error,omitempty" extensions:"x-omitempty"`
}

type APIActivationReport struct {
	Main  ComponentActivation `json:"main"`
	Local ComponentActivation `json:"local"`
}

type ActivationReport struct {
	Providers routing.ProviderActivationReport `json:"providers"`
	API       APIActivationReport              `json:"api"`
	Metrics   ComponentActivation              `json:"metrics"`
}

type ReloadResult struct {
	Committed bool              `json:"committed"`
	Status    RuntimeStatus     `json:"status"`
	Issues    []ActivationIssue `json:"issues,omitempty"`
	ActivationReport
}

func (result ReloadResult) OK() bool {
	return result.Committed && (result.Status == RuntimeHealthy || result.Status == RuntimeDegraded)
}

// IssueError preserves all lifecycle error identities in one projection for
// logs, notifications, and process policy.
func (result ReloadResult) IssueError() error {
	errs := make([]error, 0, len(result.Issues))
	for _, issue := range result.Issues {
		if issue.Err != nil {
			errs = append(errs, issue.Err)
		}
	}
	return errors.Join(errs...)
}

type RuntimeSnapshot struct {
	Status     RuntimeStatus    `json:"status"`
	Activation ActivationReport `json:"activation"`
}
