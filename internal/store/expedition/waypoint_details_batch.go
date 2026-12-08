package expedition

import (
	"database/sql"

	"planisphere/internal/projections"
	"planisphere/internal/replay"
	replaystats "planisphere/internal/replay/stats"
)

func extractPlanRows(planRows []RowView) []Row {
	rows := make([]Row, len(planRows))
	for index := range planRows {
		rows[index] = planRows[index].Row
	}
	return rows
}

func resolveRowWaypointState(rows []Row) (*Row, int64) {
	var nextWaypointID int64
	for index := range rows {
		if rows[index].IsWaypoint() && rows[index].VisitedAt == "" {
			nextWaypointID = rows[index].ID
			break
		}
	}
	latestVisitedRow, _ := latestVisitedWaypoint(rows)
	return latestVisitedRow, nextWaypointID
}

func computeIndexedLegRangeSpan(legRanges []replaystats.Range, indices []int) (string, string) {
	earliestAfter := legRanges[indices[0]].After
	latestUntil := ""
	hasOpenEnd := false
	for _, index := range indices {
		legRange := legRanges[index]
		if legRange.After < earliestAfter {
			earliestAfter = legRange.After
		}
		if legRange.Until == "" {
			hasOpenEnd = true
		} else if !hasOpenEnd && (latestUntil == "" || legRange.Until > latestUntil) {
			latestUntil = legRange.Until
		}
	}
	if hasOpenEnd {
		latestUntil = ""
	}
	return earliestAfter, latestUntil
}

func resolveBatchLegTimelines(expeditionProjections *Projections, rowDetails []WaypointDetails, legRanges []replaystats.Range, scope replay.ProfileScope) ([][]replay.ShipSwitch, error) {
	legTimelines := make([][]replay.ShipSwitch, len(rowDetails))
	uncachedIndices := make([]int, 0, len(rowDetails))
	for index := range rowDetails {
		if rowDetails[index].Metrics.Jumps <= 0 {
			continue
		}
		legRange := legRanges[index]
		if warmTimeline, warm := expeditionProjections.ShipHistory.PeekScoped(legRange.After, legRange.Until, scope); warm {
			legTimelines[index] = warmTimeline
			continue
		}
		uncachedIndices = append(uncachedIndices, index)
	}
	if len(uncachedIndices) == 0 {
		return legTimelines, nil
	}
	uncachedEarliestAfter, uncachedLatestUntil := computeIndexedLegRangeSpan(legRanges, uncachedIndices)
	sharedTimeline, timelineError := expeditionProjections.ShipHistory.TimelineScoped(uncachedEarliestAfter, uncachedLatestUntil, scope)
	if timelineError != nil {
		return nil, timelineError
	}
	for _, index := range uncachedIndices {
		legTimelines[index] = sliceShipTimelineForLeg(sharedTimeline, legRanges[index].After, legRanges[index].Until)
	}
	return legTimelines, nil
}

func populateBatchLegShipsUsed(
	dbConn *sql.DB,
	expeditionProjections *Projections,
	rowDetails []WaypointDetails,
	legRanges []replaystats.Range,
	scope replay.ProfileScope,
) error {
	legTimelines, timelineError := resolveBatchLegTimelines(expeditionProjections, rowDetails, legRanges, scope)
	if timelineError != nil {
		return timelineError
	}
	var jumpTimestampIndices []int
	for index := range rowDetails {
		if rowDetails[index].Metrics.Jumps <= 0 {
			continue
		}
		legTimeline := legTimelines[index]
		distinctHulls, singleLeadingHull := distinctTimelineHulls(legTimeline)
		if len(distinctHulls) == 0 {
			continue
		}
		if singleLeadingHull && legTimeline[0].Timestamp <= legRanges[index].After {
			rowDetails[index].ShipsUsed = distinctHulls
			continue
		}
		jumpTimestampIndices = append(jumpTimestampIndices, index)
	}
	if len(jumpTimestampIndices) == 0 {
		return nil
	}
	jumpEarliestAfter, jumpLatestUntil := computeIndexedLegRangeSpan(legRanges, jumpTimestampIndices)
	recoveredJumps, recoverError := expeditionProjections.RecoveredJumps.InRangeScoped(jumpEarliestAfter, jumpLatestUntil, scope)
	if recoverError != nil {
		return recoverError
	}
	sharedJumpTimestamps, jumpError := replay.QueryJumpTimestampsScoped(dbConn, jumpEarliestAfter, jumpLatestUntil, recoveredJumps, scope)
	if jumpError != nil {
		return jumpError
	}
	for _, index := range jumpTimestampIndices {
		rowDetails[index].ShipsUsed = extractTransitionHullNames(
			legTimelines[index], sharedJumpTimestamps, legRanges[index].After, legRanges[index].Until,
		)
	}
	return nil
}

