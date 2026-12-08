package stats

import (
	"fmt"
	"strings"
	"sync"

	"planisphere/internal/core/db"
	"planisphere/internal/replay"
	"planisphere/internal/sources/journal"
)

var cartographicsIncrementalEvents = CartographicsReplayEvents.Union(
	journal.NewEventSet(journal.EventClearSavedGame, journal.EventNewCommander),
)

// CareerCartographicsState retains per-scope chronological session context,
// body deduplication sets, accumulated metrics, and a primary-key watermark so
// monotonic live Scan and SAAScanComplete appends advance incrementally without
// retaining full ScanEvent payloads in heap memory.
type CareerCartographicsState struct {
	mu                    sync.Mutex
	consumed              bool
	odyssey               bool
	scope                 replay.ProfileScope
	hasUnresolvedProfiles bool
	lastEventID           int64
	lastTimestamp         string
	session               *replay.SessionState
	scannedBodies         map[bodyKey]bool
	mappedBodies          map[bodyKey]bool
	metrics               Metrics
}

// Metrics returns the Universal Cartographics summary at the current watermark.
func (state *CareerCartographicsState) Metrics() CartographicsMetrics {
	if state == nil {
		return CartographicsMetrics{}
	}
	return ExtractCartographicsMetrics(state.metrics)
}

// BuildCareerCartographicsState performs an unbounded cold cartographics replay
// for scope and retains incremental deduplication and watermark state.
func BuildCareerCartographicsState(queryer db.Queryer, scope replay.ProfileScope, defaultOdyssey bool) (*CareerCartographicsState, error) {
	var preQueryMaxID int64
	var preQueryUnresolved int
	if queryError := queryer.QueryRow(
		`SELECT COALESCE(MAX(id), 0), EXISTS(SELECT 1 FROM journal_events WHERE profile_id = 0 AND ((commander IS NOT NULL AND TRIM(commander) != '') OR TRIM(fid) != '')) FROM journal_events`,
	).Scan(&preQueryMaxID, &preQueryUnresolved); queryError != nil {
		return nil, fmt.Errorf("query journal max event id and unresolved profiles: %w", queryError)
	}
	_, untilTimestamp := (Range{}).bounds()
	loadedEvents, loadError := replay.LoadEventsScoped(queryer, "", untilTimestamp, CartographicsReplayEvents, scope)
	if loadError != nil {
		return nil, fmt.Errorf("load cartographics stats events: %w", loadError)
	}

	engine := NewEngine(queryer)
	engine.Odyssey = defaultOdyssey
	engine.Scope = scope
	session := replay.NewSessionState(defaultOdyssey, len(loadedEvents)/8)
	scans, missingScans, preloadScanError := engine.prepareComputeScans("", loadedEvents, scope)
	if preloadScanError != nil {
		return nil, fmt.Errorf("prepare cartographics scans: %w", preloadScanError)
	}

	scannedBodies := make(map[bodyKey]bool, len(loadedEvents)/2)
	mappedBodies := make(map[bodyKey]bool, len(loadedEvents)/8)
	accumulator := newUnboundedCartographicsAccumulator(engine, scope, session, scans, missingScans, scannedBodies, mappedBodies)

	maxEventID := preQueryMaxID
	var lastTimestamp string
	hasUnresolvedProfiles := preQueryUnresolved != 0
	var checkedUnresolvedFID bool
	var metrics Metrics
	for _, rowItem := range loadedEvents {
		maxEventID = max(maxEventID, rowItem.ID)
		lastTimestamp = max(lastTimestamp, rowItem.Timestamp)
		if rowItem.ProfileID == 0 {
			if strings.TrimSpace(rowItem.Commander) != "" {
				hasUnresolvedProfiles = true
			} else if !hasUnresolvedProfiles && !checkedUnresolvedFID && rowItem.ID > preQueryMaxID {
				checkedUnresolvedFID = true
				unresolvedFID, fidCheckError := hasUnresolvedFIDAfterID(queryer, preQueryMaxID)
				if fidCheckError != nil {
					return nil, fidCheckError
				}
				hasUnresolvedProfiles = unresolvedFID
			}
		}
		if stepError := accumulator.processCartographicsEvent(rowItem, &metrics); stepError != nil {
			return nil, stepError
		}
	}
	return &CareerCartographicsState{
		odyssey: defaultOdyssey, scope: scope, hasUnresolvedProfiles: hasUnresolvedProfiles,
		lastEventID: maxEventID, lastTimestamp: lastTimestamp, session: session,
		scannedBodies: scannedBodies, mappedBodies: mappedBodies, metrics: metrics,
	}, nil
}

