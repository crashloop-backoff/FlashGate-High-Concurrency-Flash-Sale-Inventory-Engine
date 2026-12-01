package redis

import (
	_ "embed"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

const minStockTTL = 24 * time.Hour

//go:embed scripts/reserve.lua
var reserveLua string

//go:embed scripts/rollback.lua
var rollbackLua string

//go:embed scripts/release.lua
var releaseLua string

var (
	reserveScript  = goredis.NewScript(reserveLua)
	rollbackScript = goredis.NewScript(rollbackLua)
	releaseScript  = goredis.NewScript(releaseLua)
)

func stockKey(eventID string) string {
	return fmt.Sprintf("event:%s:stock", eventID)
}

func idempotencyKey(eventID, key string) string {
	return fmt.Sprintf("idem:%s:%s", eventID, key)
}

func hydrateLockKey(eventID string) string {
	return fmt.Sprintf("lock:hydrate:event:%s", eventID)
}

func stockTTL(endsAt time.Time) time.Duration {
	if endsAt.IsZero() {
		return minStockTTL
	}
	if d := time.Until(endsAt) + time.Hour; d > minStockTTL {
		return d
	}
	return minStockTTL
}