func allLegPlaySessionsWarm(playSessions *projections.PlaySessions, rowDetails []WaypointDetails, scope replay.ProfileScope) bool {
	for index := range rowDetails {
		if _, warm := playSessions.PeekScoped(rowDetails[index].From, rowDetails[index].To, scope); !warm {
			return false
		}
	}
	return true
}

func preloadUnifiedOriginAndLegSessions(
	playSessions *projections.PlaySessions,
	firstTimestamp, originTo string,
	baselineScope, expeditionScope replay.ProfileScope,
	rowDetails []WaypointDetails,
) ([]replay.PlaySession, bool, error) {
	if playSessions == nil || originTo == "" || len(rowDetails) == 0 ||
		baselineScope.CacheKeySuffix() != expeditionScope.CacheKeySuffix() {
		return nil, false, nil
	}
	if _, latestTo := computeBatchPlaySpan(rowDetails, nil); latestTo != "" {
		unifiedTo := max(originTo, latestTo)
		if cachedUnified, warm := playSessions.PeekScoped("", unifiedTo, expeditionScope); warm {
			return cachedUnified, true, nil
		}
		_, originWarm := playSessions.PeekScoped(firstTimestamp, originTo, baselineScope)
		if !originWarm && !allLegPlaySessionsWarm(playSessions, rowDetails, expeditionScope) {
			sessions, sessionError := playSessions.SessionsScoped("", unifiedTo, expeditionScope)
			return sessions, sessionError == nil, sessionError
		}
	}
	return nil, false, nil
}

func buildOriginBaselineDetails(
	dbConn *sql.DB,
	expeditionRecord Expedition,
	originRow *Row,
	rowDetails []WaypointDetails,
	expeditionScope replay.ProfileScope,
	expeditionProjections *Projections,
) (*WaypointDetails, []replay.PlaySession, bool, error) {
	if originRow == nil {
		return nil, nil, false, nil
	}
	baselineScope := resolveOriginBaselineScope(dbConn, expeditionRecord)
	firstTimestamp := replay.FirstEventTimestampScoped(dbConn, baselineScope)
	preloadedSessions, hasPreloadedSessions, preloadError := preloadUnifiedOriginAndLegSessions(
		expeditionProjections.PlaySessions, firstTimestamp, originRow.DepartedAt, baselineScope, expeditionScope, rowDetails,
	)
	if preloadError != nil {
		return nil, nil, false, preloadError
	}
	originDetails := WaypointDetails{RowID: originRow.ID, Number: 1, ShipsUsed: []string{}}
	if originError := populateOriginWaypointDetails(
		firstTimestamp, baselineScope, *originRow, &originDetails, expeditionProjections, preloadedSessions, hasPreloadedSessions,
	); originError != nil {
		return nil, nil, false, originError
	}
	originDetails.Elapsed = formatLegElapsed(originDetails.From, originDetails.To)
	return &originDetails, preloadedSessions, hasPreloadedSessions, nil
}

