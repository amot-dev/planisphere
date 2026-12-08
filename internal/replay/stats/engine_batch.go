package stats

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"planisphere/internal/reference"
	"planisphere/internal/replay"
	"planisphere/internal/sources/journal"
)

type eventWindow struct {
	after, until         string
	startIndex, endIndex int
}

type indexedStarPosition struct {
	eventIndex int
	position   reference.Vec3
}

func buildBatchEventWindows(ranges []Range) ([]eventWindow, string, string) {
	windows := make([]eventWindow, len(ranges))
	minAfter, maxUntil := ranges[0].bounds()
	windows[0] = eventWindow{after: minAfter, until: maxUntil}
	for index := 1; index < len(ranges); index++ {
		after, until := ranges[index].bounds()
		windows[index] = eventWindow{after: after, until: until}
		if after < minAfter {
			minAfter = after
		}
		if until > maxUntil {
			maxUntil = until
		}
	}
	return windows, minAfter, maxUntil
}

func assignWindowSliceIndices(windows []eventWindow, loadedEvents []replay.Row) {
	for index := range windows {
		startIndex := sort.Search(len(loadedEvents), func(eventIndex int) bool {
			return loadedEvents[eventIndex].Timestamp > windows[index].after
		})
		endIndex := sort.Search(len(loadedEvents), func(eventIndex int) bool {
			return loadedEvents[eventIndex].Timestamp > windows[index].until
		})
		if startIndex >= endIndex {
			endIndex = startIndex
		}
		windows[index].startIndex, windows[index].endIndex = startIndex, endIndex
	}
}

// ComputeTravelBatch returns Flight Operations navigation metrics for each range
// in ranges, loading the bounding arrival span and recovered jumps once.
func (engine *Engine) ComputeTravelBatch(ranges []Range, filter *Filter) ([]TravelMetrics, error) {
	if len(ranges) == 0 {
		return []TravelMetrics{}, nil
	}
	if len(ranges) == 1 {
		singleMetrics, computeError := engine.ComputeTravel(ranges[0], filter)
		if computeError != nil {
			return nil, computeError
		}
		return []TravelMetrics{singleMetrics}, nil
	}
	scope := effectiveScope(engine.Scope, filter)
	windows, minAfter, maxUntil := buildBatchEventWindows(ranges)
	filterSet, prepareError := filter.prepare(engine.DB, engine.ModeLoader)
	if prepareError != nil {
		return nil, fmt.Errorf("prepare travel stats filter: %w", prepareError)
	}
	loadedEvents, loadError := replay.LoadEventsScoped(engine.DB, minAfter, maxUntil, TravelReplayEvents, scope)
	if loadError != nil {
		return nil, fmt.Errorf("load travel stats events: %w", loadError)
	}
	recoveredJumps, recoverError := engine.loadRecoveredJumps(minAfter, maxUntil, scope)
	if recoverError != nil {
		return nil, fmt.Errorf("recover disconnected jumps: %w", recoverError)
	}
	compareJumpTs := func(left, right replay.RecoveredJump) int { return strings.Compare(left.Timestamp, right.Timestamp) }
	if !slices.IsSortedFunc(recoveredJumps, compareJumpTs) {
		recoveredJumps = slices.Clone(recoveredJumps)
		slices.SortStableFunc(recoveredJumps, compareJumpTs)
	}

	assignWindowSliceIndices(windows, loadedEvents)
	checkpoints, hasCarrierJump := indexTravelStarPositions(loadedEvents)
	priorSeed := computeAccumulator{engine: engine, scope: scope, after: minAfter}
	results := make([]TravelMetrics, len(ranges))
	for index, window := range windows {
		var metrics Metrics
		accumulator := computeAccumulator{
			engine:    engine,
			scope:     scope,
			after:     window.after,
			until:     window.until,
			filterSet: filterSet,
		}
		if hasCarrierJump {
			if seedError := seedBatchTravelPosition(&accumulator, &priorSeed, checkpoints, loadedEvents, window); seedError != nil {
				return nil, seedError
			}
		}
		for eventIndex := window.startIndex; eventIndex < window.endIndex; eventIndex++ {
			if stepError := accumulator.processTravelEvent(loadedEvents[eventIndex], &metrics); stepError != nil {
				return nil, stepError
			}
		}
		for _, recoveredJump := range replay.FilterRecoveredJumpsInRange(recoveredJumps, window.after, window.until) {
			if recoveredJump.IsCarrier {
				creditCarrierPassengerDistance(recoveredJump.Timestamp, recoveredJump.JumpDist, filterSet, &metrics)
				continue
			}
			creditJump(recoveredJump.Timestamp, recoveredJump.JumpDist, recoveredJump.BoostUsed, filterSet, &metrics)
		}
		results[index] = ExtractTravelMetrics(metrics)
	}
	return results, nil
}

