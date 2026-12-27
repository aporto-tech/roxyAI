// Package dialogaccount scopes the optional Claude account pin to authenticated
// dialog endpoints. The regular endpoints never acquire an account pin.
package dialogaccount

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
)

const Header = "X-Aporto-Claude-Account"
const Env = "APORTO_CLAUDE_ACCOUNT_SHA256"

type accountKey struct{}

func Expected(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	pin, _ := ctx.Value(accountKey{}).(string)
	return pin
}

func Inherit(parent, request context.Context) context.Context {
	if pin := Expected(request); pin != "" {
		return context.WithValue(parent, accountKey{}, pin)
	}
	return parent
}

// A separate path makes an older proxy return 404 rather than silently
// ignoring an unfamiliar header. Both sides must independently enroll the pin.
func Require(c *gin.Context) {
	pin := os.Getenv(Env)
	digest, err := hex.DecodeString(pin)
	values := c.Request.Header.Values(Header)
	if err != nil || len(digest) != sha256.Size || pin != strings.ToLower(pin) || len(values) != 1 || values[0] != pin {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"code": "dialog_owner_unavailable", "message": "Claude account unavailable"}})
		return
	}
	c.Request.Header.Del(Header)
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), accountKey{}, pin))
	c.Next()
}
