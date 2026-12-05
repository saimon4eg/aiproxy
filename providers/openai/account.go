package openai

import (
	"context"
	"fmt"
	"time"
)

// GetAccountID returns the ChatGPT account the current tokens belong to.
// The subscription gateway requires it as a separate header on every request
// and rejects a request whose header does not match the bearer token.
func (c *Config) GetAccountID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.accountID
}

// RefreshAccessToken forces a token refresh. It is called when the gateway
// answers 401 even though the stored token has not expired by the clock: a
// revoked or rotated token looks valid until it is actually sent.
func (c *Config) RefreshAccessToken() error {
	c.mu.RLock()
	rt := c.refreshToken
	c.mu.RUnlock()
	if rt == "" {
		return fmt.Errorf("openai: no refresh token stored; sign in again")
	}

	client := makeAuthClient(c.Proxy)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	tr, err := doRefreshWithContext(ctx, client, rt)
	if err != nil {
		return fmt.Errorf("openai: token refresh failed: %w", err)
	}
	c.storeTokens(tr.AccessToken, tr.RefreshToken, tr.IDToken)
	return nil
}

// extractAccountID pulls chatgpt_account_id out of a token's claims. The id
// lives under the "https://api.openai.com/auth" claim in both the id token and
// the access token; the id token is checked first, the access token is the
// fallback for older stored credentials.
func extractAccountID(tokens ...string) string {
	for _, token := range tokens {
		if token == "" {
			continue
		}
		claims, err := ParseJWTPayload(token)
		if err != nil {
			continue
		}
		if id := accountIDFromClaims(claims); id != "" {
			return id
		}
	}
	return ""
}

func accountIDFromClaims(claims map[string]interface{}) string {
	authClaims, ok := claims["https://api.openai.com/auth"].(map[string]interface{})
	if !ok {
		return ""
	}
	id, _ := authClaims["chatgpt_account_id"].(string)
	return id
}