func indexTravelStarPositions(loadedEvents []replay.Row) ([]indexedStarPosition, bool) {
	hasCarrierJump := false
	for _, rowItem := range loadedEvents {
		if rowItem.Type == journal.EventCarrierJump {
			hasCarrierJump = true
			break
		}
	}
	if !hasCarrierJump {
		return nil, false
	}
	checkpoints := make([]indexedStarPosition, 0, len(loadedEvents))
	for index, rowItem := range loadedEvents {
		if !rowItem.HasStarPos {
			continue
		}
		switch rowItem.Type {
		case journal.EventLocation:
			if len(rowItem.RawJSON) > 0 {
				var locationEvent journal.LocationEvent
				if json.Unmarshal(rowItem.RawJSON, &locationEvent) == nil && locationEvent.Multicrew {
					continue
				}
			}
			checkpoints = append(checkpoints, indexedStarPosition{eventIndex: index, position: rowItem.StarPos})
		case journal.EventFSDJump:
			var jumpEvent journal.FSDJumpEvent
			if json.Unmarshal(rowItem.RawJSON, &jumpEvent) != nil || jumpEvent.Multicrew {
				continue
			}
			checkpoints = append(checkpoints, indexedStarPosition{eventIndex: index, position: rowItem.StarPos})
		case journal.EventCarrierJump:
			checkpoints = append(checkpoints, indexedStarPosition{eventIndex: index, position: rowItem.StarPos})
		}
	}
	return checkpoints, true
}

func seedBatchTravelPosition(
	accumulator, priorSeed *computeAccumulator,
	checkpoints []indexedStarPosition,
	loadedEvents []replay.Row,
	window eventWindow,
) error {
	accumulator.previousPositionSeeded = true
	if window.after == "" || window.startIndex >= window.endIndex {
		return nil
	}
	firstCarrierIndex := -1
	for index := window.startIndex; index < window.endIndex; index++ {
		if loadedEvents[index].Type == journal.EventCarrierJump {
			firstCarrierIndex = index
			break
		}
	}
	if firstCarrierIndex < 0 {
		return nil
	}
	firstInWindow := sort.Search(len(checkpoints), func(index int) bool {
		return checkpoints[index].eventIndex >= window.startIndex
	})
	if firstInWindow < len(checkpoints) && checkpoints[firstInWindow].eventIndex < firstCarrierIndex {
		return nil
	}
	if firstInWindow > 0 {
		accumulator.previousPosition = checkpoints[firstInWindow-1].position
		accumulator.hasPreviousPosition = true
		return nil
	}
	if priorSeed.after == "" {
		return nil
	}
	if seedError := priorSeed.ensurePreviousPosition(); seedError != nil {
		return seedError
	}
	accumulator.previousPosition = priorSeed.previousPosition
	accumulator.hasPreviousPosition = priorSeed.hasPreviousPosition
	return nil
}

