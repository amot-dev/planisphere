package projection

import (
	"testing"

	"planisphere/internal/core/events"
)

func TestKeyedCachePeek(testingContext *testing.T) {
	bus := NewBus()
	cache := NewKeyedCache[string, string](bus, "peek_test", Triggers{
		App: events.NewAppSet(events.AppCommanderFilterChanged),
	})

	if value, exists := cache.Peek("2026-01-01T00:00:00Z|2026-01-01T01:00:00Z"); exists || value != "" {
		testingContext.Fatalf("expected cold Peek miss, got (%q, %v)", value, exists)
	}

	loaded, loadError := cache.GetOrLoad("2026-01-01T00:00:00Z|2026-01-01T01:00:00Z", func() (string, error) {
		return "warm-entry", nil
	})
	if loadError != nil || loaded != "warm-entry" {
		testingContext.Fatalf("GetOrLoad = (%q, %v)", loaded, loadError)
	}

	if value, exists := cache.Peek("2026-01-01T00:00:00Z|2026-01-01T01:00:00Z"); !exists || value != "warm-entry" {
		testingContext.Fatalf("expected warm Peek hit, got (%q, %v)", value, exists)
	}

	bus.PublishApp(events.AppCommanderFilterChanged)
	if value, exists := cache.Peek("2026-01-01T00:00:00Z|2026-01-01T01:00:00Z"); exists || value != "" {
		testingContext.Fatalf("expected post-invalidation Peek miss, got (%q, %v)", value, exists)
	}
}
