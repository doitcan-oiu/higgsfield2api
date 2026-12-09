package service

import "strings"

// Keep the supervisor's private route boundary testable on every host OS.
func poolRoute(method, path string) bool {
	switch method + " " + path {
	case "POST /internal/images", "POST /internal/jobs", "GET /internal/balance", "GET /internal/models", "GET /internal/account", "GET /internal/account/login", "POST /internal/account/login", "DELETE /internal/account/login", "POST /internal/account/login/callback", "POST /internal/account/workspace":
		return true
	}
	id, ok := strings.CutPrefix(path, "/internal/jobs/")
	return method == "GET" && ok && upstreamJobID.MatchString(id)
}
