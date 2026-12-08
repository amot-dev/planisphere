package stats

import (
	"database/sql"
	"sync"

	"planisphere/internal/core/events"
	"planisphere/internal/core/projection"
	"planisphere/internal/replay"
	replaystats "planisphere/internal/replay/stats"
	"planisphere/internal/sources/journal"
)

var (
	// cartographicsJournalEvents restricts cache invalidation to body scan and
	// surface mapping events; session-context events are already persisted in
	// SQLite before any subsequent scan or mapping occurs in that system.
	cartographicsJournalEvents = journal.NewEventSet(
		journal.EventScan,
		journal.EventSAAScanComplete,
	)
	careerCartographicsAppEvents = events.NewAppSet(
		events.AppCommanderFilterChanged,
		events.AppDatabaseSwitched,
	)
)

type careerCartographicsEntry struct {
	buildMu sync.Mutex
	cached  CartographicsMetrics
	state   *replaystats.CareerCartographicsState
	valid   bool
}

// CareerCartographics caches lifetime unfiltered Universal Cartographics metrics
// per profile scope, retaining incremental watermark state across journal-only invalidations.
type CareerCartographics struct {
	database *sql.DB
	triggers projection.Triggers

	mu              sync.Mutex
	entries         map[string]*careerCartographicsEntry
	generation      uint64
	resetGeneration uint64
}

var _ projection.SelectiveProjection = (*CareerCartographics)(nil)

// NewCareerCartographics creates a CareerCartographics projection and registers it on bus.
func NewCareerCartographics(dbConn *sql.DB, bus *projection.Bus) *CareerCartographics {
	careerCarto := &CareerCartographics{
		database: dbConn,
		triggers: projection.Triggers{
			Journal: cartographicsJournalEvents,
			App:     careerCartographicsAppEvents,
		},
		entries: make(map[string]*careerCartographicsEntry),
	}
	if bus != nil {
		bus.Register(careerCarto)
	}
	return careerCarto
}

// Name returns the projection's diagnostic name.
func (careerCarto *CareerCartographics) Name() string {
	return "CareerCartographics"
}

// Triggers reports the journal and app events that invalidate CareerCartographics.
func (careerCarto *CareerCartographics) Triggers() projection.Triggers {
	return careerCarto.triggers
}

// Invalidate clears all cached scope metrics and retained replay watermarks so
// subsequent queries perform a full cold rebuild.
func (careerCarto *CareerCartographics) Invalidate() {
	careerCarto.invalidateEntries(true)
}

// InvalidateObserved retains incremental replay state across journal-only
// invalidations while clearing retained state on application-level filter or database resets.
func (careerCarto *CareerCartographics) InvalidateObserved(observed projection.Triggers) {
	careerCarto.invalidateEntries(!observed.App.IsEmpty())
}

func (careerCarto *CareerCartographics) invalidateEntries(clearRetainedState bool) {
	careerCarto.mu.Lock()
	defer careerCarto.mu.Unlock()
	careerCarto.generation++
	if clearRetainedState {
		careerCarto.resetGeneration++
	}
	for _, entry := range careerCarto.entries {
		entry.cached = CartographicsMetrics{}
		entry.valid = false
		if clearRetainedState {
			entry.state = nil
		}
	}
}

// Get returns the cached all-time cartographics metrics for globally enabled profiles.
func (careerCarto *CareerCartographics) Get() (CartographicsMetrics, error) {
	return careerCarto.GetScoped(replay.ProfileScope{})
}

// GetScoped returns cached all-time cartographics metrics for scope, advancing
// from the retained primary-key watermark after journal-only invalidations.
func (careerCarto *CareerCartographics) GetScoped(scope replay.ProfileScope) (CartographicsMetrics, error) {
	cacheKey := scope.CacheKeySuffix()
	cachedMetrics, entry, ok := careerCarto.snapshotOrAcquireEntry(cacheKey)
	if ok {
		return cachedMetrics, nil
	}
	entry.buildMu.Lock()
	defer entry.buildMu.Unlock()

	cachedMetrics, priorState, capturedGeneration, capturedResetGeneration, ok := careerCarto.snapshotEntryState(entry)
	if ok {
		return cachedMetrics, nil
	}
	if careerCarto.database == nil {
		return careerCarto.commitEntryState(entry, nil, CartographicsMetrics{}, capturedGeneration, capturedResetGeneration), nil
	}
	var nextState *replaystats.CareerCartographicsState
	var buildError error
	if priorState != nil {
		nextState, buildError = priorState.Advance(careerCarto.database)
	} else {
		nextState, buildError = replaystats.BuildCareerCartographicsState(careerCarto.database, scope, true)
	}
	if buildError != nil {
		return CartographicsMetrics{}, buildError
	}
	return careerCarto.commitEntryState(entry, nextState, nextState.Metrics(), capturedGeneration, capturedResetGeneration), nil
}

func (careerCarto *CareerCartographics) snapshotOrAcquireEntry(cacheKey string) (CartographicsMetrics, *careerCartographicsEntry, bool) {
	careerCarto.mu.Lock()
	defer careerCarto.mu.Unlock()
	if careerCarto.entries == nil {
		careerCarto.entries = make(map[string]*careerCartographicsEntry)
	}
	entry := careerCarto.entries[cacheKey]
	if entry != nil && entry.valid {
		return entry.cached, nil, true
	}
	if entry == nil {
		entry = &careerCartographicsEntry{}
		careerCarto.entries[cacheKey] = entry
	}
	return CartographicsMetrics{}, entry, false
}

func (careerCarto *CareerCartographics) snapshotEntryState(
	entry *careerCartographicsEntry,
) (CartographicsMetrics, *replaystats.CareerCartographicsState, uint64, uint64, bool) {
	careerCarto.mu.Lock()
	defer careerCarto.mu.Unlock()
	if entry.valid {
		return entry.cached, nil, 0, 0, true
	}
	return CartographicsMetrics{}, entry.state, careerCarto.generation, careerCarto.resetGeneration, false
}

func (careerCarto *CareerCartographics) commitEntryState(
	entry *careerCartographicsEntry,
	nextState *replaystats.CareerCartographicsState,
	nextMetrics CartographicsMetrics,
	capturedGeneration, capturedResetGeneration uint64,
) CartographicsMetrics {
	careerCarto.mu.Lock()
	defer careerCarto.mu.Unlock()
	if careerCarto.resetGeneration != capturedResetGeneration {
		if entry.valid {
			return entry.cached
		}
		return nextMetrics
	}
	if nextState != nil {
		entry.state = nextState
	}
	if !entry.valid && careerCarto.generation == capturedGeneration {
		entry.cached = nextMetrics
		entry.valid = true
	} else if entry.valid {
		return entry.cached
	}
	return nextMetrics
}

// IsValid reports whether CareerCartographics currently holds at least one warm cached scope value.
func (careerCarto *CareerCartographics) IsValid() bool {
	careerCarto.mu.Lock()
	defer careerCarto.mu.Unlock()
	for _, entry := range careerCarto.entries {
		if entry.valid {
			return true
		}
	}
	return false
}

// Generation returns the monotonically increasing invalidation generation counter.
func (careerCarto *CareerCartographics) Generation() uint64 {
	careerCarto.mu.Lock()
	defer careerCarto.mu.Unlock()
	return careerCarto.generation
}