// Advance incrementally replays newly persisted cartographics and session-context
// rows after state's primary-key watermark, falling back to a full cold rebuild
// on save wipes, historical backfills, or unresolved commander profiles.
func (state *CareerCartographicsState) Advance(queryer db.Queryer) (*CareerCartographicsState, error) {
	if state == nil {
		return BuildCareerCartographicsState(queryer, replay.ProfileScope{}, true)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.consumed || state.hasUnresolvedProfiles {
		return BuildCareerCartographicsState(queryer, state.scope, state.odyssey)
	}

	tailRows, loadError := replay.LoadEventsAllProfilesAfterID(queryer, state.lastEventID, cartographicsIncrementalEvents)
	if loadError != nil {
		return nil, fmt.Errorf("load incremental cartographics events: %w", loadError)
	}
	if len(tailRows) == 0 {
		return state, nil
	}
	matcher, matcherError := replay.LoadProfileMatcher(queryer, state.scope)
	if matcherError != nil {
		return nil, fmt.Errorf("load cartographics profile matcher: %w", matcherError)
	}

	maxEventID, lastTimestamp := state.lastEventID, state.lastTimestamp
	hasUnresolvedProfiles := state.hasUnresolvedProfiles
	var checkedUnresolvedFID bool
	matchedRows := make([]replay.Row, 0, len(tailRows))
	for _, rowItem := range tailRows {
		maxEventID = max(maxEventID, rowItem.ID)
		if rowItem.ProfileID == 0 {
			if strings.TrimSpace(rowItem.Commander) != "" {
				hasUnresolvedProfiles = true
			} else if !hasUnresolvedProfiles && !checkedUnresolvedFID {
				checkedUnresolvedFID = true
				unresolvedFID, fidCheckError := hasUnresolvedFIDAfterID(queryer, state.lastEventID)
				if fidCheckError != nil {
					return nil, fidCheckError
				}
				hasUnresolvedProfiles = unresolvedFID
			}
		}
		isSaveWipe := rowItem.Type == journal.EventClearSavedGame || rowItem.Type == journal.EventNewCommander
		if state.scope.IsAllEnabled() && isSaveWipe {
			return BuildCareerCartographicsState(queryer, state.scope, state.odyssey)
		}
		if !matcher.Matches(rowItem.ProfileID, rowItem.Commander) {
			continue
		}
		if isSaveWipe || rowItem.Timestamp < lastTimestamp {
			return BuildCareerCartographicsState(queryer, state.scope, state.odyssey)
		}
		if rowItem.Type == journal.EventScan && rowItem.Timestamp == state.lastTimestamp &&
			rowItem.SystemAddress.Valid && rowItem.BodyID.Valid &&
			state.mappedBodies[bodyKey{rowItem.SystemAddress.Int64, rowItem.BodyID.Int64}] {
			return BuildCareerCartographicsState(queryer, state.scope, state.odyssey)
		}
		lastTimestamp = rowItem.Timestamp
		matchedRows = append(matchedRows, rowItem)
	}

	state.consumed = true
	nextMetrics := state.metrics
	if len(matchedRows) > 0 {
		engine := NewEngine(queryer)
		engine.Odyssey = state.odyssey
		engine.Scope = state.scope
		accumulator := newUnboundedCartographicsAccumulator(
			engine, state.scope, state.session,
			make(map[bodyKey]*journal.ScanEvent), make(map[bodyKey]bool),
			state.scannedBodies, state.mappedBodies,
		)
		for _, rowItem := range matchedRows {
			if stepError := accumulator.processCartographicsEvent(rowItem, &nextMetrics); stepError != nil {
				return nil, stepError
			}
		}
	}
	return &CareerCartographicsState{
		odyssey: state.odyssey, scope: state.scope, hasUnresolvedProfiles: hasUnresolvedProfiles,
		lastEventID: maxEventID, lastTimestamp: lastTimestamp, session: state.session,
		scannedBodies: state.scannedBodies, mappedBodies: state.mappedBodies, metrics: nextMetrics,
	}, nil
}

func hasUnresolvedFIDAfterID(queryer db.Queryer, afterID int64) (bool, error) {
	var hasUnresolvedFID int
	if queryError := queryer.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM journal_events WHERE id > ? AND +profile_id = 0 AND TRIM(fid) != '')`,
		afterID,
	).Scan(&hasUnresolvedFID); queryError != nil {
		return false, fmt.Errorf("check unresolved fid after id %d: %w", afterID, queryError)
	}
	return hasUnresolvedFID != 0, nil
}

func newUnboundedCartographicsAccumulator(
	engine *Engine,
	scope replay.ProfileScope,
	session *replay.SessionState,
	scans map[bodyKey]*journal.ScanEvent,
	missingScans, scannedBodies, mappedBodies map[bodyKey]bool,
) computeAccumulator {
	_, untilTimestamp := (Range{}).bounds()
	return computeAccumulator{
		engine: engine, scope: scope, until: untilTimestamp, session: session,
		scans: scans, missingScans: missingScans,
		scannedBodies: scannedBodies, mappedBodies: mappedBodies,
	}
}