func populateBatchWindowTelemetry(
	expeditionProjections *Projections,
	legRanges []replaystats.Range,
	scope replay.ProfileScope,
	rowDetails []WaypointDetails,
) error {
	if len(legRanges) == 0 {
		return nil
	}
	var filter *replaystats.Filter
	if !scope.IsAllEnabled() {
		filter = &replaystats.Filter{Scope: scope}
	}
	summaries, computeError := expeditionProjections.TimeRangeStats.ComputeBatch(legRanges, filter)
	if computeError != nil {
		return computeError
	}
	for index := range summaries {
		rowDetails[index].Metrics = summaries[index].Metrics
		rowDetails[index].Realization = summaries[index].Realization
	}
	return nil
}

func computeSelectedWaypointDetails(
	dbConn *sql.DB,
	expeditionRecord Expedition,
	rows []Row,
	requestedIDSet map[int64]bool,
	expeditionProjections *Projections,
) (*WaypointDetails, []WaypointDetails, error) {
	expScope := expeditionRecord.ProfileScope()
	latestVisitedRow, nextWaypointID := resolveRowWaypointState(rows)
	precedingByRowID := indexPrecedingVisitedWaypoints(rows)
	legCapacity := max(len(rows)-1, 0)
	if requestedIDSet != nil {
		legCapacity = min(legCapacity, len(requestedIDSet))
	}
	rowDetails := make([]WaypointDetails, 0, legCapacity)
	legRanges := make([]replaystats.Range, 0, legCapacity)
	var originRow *Row

	waypointNumber := 0
	for index := range rows {
		targetRow := rows[index]
		if !targetRow.IsWaypoint() {
			continue
		}
		waypointNumber++
		if requestedIDSet != nil && !requestedIDSet[targetRow.ID] {
			continue
		}
		if !isWaypointDetailsEligible(expeditionRecord, targetRow, latestVisitedRow, nextWaypointID) {
			continue
		}
		if waypointNumber == 1 {
			originRow = &rows[index]
			continue
		}
		precedingRow := latestVisitedRow
		if targetRow.VisitedAt != "" {
			precedingRow = precedingByRowID[targetRow.ID]
		}
		waypointDetails := WaypointDetails{RowID: targetRow.ID, Number: waypointNumber, ShipsUsed: []string{}}
		legRange := populateLegWindowBounds(expeditionRecord, targetRow, precedingRow, &waypointDetails)
		rowDetails = append(rowDetails, waypointDetails)
		legRanges = append(legRanges, legRange)
	}
	if telemetryError := populateBatchWindowTelemetry(expeditionProjections, legRanges, expScope, rowDetails); telemetryError != nil {
		return nil, nil, telemetryError
	}
	originBaseline, preloadedSessions, hasPreloadedSessions, originError := buildOriginBaselineDetails(
		dbConn, expeditionRecord, originRow, rowDetails, expScope, expeditionProjections,
	)
	if originError != nil {
		return nil, nil, originError
	}
	if shipsError := populateBatchLegShipsUsed(dbConn, expeditionProjections, rowDetails, legRanges, expScope); shipsError != nil {
		return nil, nil, shipsError
	}
	if playError := populateBatchLegPlayDurations(expeditionProjections, rowDetails, expScope, preloadedSessions, hasPreloadedSessions); playError != nil {
		return nil, nil, playError
	}
	for index := range rowDetails {
		rowDetails[index].Elapsed = formatLegElapsed(rowDetails[index].From, rowDetails[index].To)
		applyLegTransitElapsed(&rowDetails[index])
	}
	return originBaseline, rowDetails, nil
}

// DetailsBatch computes the origin baseline (when Waypoint #1 is visited) and
// ordered leg details (visited non-origin waypoints plus any eligible active
// current leg) directly from planView without re-querying expedition or row
// tables, batching time-range telemetry, ship timeline, jump timestamp, and
// play-session lookups across all legs.
func DetailsBatch(dbConn *sql.DB, planView PlanView, expeditionProjections *Projections) (*WaypointDetails, []WaypointDetails, error) {
	if validationError := validateDetailsProjections(expeditionProjections); validationError != nil {
		return nil, nil, validationError
	}
	return computeSelectedWaypointDetails(dbConn, planView.Expedition, extractPlanRows(planView.Rows), nil, expeditionProjections)
}

