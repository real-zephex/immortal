package utils

import (
	"context"
	"fmt"
	"sync/atomic"
)

var (
	PrintHook        func(string)
	StatusHook       func(string)
	DebugHook        func(string)
	IntermediateHook func(string) // Called when model returns content + tool calls
	ResponseHook     func(string) // Called with the final assistant reply
	WebHook          *WebServer   // Set to WebServer to broadcast to WebSocket clients

	// CurrentWebConversationID is set by the per-conversation worker before
	// calling OpenAIManager so hooks can route to the correct web conversation.
	CurrentWebConversationID string
)

type webConvIDKeyType string

const WebConvIDKey webConvIDKeyType = "webConvID"

func WithWebConvID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, WebConvIDKey, id)
}

func GetWebConvID(ctx context.Context) string {
	if v := ctx.Value(WebConvIDKey); v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

var webSuppressCount int32 // atomic counter for suppressing hook WebHook broadcast during multi-chat

func suppressWebHook() { atomic.AddInt32(&webSuppressCount, 1) }
func unsuppressWebHook() { atomic.AddInt32(&webSuppressCount, -1) }
func isWebHookSuppressed() bool { return atomic.LoadInt32(&webSuppressCount) > 0 }

// DebugPrint routes debug output through DebugHook when set (TUI mode),
// otherwise falls back to stdout for non-TUI/Telegram use.
func DebugPrint(format string, args ...any) {
	if DebugHook != nil {
		DebugHook(fmt.Sprintf(format, args...))
	} else {
		fmt.Printf(format, args...)
	}
}
