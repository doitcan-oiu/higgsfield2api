package service

import (
	"net/http/httptest"
	"testing"
)

func TestPoolForwardsReadOnlyModelCatalog(t *testing.T) {
	for _, tc := range []struct {
		method, target string
		allowed        bool
	}{
		{"GET", "/internal/models", true},
		{"GET", "/internal/models?unlim=true", true},
		{"GET", "/internal/models?unlim=false", true},
		{"POST", "/internal/models", false},
		{"DELETE", "/internal/models", false},
		{"GET", "/internal/models/other", false},
		{"GET", "/internal/jobs/job-123", true},
		{"GET", "/internal/jobs/job-123/other", false},
	} {
		r := httptest.NewRequest(tc.method, tc.target, nil)
		if got := poolRoute(r.Method, r.URL.Path); got != tc.allowed {
			t.Errorf("%s %s: allowed=%v want=%v", tc.method, tc.target, got, tc.allowed)
		}
	}
}
