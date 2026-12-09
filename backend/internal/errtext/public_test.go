package errtext

import "testing"

func TestPublic(t *testing.T) {
	for _, tc := range []struct{ message, want string }{
		{"Submission outcome unknown. Higgsfield MCP 未完成该工具调用。 Check this account’s Higgsfield history before starting another generation.",
			"Submission outcome unknown. 上游服务未完成该工具调用。 Check this account’s generation history before starting another generation."},
		{"Could not reach HIGGSFIELD MCP.", "Could not reach upstream."},
		{"GET https://api.higgsfield.ai/jobs/abc?token=example failed", "GET [upstream address] failed"},
		{"无法连接 mcp.higgsfield.ai", "无法连接 [upstream address]"},
		{"X-Higgsfield-Billing-Mode must be unlimited when supplied.", "The billing mode header must be unlimited when supplied."},
		{"quality must be a string", "quality must be a string"},
	} {
		if got := Public(tc.message); got != tc.want {
			t.Errorf("Public(%q) = %q, want %q", tc.message, got, tc.want)
		}
	}
}
