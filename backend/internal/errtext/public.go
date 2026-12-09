// Package errtext formats errors for API clients and the management console.
package errtext

import (
	"regexp"
	"strings"
)

var (
	providerURL           = regexp.MustCompile(`(?i)https?://[^\s<>"']*higgsfield[^\s<>"']*|(?:[a-z0-9-]+\.)*higgsfield\.[a-z]{2,}(?:[/:?#][^\s<>"']*)?`)
	providerBeforeChinese = regexp.MustCompile(`(?i)higgsfield(?:[ \t]+MCP)?[ \t]*([\p{Han}])`)
	providerName          = regexp.MustCompile(`(?i)higgsfield(?:[ \t]+MCP)?`)
)

// Public also handles errors saved by older gateways or relayed by older
// workers. Apply only to error text, never to model IDs or protocol fields.
func Public(message string) string {
	if !strings.Contains(strings.ToLower(message), "higgsfield") {
		return message
	}
	message = strings.ReplaceAll(message, "X-Higgsfield-Billing-Mode", "The billing mode header")
	message = strings.ReplaceAll(message, "this account’s Higgsfield history", "this account’s generation history")
	message = strings.ReplaceAll(message, "Check Higgsfield Assets", "Check the account's generation history")
	message = providerURL.ReplaceAllString(message, "[upstream address]")
	message = providerBeforeChinese.ReplaceAllString(message, "上游服务${1}")
	message = providerName.ReplaceAllString(message, "upstream")
	if rest, ok := strings.CutPrefix(message, "upstream "); ok {
		return "Upstream " + rest
	}
	return message
}
