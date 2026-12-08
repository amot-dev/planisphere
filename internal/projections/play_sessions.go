package projections

import (
	"database/sql"
	"time"

	"planisphere/internal/core/events"
	"planisphere/internal/core/projection"
	"planisphere/internal/replay"
	"planisphere/internal/sources/journal"
)

var (
	playSessionsJournalEvents = journal.AllEvents
	playSessionsResetEvents   = events.NewAppSet(
		events.AppCommanderFilterChanged,
		events.AppDatabaseSwitched,
	)
	playSessionsAppEvents = playSessionsResetEvents.Add(
		events.AppPlaySessionBoundsChanged,
	)
)

// PlaySession is one reconstructed contiguous play session for a commander profile.
type PlaySession = replay.PlaySession

type careerPlayDuration struct {
	duration time.Duration
	found    bool
}

// PlaySessions caches reconstructed play sessions across bounded expedition
// windows, career playtime totals across scoped profiles, and shared ingested
// journal rollover metadata.
type PlaySessions struct {
	database     *sql.DB
	ingestedMeta *projection.Cache[*replay.IngestedJournalMeta]
	windows      *projection.KeyedCache[string, []PlaySession]
	career       *projection.KeyedCache[string, careerPlayDuration]
}

// NewPlaySessions creates a PlaySessions projection and registers it on bus.
func NewPlaySessions(dbConn *sql.DB, bus *projection.Bus) *PlaySessions {
	triggers := projection.Triggers{
		Journal: playSessionsJournalEvents,
		App:     playSessionsAppEvents,
	}
	sessions := &PlaySessions{
		database: dbConn,
	}
	if bus != nil {
		// Register ingestedMeta before windows and career so Bus.Publish invalidates
		// upstream rollover metadata before downstream session caches advance generation.
		sessions.ingestedMeta = projection.NewCache[*replay.IngestedJournalMeta](
			bus,
			"PlaySessionsIngestedMeta",
			triggers,
			func() (*replay.IngestedJournalMeta, error) {
				return replay.LoadIngestedJournalMeta(sessions.database)
			},
		)
	}
	windows := projection.NewKeyedCache[string, []PlaySession](bus, "PlaySessions", triggers)
	windows.SetInvalidationFilter(func(observed projection.Triggers, windowKey string) bool {
		if observed.App.Intersects(playSessionsResetEvents) {
			return true
		}
		return !projection.WindowEndsBefore(windowKey, observed.EarliestTimestamp)
	})
	sessions.windows = windows
	sessions.career = projection.NewKeyedCache[string, careerPlayDuration](bus, "PlaySessionsCareer", triggers)
	return sessions
}

// Triggers reports the journal and app events that invalidate PlaySessions.
func (sessions *PlaySessions) Triggers() projection.Triggers {
	return sessions.windows.Triggers()
}

// PeekScoped returns cached reconstructed play sessions overlapping
// [startTimestamp, endTimestamp] for scope without querying SQLite on a miss.
func (sessions *PlaySessions) PeekScoped(startTimestamp, endTimestamp string, scope replay.ProfileScope) ([]PlaySession, bool) {
	if sessions.database == nil {
		return nil, false
	}
	windowKey := startTimestamp + "|" + endTimestamp + scope.CacheKeySuffix()
	return sessions.windows.Peek(windowKey)
}

// Sessions returns cached reconstructed play sessions overlapping
// [startTimestamp, endTimestamp] across globally enabled profiles.
func (sessions *PlaySessions) Sessions(startTimestamp, endTimestamp string) ([]PlaySession, error) {
	return sessions.SessionsScoped(startTimestamp, endTimestamp, replay.ProfileScope{})
}

// SessionsScoped returns cached reconstructed play sessions overlapping
// [startTimestamp, endTimestamp] for scope.
func (sessions *PlaySessions) SessionsScoped(startTimestamp, endTimestamp string, scope replay.ProfileScope) ([]PlaySession, error) {
	if sessions.database == nil {
		return nil, nil
	}
	windowKey := startTimestamp + "|" + endTimestamp + scope.CacheKeySuffix()
	return sessions.windows.GetOrLoad(windowKey, func() ([]PlaySession, error) {
		if sessions.ingestedMeta == nil {
			return replay.QueryPlaySessionsScoped(sessions.database, startTimestamp, endTimestamp, scope)
		}
		ingestedMeta, metaError := sessions.ingestedMeta.Get()
		if metaError != nil {
			return nil, metaError
		}
		return replay.QueryPlaySessionsWithMetaScoped(sessions.database, startTimestamp, endTimestamp, scope, ingestedMeta)
	})
}

// CareerDurationScoped returns the cached cumulative career play duration for scope.
func (sessions *PlaySessions) CareerDurationScoped(scope replay.ProfileScope) (time.Duration, bool, error) {
	if sessions.database == nil {
		return 0, false, nil
	}
	cacheKey := "career" + scope.CacheKeySuffix()
	cached, loadError := sessions.career.GetOrLoad(cacheKey, func() (careerPlayDuration, error) {
		if sessions.ingestedMeta == nil {
			duration, found, queryError := replay.QueryCareerPlayDurationScoped(sessions.database, scope)
			return careerPlayDuration{duration: duration, found: found}, queryError
		}
		ingestedMeta, metaError := sessions.ingestedMeta.Get()
		if metaError != nil {
			return careerPlayDuration{}, metaError
		}
		duration, found, queryError := replay.QueryCareerPlayDurationWithMetaScoped(sessions.database, scope, ingestedMeta)
		return careerPlayDuration{duration: duration, found: found}, queryError
	})
	if loadError != nil {
		return 0, false, loadError
	}
	return cached.duration, cached.found, nil
}
