package utils

import (
	"context"
	"fmt"
)

var (
	PrintHook        func(string)
	StatusHook       func(string)
	DebugHook        func(string)
	IntermediateHook func(string) // Called when model returns content + tool calls
)

type telegramChatIDKey struct{}

// WithTelegramChatID binds the destination chat to a turn context so tools
// never depend on a process-wide mutable chat id.
func WithTelegramChatID(ctx context.Context, chatID int64) context.Context {
	return context.WithValue(ctx, telegramChatIDKey{}, chatID)
}

// GetTelegramChatID returns the Telegram chat id bound to ctx, or 0.
func GetTelegramChatID(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}
	if v := ctx.Value(telegramChatIDKey{}); v != nil {
		if id, ok := v.(int64); ok {
			return id
		}
	}
	return 0
}

// DebugPrint routes debug output through DebugHook when set (TUI mode),
// otherwise falls back to stdout for non-TUI/Telegram use.
func DebugPrint(format string, args ...any) {
	if DebugHook != nil {
		DebugHook(fmt.Sprintf(format, args...))
	} else {
		fmt.Printf(format, args...)
	}
}
