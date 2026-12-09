package service

import (
	"cmp"
	"net/http"
	"slices"
	"strings"
)

type accountLoadPage struct {
	Items         []accountRow `json:"items"`
	Page          int          `json:"page"`
	Limit         int          `json:"limit"`
	Total         int          `json:"total"`
	TotalAccounts int          `json:"total_accounts"`
	ReadyAccounts int          `json:"ready_accounts"`
	TotalActive   int          `json:"total_active"`
	PerAccount    int          `json:"per_account"`
	GlobalLimit   int          `json:"global_limit"`
}

// The load counters come from one SQLite aggregate query. Account identity
// and readiness come from the scheduler cache; paging makes no upstream requests.
func loadPage(rows []accountRow, active int, settings configView, query string, page, limit int) accountLoadPage {
	out := accountLoadPage{Page: page, Limit: limit, TotalAccounts: len(rows), TotalActive: active, PerAccount: settings.PerAccount, GlobalLimit: settings.Global}
	needle := strings.ToLower(strings.TrimSpace(query))
	matches := make([]accountRow, 0, len(rows))
	for _, r := range rows {
		if r.Enabled {
			out.ReadyAccounts++
		}
		if needle == "" || strings.Contains(strings.ToLower(r.ID), needle) || strings.Contains(strings.ToLower(r.Email), needle) || strings.Contains(strings.ToLower(r.Name), needle) {
			matches = append(matches, r)
		}
	}
	slices.SortFunc(matches, func(a, b accountRow) int {
		if a.Active != b.Active {
			return cmp.Compare(b.Active, a.Active)
		}
		if a.Enabled != b.Enabled {
			if a.Enabled {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	out.Total = len(matches)
	out.Page = min(page, max(1, (out.Total+limit-1)/limit))
	offset := (out.Page - 1) * limit
	out.Items = matches[offset:min(offset+limit, out.Total)]
	return out
}

func (c *console) accountLoads(w http.ResponseWriter, r *http.Request) {
	filter, err := parseFilter(r, "")
	if err != nil {
		apiError(w, 400, "invalid_filter", "账号查询或分页参数无效")
		return
	}
	if !r.URL.Query().Has("limit") {
		filter.Limit = 5
	}
	settings, err := c.settings(r.Context())
	if err != nil {
		c.respond(w, nil, err)
		return
	}
	accounts, active, err := c.accountRows(r.Context())
	if err != nil {
		c.respond(w, nil, err)
		return
	}
	result := loadPage(accounts, active, settings, filter.Search, filter.Page, filter.Limit)
	if pool, ok := c.g.poolProject(); ok && c.g.registry != nil {
		eligible, err := c.g.poolAccounts(r.Context(), pool)
		if err != nil {
			c.respond(w, nil, err)
			return
		}
		result.ReadyAccounts = len(eligible)
	}
	writeJSON(w, 200, result)
}
