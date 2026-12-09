package service

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// These claims are display metadata from the pinned OAuth token endpoint, as
// in the desktop client. They never establish authorization or billing access.
func mcpTokenProfile(token string) (name, email string) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ""
	}
	var claims struct {
		Name       string `json:"name"`
		GivenName  string `json:"given_name"`
		FamilyName string `json:"family_name"`
		Email      string `json:"email"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", ""
	}
	name = strings.TrimSpace(claims.Name)
	if name == "" {
		name = strings.TrimSpace(strings.TrimSpace(claims.GivenName) + " " + strings.TrimSpace(claims.FamilyName))
	}
	return name, strings.TrimSpace(claims.Email)
}

func (a *mcpAuth) profile() (name, email string) {
	a.diskMu.Lock()
	defer a.diskMu.Unlock()
	var tokens mcpTokens
	if a.file("credentials.json", &tokens) != nil {
		return "", ""
	}
	return tokens.Name, tokens.Email
}
