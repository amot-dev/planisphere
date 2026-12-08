package stats

import (
	"database/sql"

	"planisphere/internal/core/events"
	"planisphere/internal/core/projection"
	"planisphere/internal/projections/realization"
	replaystats "planisphere/internal/replay/stats"
	"planisphere/internal/sources/journal"
)

var (
	timeRangeExobiologyAppEvents = events.NewAppSet(
		events.AppCommanderFilterChanged,
		events.AppDatabaseSwitched,
	)
	// Vista Genomics sales retroactively settle First Logged bonuses onto earlier scans.
	exobiologyRetroactiveJournalEvents = journal.NewEventSet(
		journal.EventSellOrganicData,
	)
)

// TimeRangeExobiology caches Vista Genomics exobiology metrics for bounded
// (after, until] time ranges and optional Discovery Flight Mode filters.
type TimeRangeExobiology struct {
	database    *sql.DB
	salesLedger *realization.SalesLedger
	modeLoader  replaystats.ModeLookupLoader
	entries     *projection.KeyedCache[string, ExobiologyMetrics]
}

// NewTimeRangeExobiology creates a TimeRangeExobiology projection and registers it on bus.
func NewTimeRangeExobiology(
	dbConn *sql.DB,
	bus *projection.Bus,
	salesLedger *realization.SalesLedger,
	modeLoader replaystats.ModeLookupLoader,
) *TimeRangeExobiology {
	triggers := projection.Triggers{
		Journal: exobiologyJournalEvents,
		App:     timeRangeExobiologyAppEvents,
	}
	return &TimeRangeExobiology{
		database:    dbConn,
		salesLedger: salesLedger,
		modeLoader:  modeLoader,
		entries:     newTimeRangeDomainCache[ExobiologyMetrics](bus, "TimeRangeExobiology", triggers, exobiologyRetroactiveJournalEvents),
	}
}

// Triggers reports the journal and app events that invalidate TimeRangeExobiology.
func (timeRangeExo *TimeRangeExobiology) Triggers() projection.Triggers {
	return timeRangeExo.entries.Triggers()
}

// CachedCount returns the number of bounded range exobiology entries currently cached.
func (timeRangeExo *TimeRangeExobiology) CachedCount() int {
	return timeRangeExo.entries.Len()
}

// Generation returns the monotonically increasing invalidation generation counter.
func (timeRangeExo *TimeRangeExobiology) Generation() uint64 {
	return timeRangeExo.entries.Generation()
}

// Compute returns Vista Genomics metrics for timeRange and filter, caching per discovery filter.
func (timeRangeExo *TimeRangeExobiology) Compute(timeRange Range, filter *Filter) (ExobiologyMetrics, error) {
	return timeRangeExo.computeWithModeLoader(timeRange, filter, timeRangeExo.modeLoader)
}

func (timeRangeExo *TimeRangeExobiology) computeWithModeLoader(timeRange Range, filter *Filter, modeLoader replaystats.ModeLookupLoader) (ExobiologyMetrics, error) {
	if timeRangeExo.database == nil {
		return ExobiologyMetrics{}, nil
	}
	cacheKey := buildModeDomainStatsKey(timeRange, filter, true)
	return timeRangeExo.entries.GetOrLoad(cacheKey, func() (ExobiologyMetrics, error) {
		engine := replaystats.NewEngineWithSources(
			timeRangeExo.database,
			timeRangeExo.salesLedger,
			nil,
			modeLoader,
		)
		return engine.ComputeExobiology(timeRange, filter)
	})
}

func (timeRangeExo *TimeRangeExobiology) computeBatchWithModeLoader(
	ranges []Range,
	filter *Filter,
	modeLoader replaystats.ModeLookupLoader,
) ([]ExobiologyMetrics, error) {
	return computeTimeRangeDomainBatch(timeRangeExo.database, timeRangeExo.entries, ranges, filter, true, func(missingRanges []Range) ([]ExobiologyMetrics, error) {
		engine := replaystats.NewEngineWithSources(timeRangeExo.database, timeRangeExo.salesLedger, nil, modeLoader)
		return engine.ComputeExobiologyBatch(missingRanges, filter)
	})
}
