package service

import (
	"errors"
	"net/http"
	"regexp"
)

type UpstreamError struct {
	Status            int
	Message           string
	Uncertain         bool // A generation request may already have submitted a paid job.
	BeforeGeneration  bool `json:"before_generation,omitempty"`  // No generate tool was called.
	UnlimitedRejected bool `json:"unlimited_rejected,omitempty"` // The upstream declined the free-only generation.
}

func beforeGeneration(err error) error {
	preflight := UpstreamError{Status: http.StatusBadGateway, Message: "Higgsfield MCP 生成前检查失败。"}
	var e *UpstreamError
	if errors.As(err, &e) {
		preflight = *e
	}
	preflight.BeforeGeneration = true
	preflight.Uncertain = false
	return &preflight
}

const loginRequiredMessage = "The Higgsfield account needs to log in again."
const workspaceRequiredMessage = "Select a billing workspace for this Higgsfield account."

func (e *UpstreamError) Error() string { return e.Message }

var upstreamJobID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,255}$`)
