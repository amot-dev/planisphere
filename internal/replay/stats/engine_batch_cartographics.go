package stats

import (
	"encoding/json"
	"fmt"
	"sort"

	"planisphere/internal/replay"
	"planisphere/internal/sources/journal"
)

type indexedRawPayload struct {
	eventIndex int
	rawJSON    json.RawMessage
}

type indexedPopulation struct {
	eventIndex int
	population int64
}

type indexedBodyScan struct {
	eventIndex int
	scan       *journal.ScanEvent
}

type cartographicsBatchContext struct {
	priorLoadGameJSON    []byte
	loadGameCheckpoints  []indexedRawPayload
	arrivalPopBySystem   map[int64][]indexedPopulation
	priorPopAtMinAfter   map[int64]int64
	inWindowScansByBody  map[bodyKey][]indexedBodyScan
	priorScansAtMinAfter map[bodyKey]*journal.ScanEvent
}

// ComputeCartographicsBatch returns Universal Cartographics scan and mapping
// metrics for each range in ranges from a single bounding replay query.
func (engine *Engine) ComputeCartographicsBatch(ranges []Range, filter *Filter) ([]CartographicsMetrics, error) {
	if len(ranges) == 0 {
		return []CartographicsMetrics{}, nil
	}
	if len(ranges) == 1 {
		singleMetrics, computeError := engine.ComputeCartographics(ranges[0], filter)
		if computeError != nil {
			return nil, computeError
		}
		return []CartographicsMetrics{singleMetrics}, nil
	}
	scope := effectiveScope(engine.Scope, filter)
	windows, minAfter, maxUntil := buildBatchEventWindows(ranges)
	filterSet, prepareError := filter.prepare(engine.DB, engine.ModeLoader)
	if prepareError != nil {
		return nil, fmt.Errorf("prepare cartographics stats filter: %w", prepareError)
	}
	loadedEvents, loadError := replay.LoadEventsScoped(engine.DB, minAfter, maxUntil, CartographicsReplayEvents, scope)
	if loadError != nil {
		return nil, fmt.Errorf("load cartographics stats events: %w", loadError)
	}
	results := make([]CartographicsMetrics, len(ranges))
	if len(loadedEvents) == 0 {
		return results, nil
	}
	assignWindowSliceIndices(windows, loadedEvents)
	batchContext, contextError := engine.prepareCartographicsBatchContext(minAfter, loadedEvents, scope)
	if contextError != nil {
		return nil, contextError
	}
	lookupParentScan := func(key bodyKey, timestamp string) *journal.ScanEvent {
		return batchContext.lookupParentScan(loadedEvents, key, timestamp)
	}

	for index, window := range windows {
		windowLen := window.endIndex - window.startIndex
		if windowLen <= 0 {
			continue
		}
		windowEvents := loadedEvents[window.startIndex:window.endIndex]
		session := engine.newSeededCartographicsSession(window, windowEvents, batchContext)
		var metrics Metrics
		accumulator := computeAccumulator{
			engine:           engine,
			scope:            scope,
			after:            window.after,
			until:            window.until,
			filterSet:        filterSet,
			session:          session,
			scans:            make(map[bodyKey]*journal.ScanEvent),
			missingScans:     make(map[bodyKey]bool),
			lookupParentScan: lookupParentScan,
			scannedBodies:    make(map[bodyKey]bool, windowLen/2),
			mappedBodies:     make(map[bodyKey]bool, windowLen/8),
		}
		for eventIndex := window.startIndex; eventIndex < window.endIndex; eventIndex++ {
			if stepError := accumulator.processCartographicsEvent(loadedEvents[eventIndex], &metrics); stepError != nil {
				return nil, stepError
			}
		}
		results[index] = ExtractCartographicsMetrics(metrics)
	}
	return results, nil
}

