package ws

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// PresenceTTL is how long a connection is considered online without a refresh.
	PresenceTTL = 30 * time.Second
	// PresenceRefreshInterval is how often a connected client refreshes its presence.
	PresenceRefreshInterval = 15 * time.Second

	// PushChannel carries websocket payloads to the gateway replica that owns the
	// connection, so pushes work when more than one gateway replica is running.
	PushChannel = "gateway:ws_pushes"
)

// PresenceKey is the Redis key that records that a user is connected to some
// gateway replica, whichever replica it is.
func PresenceKey(userID string) string {
	return "gateway:presence:" + userID
}

// SetPresence records that this connection is online. The value is the
// connection ID, so a stale connection can't clear a newer one's presence.
func SetPresence(ctx context.Context, cache *redis.Client, userID, clientID string) error {
	return cache.Set(ctx, PresenceKey(userID), clientID, PresenceTTL).Err()
}

var refreshPresenceScript = redis.NewScript(`
local current = redis.call("GET", KEYS[1])
if not current or current == ARGV[1] then
	return redis.call("SET", KEYS[1], ARGV[1], "EX", ARGV[2])
end
return 0
`)

// RefreshPresence extends this connection's presence. If another connection still
// owns the key it is left alone; if no key exists this connection claims it.
func RefreshPresence(ctx context.Context, cache *redis.Client, userID, clientID string) error {
	return refreshPresenceScript.Run(
		ctx,
		cache,
		[]string{PresenceKey(userID)},
		clientID,
		int(PresenceTTL.Seconds()),
	).Err()
}

var clearPresenceScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0
`)

// ClearPresence removes the presence key only if it still belongs to this connection.
func ClearPresence(ctx context.Context, cache *redis.Client, userID, clientID string) error {
	return clearPresenceScript.Run(ctx, cache, []string{PresenceKey(userID)}, clientID).Err()
}

// RemotePush is published on PushChannel when the consuming replica doesn't own
// the connection. Payload is the encoded contracts.WebsocketMessage.
type RemotePush struct {
	UserID  string `json:"userId"`
	Payload []byte `json:"payload"`
}
