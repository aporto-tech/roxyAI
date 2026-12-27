package executor

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/dialogaccount"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Verify the credential on the final wire request, including every attempt
// after a credential refresh. A synthetic or cached account_uuid is not proof.
func (e *ClaudeExecutor) checkDialogAccount(req *http.Request, auth *cliproxyauth.Auth) error {
	expected := dialogaccount.Expected(req.Context())
	if expected == "" {
		return nil
	}
	unavailable := statusErr{code: http.StatusServiceUnavailable, msg: "dialog_owner_unavailable"}
	token, _ := claudeCreds(auth)
	if auth == nil || auth.Provider != "claude" || !strings.HasPrefix(token, "sk-ant-oat") || isClaudeSetupToken(auth, token) ||
		req.URL.Scheme != "https" || req.URL.Host != "api.anthropic.com" || req.URL.User != nil || (req.Host != "" && req.Host != req.URL.Host) {
		return unavailable
	}
	count := 0
	for key, v := range req.Header {
		if strings.EqualFold(key, "X-Api-Key") || strings.EqualFold(key, dialogaccount.Header) {
			return unavailable
		}
		if strings.EqualFold(key, "Authorization") {
			if len(v) != 1 || v[0] != "Bearer "+token {
				return unavailable
			}
			count++
		}
	}
	if count != 1 {
		return unavailable
	}
	profile, err := e.fetchClaudeOAuthProfile(req.Context(), auth, token)
	if err != nil || profile == nil {
		return unavailable
	}
	id, err := uuid.Parse(profile.Account.UUID)
	if err != nil || id == uuid.Nil || !strings.EqualFold(id.String(), profile.Account.UUID) || fmt.Sprintf("%x", sha256.Sum256([]byte(id.String()))) != expected {
		return unavailable
	}
	// No unverified redirect or body replay after this check.
	req.GetBody = nil
	return nil
}
