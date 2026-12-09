package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

const billingModeHeader = "X-Higgsfield-Billing-Mode"

func unlimitedOnly(h http.Header) (bool, error) {
	values := h.Values(billingModeHeader)
	if len(values) == 0 {
		return false, nil
	}
	if len(values) == 1 && strings.EqualFold(strings.TrimSpace(values[0]), "unlimited") {
		return true, nil
	}
	return false, errors.New("X-Higgsfield-Billing-Mode must be unlimited when supplied.")
}

func (g *gateway) rejectUnavailableUnlimited(w http.ResponseWriter, r *http.Request, model string, err error) bool {
	if !errors.Is(err, errNoEligibleAccounts) && !errors.Is(err, ErrNoReadyAccounts) {
		return false
	}
	message := fmt.Sprintf("%s 的本次请求没有已就绪且支持所选 Unlimited 参数的账号，已在提交生成前停止。", model)
	if g.events != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
		defer cancel()
		if e := g.events.Record(ctx, "warn", "generation.unlimited_unavailable", message, "", ""); e != nil {
			log.Printf("record unlimited rejection: %v", e)
		}
	}
	w.Header().Set("x-should-retry", "false")
	apiError(w, http.StatusForbidden, "unlimited_unavailable", message)
	return true
}
