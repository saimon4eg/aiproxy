package openai

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

// makeJWT builds an unsigned token with the given claims — signature is not
// verified anywhere in this package, only the payload is read.
func makeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	enc := base64.RawURLEncoding.EncodeToString(payload)
	return "header." + enc + ".signature"
}

func TestExtractAccountID(t *testing.T) {
	idToken := makeJWT(t, map[string]any{
		"email": "user@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-from-id-token",
			"chatgpt_plan_type":  "plus",
		},
	})

	if got := extractAccountID(idToken); got != "acct-from-id-token" {
		t.Fatalf("account id = %q, want acct-from-id-token", got)
	}

	// The id token is preferred, but a stored credential without one still
	// yields the account from the access token.
	accessToken := makeJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-from-access-token",
		},
	})
	if got := extractAccountID("", accessToken); got != "acct-from-access-token" {
		t.Fatalf("fallback account id = %q, want acct-from-access-token", got)
	}
	if got := extractAccountID(idToken, accessToken); got != "acct-from-id-token" {
		t.Fatalf("id token must win, got %q", got)
	}
}

func TestExtractAccountIDMissing(t *testing.T) {
	cases := map[string]string{
		"no tokens":       "",
		"not a jwt":       "garbage",
		"no auth claim":   makeJWT(t, map[string]any{"email": "user@example.com"}),
		"auth no acct":    makeJWT(t, map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_plan_type": "plus"}}),
		"auth wrong type": makeJWT(t, map[string]any{"https://api.openai.com/auth": "nope"}),
	}
	for name, token := range cases {
		if got := extractAccountID(token); got != "" {
			t.Errorf("%s: account id = %q, want empty", name, got)
		}
	}
}

func TestGetAccountIDFollowsStoredTokens(t *testing.T) {
	// Keep the written credential file out of the real config directory.
	t.Setenv("COPILOT2API_TOKEN_DIR", t.TempDir())

	c := NewConfig("")
	c.storeTokens("access-token-value", "refresh", makeJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-1"},
		"exp":                         9999999999,
	}))
	if got := c.GetAccountID(); got != "acct-1" {
		t.Fatalf("GetAccountID = %q, want acct-1", got)
	}
}
