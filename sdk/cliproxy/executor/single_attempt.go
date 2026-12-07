package executor

import (
	"context"
	"os"
	"sync/atomic"
)

type singleAttemptKey struct{}

// A distributor can opt one specific binary into this policy with -ldflags -X.
// The environment, if explicitly set, takes precedence over the compiled value.
var defaultSingleAttempt = "0"

// ApplySingleAttemptPolicy allocates one submission budget per incoming model call.
// The process-level operator setting cannot be overridden by client headers.
func ApplySingleAttemptPolicy(ctx context.Context) context.Context {
	enabled, configured := os.LookupEnv("APORTO_CLIPROXY_SINGLE_ATTEMPT")
	if !configured {
		enabled = defaultSingleAttempt
	}
	if enabled != "1" || SingleAttempt(ctx) {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, singleAttemptKey{}, new(GenerationCounters))
}

// InheritSingleAttempt shares the caller's budget across derived request contexts.
func InheritSingleAttempt(ctx, original context.Context) context.Context {
	if !SingleAttempt(original) || SingleAttempt(ctx) {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, singleAttemptKey{}, original.Value(singleAttemptKey{}))
}

func SingleAttempt(ctx context.Context) bool {
	return ctx != nil && ctx.Value(singleAttemptKey{}) != nil
}

// ClaimGenerationSend is called at paid HTTP/WS submission boundaries. An
// ambiguous write consumes the claim because the provider may have accepted it.
func ClaimGenerationSend(ctx context.Context) error {
	if ctx != nil {
		if counters := GenerationCountersFrom(ctx); counters != nil && !counters.claimed.CompareAndSwap(false, true) {
			return singleAttemptExhausted{}
		}
	}
	return nil
}

type singleAttemptExhausted struct{}

func (singleAttemptExhausted) Error() string       { return "upstream request already attempted" }
func (singleAttemptExhausted) IsRequestStop() bool { return true }

// GenerationCounters are scoped to an incoming request and record generation I/O only.
// WroteRequest is supported by the standard HTTP transport; a custom transport
// may return an actual provider response without firing the write callback.
type GenerationCounters struct {
	claimed         atomic.Bool
	HTTPWrites      atomic.Uint32
	HTTPResponses   atomic.Uint32
	WebSocketWrites atomic.Uint32
}

func GenerationCountersFrom(ctx context.Context) *GenerationCounters {
	if ctx == nil {
		return nil
	}
	counters, _ := ctx.Value(singleAttemptKey{}).(*GenerationCounters)
	return counters
}