// ComputeExobiologyBatch returns Vista Genomics exobiology metrics for each
// range in ranges, preloading system populations and chronological scans once.
func (engine *Engine) ComputeExobiologyBatch(ranges []Range, filter *Filter) ([]ExobiologyMetrics, error) {
	if len(ranges) == 0 {
		return []ExobiologyMetrics{}, nil
	}
	if len(ranges) == 1 {
		singleMetrics, computeError := engine.ComputeExobiology(ranges[0], filter)
		if computeError != nil {
			return nil, computeError
		}
		return []ExobiologyMetrics{singleMetrics}, nil
	}
	scope := effectiveScope(engine.Scope, filter)
	windows, minAfter, maxUntil := buildBatchEventWindows(ranges)
	filterSet, prepareError := filter.prepare(engine.DB, engine.ModeLoader)
	if prepareError != nil {
		return nil, fmt.Errorf("prepare exobiology stats filter: %w", prepareError)
	}
	loadedEvents, loadError := replay.LoadEventsScoped(engine.DB, minAfter, maxUntil, ExobiologyReplayEvents, scope)
	if loadError != nil {
		return nil, fmt.Errorf("load exobiology stats events: %w", loadError)
	}
	results := make([]ExobiologyMetrics, len(ranges))
	if len(loadedEvents) == 0 {
		return results, nil
	}
	assignWindowSliceIndices(windows, loadedEvents)
	sessionForWindow, hasNonEmptyWindow, preloadPopError := engine.prepareExobiologyWindowSessions(windows, loadedEvents, scope)
	if preloadPopError != nil {
		return nil, preloadPopError
	}
	if !hasNonEmptyWindow {
		return results, nil
	}
	chronologicalScans, preloadScanError := engine.prepareExobiologyScans(maxUntil, loadedEvents, scope)
	if preloadScanError != nil {
		return nil, fmt.Errorf("prepare exobiology scans: %w", preloadScanError)
	}
	accumulator := computeAccumulator{
		engine:             engine,
		scope:              scope,
		filterSet:          filterSet,
		chronologicalScans: chronologicalScans,
	}
	for index, window := range windows {
		if window.startIndex >= window.endIndex {
			continue
		}
		var metrics Metrics
		accumulator.after = window.after
		accumulator.until = window.until
		accumulator.session = sessionForWindow(window)
		for eventIndex := window.startIndex; eventIndex < window.endIndex; eventIndex++ {
			if stepError := accumulator.processOrganic(loadedEvents[eventIndex], &metrics); stepError != nil {
				return nil, stepError
			}
		}
		results[index] = ExtractExobiologyMetrics(metrics)
	}
	return results, nil
}

func (engine *Engine) prepareExobiologyWindowSessions(
	windows []eventWindow,
	loadedEvents []replay.Row,
	scope replay.ProfileScope,
) (func(eventWindow) *replay.SessionState, bool, error) {
	hasNonEmpty := false
	hasUnboundedUntil := false
	minWindowUntil := ""
	maxWindowUntil := ""
	for _, window := range windows {
		if window.startIndex >= window.endIndex {
			continue
		}
		hasNonEmpty = true
		if window.until == "" {
			hasUnboundedUntil = true
			continue
		}
		if minWindowUntil == "" || window.until < minWindowUntil {
			minWindowUntil = window.until
		}
		if window.until > maxWindowUntil {
			maxWindowUntil = window.until
		}
	}
	if !hasNonEmpty {
		return nil, false, nil
	}
	seenSystems := make(map[int64]bool, len(loadedEvents)/4)
	systemAddresses := make([]int64, 0, len(loadedEvents)/4)
	for _, rowItem := range loadedEvents {
		if rowItem.SystemAddress.Valid && rowItem.SystemAddress.Int64 != 0 && !seenSystems[rowItem.SystemAddress.Int64] {
			seenSystems[rowItem.SystemAddress.Int64] = true
			systemAddresses = append(systemAddresses, rowItem.SystemAddress.Int64)
		}
	}
	basePopulations, preloadPopError := replay.LoadPopulationMapScoped(engine.DB, systemAddresses, minWindowUntil, scope)
	if preloadPopError != nil {
		return nil, false, fmt.Errorf("preload exobiology system populations: %w", preloadPopError)
	}
	var populationChanges map[int64][]replay.TimestampedPopulation
	if minWindowUntil != "" && (hasUnboundedUntil || minWindowUntil < maxWindowUntil) {
		changesUntil := maxWindowUntil
		if hasUnboundedUntil {
			changesUntil = ""
		}
		var changesError error
		populationChanges, changesError = replay.LoadPopulationChangesBetweenScoped(engine.DB, systemAddresses, minWindowUntil, changesUntil, scope)
		if changesError != nil {
			return nil, false, fmt.Errorf("load exobiology system population changes: %w", changesError)
		}
		pruneUnchangedPopulations(populationChanges, basePopulations)
	}
	sharedSession := replay.NewSessionState(engine.Odyssey, len(basePopulations))
	for address, population := range basePopulations {
		if population != 0 {
			sharedSession.ApplyFSDJumpEvent(&journal.FSDJumpEvent{SystemAddress: address, Population: population})
		}
	}
	if len(populationChanges) == 0 {
		return func(eventWindow) *replay.SessionState { return sharedSession }, true, nil
	}
	return func(window eventWindow) *replay.SessionState {
		return newWindowExobiologySession(
			engine.Odyssey,
			loadedEvents[window.startIndex:window.endIndex],
			window.until,
			sharedSession,
			basePopulations,
			populationChanges,
		)
	}, true, nil
}