func (engine *Engine) prepareCartographicsBatchContext(
	minAfter string,
	loadedEvents []replay.Row,
	scope replay.ProfileScope,
) (*cartographicsBatchContext, error) {
	scannedSystems := make(map[int64]bool)
	mappedBodies := make(map[bodyKey]bool)
	for _, rowItem := range loadedEvents {
		if (rowItem.Type == journal.EventScan || rowItem.Type == journal.EventSAAScanComplete) &&
			rowItem.SystemAddress.Valid && rowItem.SystemAddress.Int64 != 0 {
			scannedSystems[rowItem.SystemAddress.Int64] = true
		}
		if rowItem.Type == journal.EventSAAScanComplete && rowItem.SystemAddress.Valid && rowItem.BodyID.Valid {
			mappedBodies[bodyKey{rowItem.SystemAddress.Int64, rowItem.BodyID.Int64}] = true
		}
	}

	batchContext := &cartographicsBatchContext{
		arrivalPopBySystem:  make(map[int64][]indexedPopulation, len(scannedSystems)),
		inWindowScansByBody: make(map[bodyKey][]indexedBodyScan, len(mappedBodies)),
	}
	if minAfter != "" && engine.Odyssey {
		baseSession := replay.NewSessionState(true, 16)
		if seedError := replay.SeedLoadGameBeforeScoped(engine.DB, minAfter, baseSession, scope); seedError != nil {
			return nil, fmt.Errorf("seed initial loadgame state: %w", seedError)
		}
		if baseSession.OdysseyAt("2000-01-01T00:00:00Z") {
			batchContext.priorLoadGameJSON = []byte(`{"Odyssey":true}`)
		} else if !baseSession.OdysseyAt("2099-01-01T00:00:00Z") {
			batchContext.priorLoadGameJSON = []byte(`{"Odyssey":false}`)
		}
	}

	priorPopAddresses, priorScanKeys := batchContext.indexEventsAndCollectPriors(loadedEvents, scannedSystems, mappedBodies)
	if minAfter != "" && len(priorPopAddresses) > 0 {
		populations, loadError := replay.LoadPopulationMapScoped(engine.DB, priorPopAddresses, minAfter, scope)
		if loadError != nil {
			return nil, fmt.Errorf("preload system populations: %w", loadError)
		}
		batchContext.priorPopAtMinAfter = populations
	}
	if minAfter != "" && len(priorScanKeys) > 0 {
		preloadedScans, preloadError := engine.preloadScans(priorScanKeys, minAfter, scope)
		if preloadError != nil {
			return nil, fmt.Errorf("prepare cartographics scans: %w", preloadError)
		}
		batchContext.priorScansAtMinAfter = preloadedScans
	}
	return batchContext, nil
}

func (batchContext *cartographicsBatchContext) indexEventsAndCollectPriors(
	loadedEvents []replay.Row,
	scannedSystems map[int64]bool,
	mappedBodies map[bodyKey]bool,
) ([]int64, []bodyKey) {
	seenPriorPop := make(map[int64]bool)
	var priorPopAddresses []int64
	seenPriorScan := make(map[bodyKey]bool)
	var priorScanKeys []bodyKey

	for index, rowItem := range loadedEvents {
		switch rowItem.Type {
		case journal.EventLoadGame:
			batchContext.loadGameCheckpoints = append(batchContext.loadGameCheckpoints, indexedRawPayload{
				eventIndex: index,
				rawJSON:    rowItem.RawJSON,
			})
		case journal.EventFSDJump, journal.EventLocation, journal.EventCarrierJump:
			if rowItem.SystemAddress.Valid && scannedSystems[rowItem.SystemAddress.Int64] {
				var populationPayload struct {
					Population int64 `json:"Population"`
				}
				if json.Unmarshal(rowItem.RawJSON, &populationPayload) == nil {
					address := rowItem.SystemAddress.Int64
					batchContext.arrivalPopBySystem[address] = append(batchContext.arrivalPopBySystem[address], indexedPopulation{
						eventIndex: index,
						population: populationPayload.Population,
					})
				}
			}
		case journal.EventScan:
			if rowItem.SystemAddress.Valid && rowItem.SystemAddress.Int64 != 0 {
				address := rowItem.SystemAddress.Int64
				if len(batchContext.arrivalPopBySystem[address]) == 0 && !seenPriorPop[address] {
					seenPriorPop[address] = true
					priorPopAddresses = append(priorPopAddresses, address)
				}
			}
			if rowItem.SystemAddress.Valid && rowItem.BodyID.Valid {
				key := bodyKey{rowItem.SystemAddress.Int64, rowItem.BodyID.Int64}
				if mappedBodies[key] {
					var scanEvent journal.ScanEvent
					if json.Unmarshal(rowItem.RawJSON, &scanEvent) == nil {
						batchContext.inWindowScansByBody[key] = append(batchContext.inWindowScansByBody[key], indexedBodyScan{
							eventIndex: index,
							scan:       &scanEvent,
						})
					}
				}
			}
		case journal.EventSAAScanComplete:
			if rowItem.SystemAddress.Valid && rowItem.SystemAddress.Int64 != 0 {
				address := rowItem.SystemAddress.Int64
				if len(batchContext.arrivalPopBySystem[address]) == 0 && !seenPriorPop[address] {
					seenPriorPop[address] = true
					priorPopAddresses = append(priorPopAddresses, address)
				}
			}
			if rowItem.SystemAddress.Valid && rowItem.BodyID.Valid {
				key := bodyKey{rowItem.SystemAddress.Int64, rowItem.BodyID.Int64}
				if len(batchContext.inWindowScansByBody[key]) == 0 && !seenPriorScan[key] {
					seenPriorScan[key] = true
					priorScanKeys = append(priorScanKeys, key)
				}
			}
		}
	}
	return priorPopAddresses, priorScanKeys
}

