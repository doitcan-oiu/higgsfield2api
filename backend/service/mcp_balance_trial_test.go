package service

import "testing"

func TestBalanceFreeTrialInspection(t *testing.T) {
	for _, tc := range []struct {
		name, trial string
		verdict     string
		expiresAt   int64
		canPay      bool
	}{
		{"active", `{"status":"active","kind":"mcp_all_unlim","unlim_available":true,"unlim_remaining":null,"unlim_expires_at":"2099-01-01T00:00:00Z"}`, "true", 4070908800, false},
		{"trial ends first", `{"unlim_available":true,"unlim_expires_at":"2099-01-01T00:00:00Z","ends_at":"2000-01-01T00:00:00Z"}`, "false", 946684800, false},
		{"exhausted", `{"unlim_available":true,"unlim_remaining":0}`, "false", 0, false},
		{"ended without date", `{"status":"expired","unlim_available":false}`, "false", 0, false},
		{"started without grant", `{"kind":"mcp_all_unlim","status":"active","unlim_available":null}`, "", 0, false},
		{"no trial", `{"status":null,"kind":null,"eligible":true,"offered_kind":"mcp_all_unlim","unlim_available":false}`, "false", 0, true},
		{"offer only", `{"eligible":true,"offered_kind":"mcp_ultra_unlim"}`, "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := mcpFixture(t, "Ultra", "object")
			f.answers["balance"] = []string{`{"subscription_plan_type":"Ultra","free_trial":` + tc.trial + `}`}
			info, err := e.inspect(t.Context())
			if err != nil || info.TrialExpiresAt != tc.expiresAt || info.canPay() != tc.canPay || info.MCPTrial != (tc.verdict == "true") {
				t.Fatalf("unexpected account inspection: %+v, %v", info, err)
			}
			if tc.verdict == "" {
				if info.MCPUnlimAvailable != nil {
					t.Fatalf("unexpected Unlimited verdict: %v", *info.MCPUnlimAvailable)
				}
			} else if info.MCPUnlimAvailable == nil || *info.MCPUnlimAvailable != (tc.verdict == "true") {
				t.Fatalf("incorrect Unlimited verdict: %+v", info)
			}
		})
	}
}

func TestBalanceFreeTrialBillingWithModelCatalog(t *testing.T) {
	for _, tc := range []struct {
		name, balance, catalog string
		canSubmit              bool
	}{
		{"balance alone grants unlimited", `{"unlim_available":true}`, "", true},
		{"balance vetoes catalog", `{"kind":"mcp_all_unlim","unlim_available":false}`, `"unlim":{"available":true},`, false},
		{"catalog vetoes balance", `{"unlim_available":true}`, `"unlim":{"available":false},`, false},
		{"missing balance flag and exhausted counter", `{"kind":"mcp_all_unlim","unlim_remaining":0}`, `"unlim":{"available":true},`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := mcpFixture(t, "Ultra", "object")
			f.catalog = append(f.catalog, mcpTool{Name: "models_explore"})
			f.answers["balance"] = []string{`{"subscription_plan_type":"Ultra","free_trial":` + tc.balance + `}`}
			f.answers["models_explore"] = []string{
				`{` + tc.catalog + `"items":[{"id":"seedance_2_5","output_type":"video"}]}`, `{` + tc.catalog + `"items":[]}`,
			}
			unlimited, err := e.generationBilling(t.Context(), "seedance_2_5", "", "", false, true, false)
			if tc.canSubmit && (err != nil || !unlimited) || !tc.canSubmit && err == nil {
				t.Fatalf("unexpected billing: unlimited=%t err=%v", unlimited, err)
			}
		})
	}
}

func TestInvalidBalanceFreeTrialStopsBilling(t *testing.T) {
	for _, trial := range []string{
		`{"unlim_available":"yes"}`,
		`{"unlim_available":true,"unlim_expires_at":"unknown"}`,
	} {
		e, f := mcpFixture(t, "Ultra", "object")
		f.answers["balance"] = []string{`{"subscription_plan_type":"Ultra","free_trial":` + trial + `}`}
		if _, err := e.generationBilling(t.Context(), "seedance_2_5", "", "", false, true, false); err == nil {
			t.Fatalf("accepted malformed trial allowance: %s", trial)
		}
	}
}