func pruneUnchangedPopulations(
	populationChanges map[int64][]replay.TimestampedPopulation,
	basePopulations map[int64]int64,
) {
	for address, changes := range populationChanges {
		basePopulation := basePopulations[address]
		hasDifference := false
		for _, observation := range changes {
			if observation.Population != basePopulation {
				hasDifference = true
				break
			}
		}
		if !hasDifference {
			delete(populationChanges, address)
		}
	}
}

func newWindowExobiologySession(
	odyssey bool,
	windowEvents []replay.Row,
	windowUntil string,
	sharedSession *replay.SessionState,
	basePopulations map[int64]int64,
	populationChanges map[int64][]replay.TimestampedPopulation,
) *replay.SessionState {
	touchesChangedSystem := false
	for _, rowItem := range windowEvents {
		if rowItem.SystemAddress.Valid && rowItem.SystemAddress.Int64 != 0 && len(populationChanges[rowItem.SystemAddress.Int64]) > 0 {
			touchesChangedSystem = true
			break
		}
	}
	if !touchesChangedSystem {
		return sharedSession
	}
	session := replay.NewSessionState(odyssey, len(windowEvents)/4)
	seenWindowSystems := make(map[int64]bool, len(windowEvents)/4)
	for _, rowItem := range windowEvents {
		if !rowItem.SystemAddress.Valid || rowItem.SystemAddress.Int64 == 0 {
			continue
		}
		address := rowItem.SystemAddress.Int64
		if seenWindowSystems[address] {
			continue
		}
		seenWindowSystems[address] = true
		population := basePopulations[address]
		if changes := populationChanges[address]; len(changes) > 0 {
			if windowUntil == "" {
				population = changes[len(changes)-1].Population
			} else if nextChange := sort.Search(len(changes), func(index int) bool {
				return changes[index].Timestamp > windowUntil
			}); nextChange > 0 {
				population = changes[nextChange-1].Population
			}
		}
		if population != 0 {
			session.ApplyFSDJumpEvent(&journal.FSDJumpEvent{SystemAddress: address, Population: population})
		}
	}
	return session
}

// ComputeRealizationBatch returns RealizationBreakdown entries for each range
// in ranges, loading the realization ledger and mode filter once.
func (engine *Engine) ComputeRealizationBatch(ranges []Range, filter *Filter) ([]RealizationBreakdown, error) {
	if len(ranges) == 0 {
		return []RealizationBreakdown{}, nil
	}
	if len(ranges) == 1 {
		singleBreakdown, computeError := engine.ComputeRealization(ranges[0], filter)
		if computeError != nil {
			return nil, computeError
		}
		return []RealizationBreakdown{singleBreakdown}, nil
	}
	ledger, buildError := engine.loadLedger()
	if buildError != nil {
		return nil, buildError
	}
	var allowDiscovery func(timestamp string) bool
	if filter != nil && filter.Enabled {
		filterSet, prepareError := filter.prepare(engine.DB, engine.ModeLoader)
		if prepareError != nil {
			return nil, prepareError
		}
		allowDiscovery = func(timestamp string) bool {
			return filterSet.allow(timestamp, true)
		}
	}
	scope := effectiveScope(engine.Scope, filter)
	results := make([]RealizationBreakdown, len(ranges))
	for index, timeRange := range ranges {
		after, until := timeRange.bounds()
		results[index] = ledger.BreakdownForScope(after, until, scope, allowDiscovery)
	}
	return results, nil
}
