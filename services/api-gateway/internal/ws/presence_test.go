package ws

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()

	mr := miniredis.RunT(t)
	cache := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = cache.Close() })

	return mr, cache
}

func TestSetPresenceExpires(t *testing.T) {
	mr, cache := newTestRedis(t)
	ctx := context.Background()

	if err := SetPresence(ctx, cache, "user-1", "connection-a"); err != nil {
		t.Fatalf("failed to set presence: %v", err)
	}

	if !mr.Exists(PresenceKey("user-1")) {
		t.Fatal("expected presence key to exist")
	}
	if ttl := mr.TTL(PresenceKey("user-1")); ttl <= 0 || ttl > PresenceTTL {
		t.Fatalf("unexpected presence TTL %v", ttl)
	}
}

func TestClearPresenceOnlyClearsOwnConnection(t *testing.T) {
	mr, cache := newTestRedis(t)
	ctx := context.Background()

	if err := SetPresence(ctx, cache, "user-1", "connection-a"); err != nil {
		t.Fatalf("failed to set presence: %v", err)
	}

	// A stale connection must not clear the active connection's presence
	if err := ClearPresence(ctx, cache, "user-1", "connection-b"); err != nil {
		t.Fatalf("failed to clear presence: %v", err)
	}
	if !mr.Exists(PresenceKey("user-1")) {
		t.Fatal("presence was cleared by a stale connection")
	}

	if err := ClearPresence(ctx, cache, "user-1", "connection-a"); err != nil {
		t.Fatalf("failed to clear presence: %v", err)
	}
	if mr.Exists(PresenceKey("user-1")) {
		t.Fatal("expected owner to clear presence")
	}
}

func TestRefreshPresenceDoesNotStealAnotherConnectionsKey(t *testing.T) {
	mr, cache := newTestRedis(t)
	ctx := context.Background()

	if err := SetPresence(ctx, cache, "user-1", "connection-a"); err != nil {
		t.Fatalf("failed to set presence: %v", err)
	}

	if err := RefreshPresence(ctx, cache, "user-1", "connection-b"); err != nil {
		t.Fatalf("failed to refresh presence: %v", err)
	}
	if got := cache.Get(ctx, PresenceKey("user-1")).Val(); got != "connection-a" {
		t.Fatalf("presence was stolen by connection-b: %q", got)
	}

	// Once the owner disconnects, another live connection can claim the key
	if err := ClearPresence(ctx, cache, "user-1", "connection-a"); err != nil {
		t.Fatalf("failed to clear presence: %v", err)
	}
	if err := RefreshPresence(ctx, cache, "user-1", "connection-b"); err != nil {
		t.Fatalf("failed to refresh presence: %v", err)
	}
	if !mr.Exists(PresenceKey("user-1")) {
		t.Fatal("expected connection-b to claim the free presence key")
	}
}
