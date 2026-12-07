//go:build !darwin

package helps

import (
	"context"
	"net/http"
)

func BindDevinMCP403Diagnostic(ctx context.Context, _, _ string, _ http.Header) context.Context {
	return ctx
}
func CaptureDevinMCP403Diagnostic(context.Context, int, []byte, string) {}
