package service

import (
	"fmt"
	"testing"
)

func TestAccountLoadsManyAccounts(t *testing.T) {
	cfg := configView{PerAccount: 3, Global: 20}
	var rows []accountRow
	for i := range 137 {
		rows = append(rows, accountRow{ID: fmt.Sprintf("account-%03d", i), Enabled: true, Email: fmt.Sprintf("studio%d@example.test", i)})
	}
	rows[111].Active = 3
	rows[23].Active = 1
	p := loadPage(rows, 4, cfg, "", 1, 5)
	if p.Total != 137 || p.TotalActive != 4 || len(p.Items) != 5 || p.Items[0].ID != "account-111" || p.Items[1].ID != "account-023" {
		t.Fatalf("unexpected first page %+v", p)
	}
	p = loadPage(rows, 4, cfg, "StUdIo111@", 3, 5)
	if p.Total != 1 || p.TotalAccounts != 137 || p.Page != 1 || len(p.Items) != 1 || p.Items[0].Email != "studio111@example.test" {
		t.Fatalf("unexpected search %+v", p)
	}
	rows[111].Name = "Example User"
	p = loadPage(rows, 4, cfg, "eXaMpLe UsEr", 1, 5)
	if p.Total != 1 || len(p.Items) != 1 || p.Items[0].ID != "account-111" {
		t.Fatalf("unexpected name search %+v", p)
	}
	p = loadPage(rows, 4, cfg, "no matches", 2, 5)
	if p.Page != 1 || p.Items == nil || len(p.Items) != 0 {
		t.Fatalf("unexpected empty page %+v", p)
	}
}