// DetailsForRows computes drawer payloads for the unique eligible waypoint
// rowIDs belonging to expeditionID, loading the expedition and row table once
// and batching telemetry, ship timeline, jump timestamp, and play-session queries.
func DetailsForRows(dbConn *sql.DB, expeditionID int64, rowIDs []int64, expeditionProjections *Projections) ([]WaypointDetails, error) {
	if validationError := validateDetailsProjections(expeditionProjections); validationError != nil {
		return nil, validationError
	}
	if len(rowIDs) == 0 {
		return []WaypointDetails{}, nil
	}
	expeditionRecord, expError := Get(dbConn, expeditionID)
	if expError != nil {
		return nil, expError
	}
	rows, listError := ListRows(dbConn, expeditionID)
	if listError != nil {
		return nil, listError
	}
	requestedIDSet := make(map[int64]bool, len(rowIDs))
	for _, rowID := range rowIDs {
		requestedIDSet[rowID] = true
	}
	originBaseline, legDetails, batchError := computeSelectedWaypointDetails(
		dbConn, expeditionRecord, rows, requestedIDSet, expeditionProjections,
	)
	if batchError != nil {
		return nil, batchError
	}
	detailsByRowID := make(map[int64]WaypointDetails, len(legDetails)+1)
	if originBaseline != nil {
		detailsByRowID[originBaseline.RowID] = *originBaseline
	}
	for _, detail := range legDetails {
		detailsByRowID[detail.RowID] = detail
	}
	results := make([]WaypointDetails, 0, len(detailsByRowID))
	for _, rowID := range rowIDs {
		if detail, exists := detailsByRowID[rowID]; exists {
			results = append(results, detail)
			delete(detailsByRowID, rowID)
		}
	}
	return results, nil
}

func computeBatchPlaySpan(rowDetails []WaypointDetails, indices []int) (string, string) {
	earliestFrom, latestTo := "", ""
	hasStart, hasOpenEnd := false, false
	visitLeg := func(leg WaypointDetails) {
		if !hasStart || leg.From < earliestFrom {
			earliestFrom, hasStart = leg.From, true
		}
		if leg.To == "" {
			hasOpenEnd = true
		} else if !hasOpenEnd && (latestTo == "" || leg.To > latestTo) {
			latestTo = leg.To
		}
	}
	if indices == nil {
		for index := range rowDetails {
			visitLeg(rowDetails[index])
		}
	} else {
		for _, index := range indices {
			visitLeg(rowDetails[index])
		}
	}
	if hasOpenEnd {
		latestTo = ""
	}
	return earliestFrom, latestTo
}

func populateBatchLegPlayDurations(
	expeditionProjections *Projections,
	rowDetails []WaypointDetails,
	scope replay.ProfileScope,
	preloadedSessions []replay.PlaySession,
	hasPreloadedSessions bool,
) error {
	if expeditionProjections.PlaySessions == nil || len(rowDetails) == 0 {
		return nil
	}
	if hasPreloadedSessions {
		for index := range rowDetails {
			applyLegPlayDurations(&rowDetails[index], preloadedSessions)
		}
		return nil
	}
	uncachedIndices := make([]int, 0, len(rowDetails))
	for index := range rowDetails {
		if warmSessions, warm := expeditionProjections.PlaySessions.PeekScoped(rowDetails[index].From, rowDetails[index].To, scope); warm {
			applyLegPlayDurations(&rowDetails[index], warmSessions)
			continue
		}
		uncachedIndices = append(uncachedIndices, index)
	}
	if len(uncachedIndices) == 0 {
		return nil
	}
	earliestFrom, latestTo := computeBatchPlaySpan(rowDetails, uncachedIndices)
	sharedSessions, sessionError := expeditionProjections.PlaySessions.SessionsScoped(earliestFrom, latestTo, scope)
	if sessionError != nil {
		return sessionError
	}
	for _, index := range uncachedIndices {
		applyLegPlayDurations(&rowDetails[index], sharedSessions)
	}
	return nil
}
