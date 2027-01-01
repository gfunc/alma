package persona

import (
	"context"
	"sync"
)

var (
	threadBotMu sync.RWMutex
	threadBotFn func(context.Context, string) string
)

func SetThreadBotFunc(fn func(context.Context, string) string) {
	threadBotMu.Lock()
	threadBotFn = fn
	threadBotMu.Unlock()
}

func ThreadBotFor(ctx context.Context, threadID string) (string, bool) {
	threadBotMu.RLock()
	fn := threadBotFn
	threadBotMu.RUnlock()
	if fn == nil {
		return "", false
	}
	return fn(ctx, threadID), true
}