func (batchContext *cartographicsBatchContext) lookupParentScan(
	loadedEvents []replay.Row,
	key bodyKey,
	timestamp string,
) *journal.ScanEvent {
	bodyScans := batchContext.inWindowScansByBody[key]
	nextScan := sort.Search(len(bodyScans), func(index int) bool {
		return loadedEvents[bodyScans[index].eventIndex].Timestamp > timestamp
	})
	if nextScan > 0 {
		return bodyScans[nextScan-1].scan
	}
	return batchContext.priorScansAtMinAfter[key]
}

func (engine *Engine) newSeededCartographicsSession(
	window eventWindow,
	windowEvents []replay.Row,
	batchContext *cartographicsBatchContext,
) *replay.SessionState {
	session := replay.NewSessionState(engine.Odyssey, len(windowEvents)/8)
	if window.after == "" {
		return session
	}
	nextLoadGame := sort.Search(len(batchContext.loadGameCheckpoints), func(index int) bool {
		return batchContext.loadGameCheckpoints[index].eventIndex >= window.startIndex
	})
	if nextLoadGame > 0 {
		session.ApplyLoadGame(batchContext.loadGameCheckpoints[nextLoadGame-1].rawJSON)
	} else if len(batchContext.priorLoadGameJSON) > 0 {
		session.ApplyLoadGame(batchContext.priorLoadGameJSON)
	}
	for _, address := range collectUnseenWindowSystems(windowEvents) {
		arrivals := batchContext.arrivalPopBySystem[address]
		nextArrival := sort.Search(len(arrivals), func(index int) bool {
			return arrivals[index].eventIndex >= window.startIndex
		})
		population := batchContext.priorPopAtMinAfter[address]
		if nextArrival > 0 {
			population = arrivals[nextArrival-1].population
		}
		if population != 0 {
			session.ApplyFSDJumpEvent(&journal.FSDJumpEvent{SystemAddress: address, Population: population})
		}
	}
	return session
}

func collectUnseenWindowSystems(windowEvents []replay.Row) []int64 {
	seenArrivals := make(map[int64]bool)
	for _, rowItem := range windowEvents {
		switch rowItem.Type {
		case journal.EventFSDJump, journal.EventLocation, journal.EventCarrierJump:
			if rowItem.SystemAddress.Valid && rowItem.SystemAddress.Int64 != 0 {
				seenArrivals[rowItem.SystemAddress.Int64] = true
			}
		}
	}
	var missingAddresses []int64
	missingSet := make(map[int64]bool)
	for _, rowItem := range windowEvents {
		switch rowItem.Type {
		case journal.EventScan, journal.EventSAAScanComplete:
			if rowItem.SystemAddress.Valid && rowItem.SystemAddress.Int64 != 0 {
				address := rowItem.SystemAddress.Int64
				if !seenArrivals[address] && !missingSet[address] {
					missingSet[address] = true
					missingAddresses = append(missingAddresses, address)
				}
			}
		}
	}
	return missingAddresses
}
