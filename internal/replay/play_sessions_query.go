package replay

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"

	"planisphere/internal/core/db"
	"planisphere/internal/sources/journal"
)

var (
	playSessionMarkerEvents   = journal.NewEventSet(journal.EventLoadGame, journal.EventStatistics, journal.EventShutdown, journal.EventMusic)
	playSessionPayloadEvents  = journal.NewEventSet(journal.EventStatistics, journal.EventMusic)
	nonGameplayBoundaryEvents = journal.NewEventSet(
		journal.EventCommander, journal.EventClearSavedGame, journal.EventNewCommander, journal.EventShutdown, journal.EventMusic,
	)
)

type targetProfileContext struct {
	targetIDs          []int64
	targetIDSet        map[int64]bool
	satisfiedCount     int
	canEarlyExitOnFull bool
}

func (context *targetProfileContext) markSatisfied(profileID int64) bool {
	if profileID <= 0 || !context.targetIDSet[profileID] {
		return false
	}
	context.satisfiedCount++
	return context.canEarlyExitOnFull && context.satisfiedCount >= len(context.targetIDs)
}

func loadTargetProfileContext(queryer db.Queryer, scope ProfileScope) (targetProfileContext, error) {
	var targetIDs []int64
	hasUnresolvedRows := false
	if !scope.IsAllEnabled() {
		targetIDs = scope.normalizedIDs()
	} else {
		rows, queryError := queryer.Query(`SELECT id FROM commander_profiles WHERE enabled != 0`)
		if queryError != nil {
			return targetProfileContext{}, fmt.Errorf("query enabled commander profiles: %w", queryError)
		}
		defer rows.Close()
		for rows.Next() {
			var profileID int64
			if scanError := rows.Scan(&profileID); scanError != nil {
				return targetProfileContext{}, fmt.Errorf("scan enabled commander profile: %w", scanError)
			}
			targetIDs = append(targetIDs, profileID)
		}
		if iterError := rows.Err(); iterError != nil {
			return targetProfileContext{}, iterError
		}
		var unresolvedFlag int
		if err := queryer.QueryRow(`SELECT EXISTS(SELECT 1 FROM journal_events WHERE profile_id = 0)`).Scan(&unresolvedFlag); err != nil {
			return targetProfileContext{}, fmt.Errorf("check unresolved profile rows: %w", err)
		}
		hasUnresolvedRows = unresolvedFlag != 0
	}
	idSet := make(map[int64]bool, len(targetIDs))
	for _, profileID := range targetIDs {
		idSet[profileID] = true
	}
	return targetProfileContext{targetIDs: targetIDs, targetIDSet: idSet, canEarlyExitOnFull: !hasUnresolvedRows && len(targetIDs) > 0}, nil
}

func loadCareerAnchors(queryer db.Queryer, scope ProfileScope) (map[playProfileKey]careerStatAnchor, string, []int64, error) {
	targetContext, targetError := loadTargetProfileContext(queryer, scope)
	if targetError != nil {
		return nil, "", nil, targetError
	}
	query := `SELECT timestamp, COALESCE(profile_id, 0), COALESCE(commander, ''), raw_json
		FROM journal_events WHERE event = '` + journal.EventName(journal.EventStatistics) + `'` +
		playSessionScopeClause(queryer, scope, "") + ` ORDER BY timestamp DESC, id DESC`

	rows, queryError := queryer.Query(query)
	if queryError != nil {
		return nil, "", nil, fmt.Errorf("query latest Statistics Time_Played: %w", queryError)
	}
	defer rows.Close()

	anchors := make(map[playProfileKey]careerStatAnchor)
	earliestAnchor := ""
	for rows.Next() {
		var timestamp, commander, rawJSON string
		var profileID int64
		if scanError := rows.Scan(&timestamp, &profileID, &commander, &rawJSON); scanError != nil {
			return nil, "", nil, fmt.Errorf("scan Statistics Time_Played: %w", scanError)
		}
		profileKey := makePlayProfileKey(profileID, commander)
		if anchors[profileKey].timestamp != "" {
			continue
		}
		seconds, valid := parseTimePlayed(rawJSON)
		if !valid {
			continue
		}
		anchors[profileKey] = careerStatAnchor{timestamp: timestamp, seconds: seconds}
		if earliestAnchor == "" || timestamp < earliestAnchor {
			earliestAnchor = timestamp
		}
		if targetContext.markSatisfied(profileID) {
			break
		}
	}
	if iterError := rows.Err(); iterError != nil {
		return nil, "", nil, iterError
	}

	var uncoveredIDs []int64
	if len(anchors) > 0 {
		for _, profileID := range targetContext.targetIDs {
			if anchors[playProfileKey{profileID: profileID}].timestamp == "" {
				uncoveredIDs = append(uncoveredIDs, profileID)
			}
		}
	}
	return anchors, earliestAnchor, uncoveredIDs, nil
}

func resolveSessionSeedStart(queryer db.Queryer, startTimestamp string, scope ProfileScope) (string, error) {
	if startTimestamp == "" {
		return "", nil
	}
	targetContext, targetError := loadTargetProfileContext(queryer, scope)
	if targetError != nil {
		return "", targetError
	}
	query := `SELECT
		CASE WHEN COALESCE(f.first_timestamp, '') != '' AND f.first_timestamp < j.timestamp
			THEN f.first_timestamp ELSE j.timestamp END,
		COALESCE(j.profile_id, 0), COALESCE(j.commander, '')
		FROM journal_events j LEFT JOIN ingested_journals f ON f.file_name = j.source_file
		WHERE j.event = '` + journal.EventName(journal.EventLoadGame) + `' AND j.timestamp < ?` +
		playSessionScopeClause(queryer, scope, "j") + ` ORDER BY j.timestamp DESC, j.id DESC`

	rows, queryError := queryer.Query(query, startTimestamp)
	if queryError != nil {
		return "", fmt.Errorf("query preceding LoadGame seed: %w", queryError)
	}
	defer rows.Close()

	earliestSeed := startTimestamp
	seenProfiles := make(map[playProfileKey]bool)
	for rows.Next() {
		var seedTimestamp, commander string
		var profileID int64
		if scanError := rows.Scan(&seedTimestamp, &profileID, &commander); scanError != nil {
			return "", fmt.Errorf("scan preceding LoadGame seed: %w", scanError)
		}
		profileKey := makePlayProfileKey(profileID, commander)
		if seenProfiles[profileKey] {
			continue
		}
		seenProfiles[profileKey] = true
		earliestSeed = min(earliestSeed, seedTimestamp)
		if targetContext.markSatisfied(profileID) {
			break
		}
	}
	return earliestSeed, rows.Err()
}

func loadIngestedJournalMeta(queryer db.Queryer) (map[string]journalFileMeta, error) {
	rows, queryError := queryer.Query(`SELECT file_name, COALESCE(part, 1), COALESCE(continued_part, 0),
		COALESCE(first_timestamp, ''), COALESCE(last_timestamp, ''),
		COALESCE(last_commander, ''), COALESCE(last_fid, ''), COALESCE(universe, 'live')
		FROM ingested_journals`)
	if queryError != nil {
		return nil, fmt.Errorf("query ingested journal rollover metadata: %w", queryError)
	}
	defer rows.Close()

	metaByName := make(map[string]journalFileMeta, 128)
	entries := make([]ingestedRolloverRow, 0, 128)
	for rows.Next() {
		var fileName, firstTimestamp, lastTimestamp, lastCommander, lastFID, universe string
		var part, continuedPart int
		if scanError := rows.Scan(&fileName, &part, &continuedPart, &firstTimestamp, &lastTimestamp, &lastCommander, &lastFID, &universe); scanError != nil {
			return nil, fmt.Errorf("scan ingested journal rollover metadata: %w", scanError)
		}
		prefix, parsedPart, _ := db.ParseJournalFilenamePart(fileName)
		normalizedPart := max(part, parsedPart, 1)
		utcStart := cmp.Or(firstTimestamp, lastTimestamp)
		metaByName[fileName] = journalFileMeta{
			firstTimestamp: utcStart,
			lastTimestamp:  lastTimestamp,
			prefix:         prefix,
			part:           normalizedPart,
			continuedPart:  continuedPart,
			inIngested:     true,
		}
		entries = append(entries, ingestedRolloverRow{
			fileName: fileName, prefix: prefix, utcStart: utcStart, utcEnd: cmp.Or(lastTimestamp, firstTimestamp),
			commanderKey: sqliteNocaseKey(strings.TrimSpace(lastCommander)),
			fidKey:       sqliteNocaseKey(strings.TrimSpace(lastFID)), universe: cmp.Or(strings.TrimSpace(universe), "live"),
			part: normalizedPart, continuedPart: continuedPart,
		})
	}
	if iterError := rows.Err(); iterError != nil {
		return nil, iterError
	}
	linkIngestedRolloverSuccessors(entries, metaByName)
	return metaByName, nil
}

func decodeSessionMarkerRow(scanner rowScanner) (sessionMarkerRow, bool, error) {
	var marker sessionMarkerRow
	var rawEventName, rawJSON string
	if scanError := scanner.Scan(&marker.timestamp, &rawEventName, &marker.profileID, &marker.commander, &marker.sourceFile, &rawJSON); scanError != nil {
		return sessionMarkerRow{}, false, fmt.Errorf("scan play session marker: %w", scanError)
	}
	eventType, knownEvent := journal.ParseEventType(rawEventName)
	parsedTime, validTimestamp := parseOptionalTime(marker.timestamp)
	if !knownEvent || !validTimestamp {
		return sessionMarkerRow{}, false, nil
	}
	marker.eventType = eventType
	marker.parsedTime = parsedTime
	switch eventType {
	case journal.EventStatistics:
		marker.timePlayed, marker.hasTimePlayed = parseTimePlayed(rawJSON)
	case journal.EventMusic:
		var musicPayload struct {
			MusicTrack string `json:"MusicTrack"`
		}
		if json.Unmarshal([]byte(rawJSON), &musicPayload) != nil || !strings.EqualFold(strings.TrimSpace(musicPayload.MusicTrack), "MainMenu") {
			return sessionMarkerRow{}, false, nil
		}
	}
	return marker, true, nil
}

func loadSessionMarkers(
	queryer db.Queryer,
	startTimestamp, endTimestamp string,
	scope ProfileScope,
	scopeClause string,
	fileMetaByName map[string]journalFileMeta,
) ([]sessionMarkerRow, string, string, error) {
	queryStart, seedError := resolveSessionSeedStart(queryer, startTimestamp, scope)
	if seedError != nil {
		return nil, "", "", seedError
	}
	// Unary +event keeps SQLite walking idx_journal_events_ts in timestamp order without a temp B-Tree sort.
	query := `SELECT timestamp, event, COALESCE(profile_id, 0), COALESCE(commander, ''), COALESCE(source_file, ''),
		CASE WHEN event IN (` + journal.FormatSQLInClause(playSessionPayloadEvents) + `) THEN raw_json ELSE '' END
		FROM journal_events WHERE +event IN (` + journal.FormatSQLInClause(playSessionMarkerEvents) + `)`
	var args []any
	if queryStart != "" {
		query += ` AND timestamp >= ?`
		args = append(args, queryStart)
	}
	rows, queryError := queryer.Query(query+scopeClause+` ORDER BY timestamp ASC, id ASC`, args...)
	if queryError != nil {
		return nil, "", "", fmt.Errorf("query play session markers: %w", queryError)
	}
	defer rows.Close()

	stateByProfile := make(map[playProfileKey]*markerLookaheadState)
	var loaded []sessionMarkerRow
	maxLookahead := ""
	crossedEndTimestamp := false
	pendingLookaheadCount := 0
	for rows.Next() {
		marker, keepMarker, scanError := decodeSessionMarkerRow(rows)
		if scanError != nil {
			return nil, "", "", scanError
		}
		if !keepMarker {
			continue
		}

		profileKey := makePlayProfileKey(marker.profileID, marker.commander)
		if endTimestamp == "" || marker.timestamp <= endTimestamp {
			state := stateByProfile[profileKey]
			if state == nil {
				state = &markerLookaheadState{fileMetaByName: fileMetaByName}
				stateByProfile[profileKey] = state
			}
			state.recordInWindowMarker(marker)
			loaded = append(loaded, marker)
			continue
		}
		if !crossedEndTimestamp {
			crossedEndTimestamp = true
			for _, profileState := range stateByProfile {
				if profileState.hasOpenSession || profileState.hasUnclosedBeforeCurrent {
					pendingLookaheadCount++
				} else {
					profileState.lookaheadStage = lookaheadComplete
				}
			}
			if pendingLookaheadCount == 0 {
				break
			}
		}
		state := stateByProfile[profileKey]
		if state == nil || state.lookaheadStage >= lookaheadComplete {
			continue
		}
		if state.advanceLookahead(marker) {
			pendingLookaheadCount--
		}
		maxLookahead = max(maxLookahead, marker.timestamp)
		loaded = append(loaded, marker)
		if pendingLookaheadCount == 0 {
			break
		}
	}
	boundsEnd := ""
	if endTimestamp != "" && (!crossedEndTimestamp || pendingLookaheadCount == 0) {
		hasOpenProfile := false
		for _, profileState := range stateByProfile {
			if !crossedEndTimestamp && (profileState.hasOpenSession || profileState.hasUnclosedBeforeCurrent) {
				hasOpenProfile = true
				break
			}
		}
		if !hasOpenProfile {
			boundsEnd = max(endTimestamp, maxLookahead)
		}
	}
	return loaded, queryStart, boundsEnd, rows.Err()
}

func loadFileBoundsAndTruncated(
	queryer db.Queryer,
	startTimestamp, endTimestamp string,
	scope ProfileScope,
	fileMetaByName map[string]journalFileMeta,
) (map[string]journalFileMeta, map[playFileKey]string, []*draftPlaySession, error) {
	profileMatcher, matcherError := LoadProfileMatcher(queryer, scope)
	if matcherError != nil {
		return nil, nil, nil, matcherError
	}
	query := `SELECT COALESCE(source_file, ''), COALESCE(profile_id, 0), COALESCE(commander, ''),
		MIN(timestamp), MAX(timestamp),
		COALESCE(MIN(CASE WHEN event NOT IN (` + journal.FormatSQLInClause(nonGameplayBoundaryEvents) + `) THEN timestamp END), ''),
		COALESCE(MAX(CASE WHEN event = '` + journal.EventName(journal.EventClearSavedGame) + `' THEN timestamp END), '')
		FROM journal_events WHERE 1=1`
	var args []any
	if startTimestamp != "" {
		query += ` AND timestamp >= ?`
		args = append(args, startTimestamp)
	}
	if endTimestamp != "" {
		query += ` AND timestamp <= ?`
		args = append(args, endTimestamp)
	}
	query += ` GROUP BY COALESCE(source_file, ''), COALESCE(profile_id, 0),
		CASE WHEN COALESCE(profile_id, 0) > 0 THEN '' ELSE LOWER(COALESCE(commander, '')) END`

	rows, queryError := queryer.Query(query, args...)
	if queryError != nil {
		return nil, nil, nil, fmt.Errorf("query per-file event bounds: %w", queryError)
	}
	defer rows.Close()

	minGameplayByFile := make(map[playFileKey]string)
	var candidates []*draftPlaySession
	var untrackedFiles []string
	for rows.Next() {
		var sourceFile, commander, minTimestamp, maxTimestamp, minGameplayTimestamp, clearSavedTimestamp string
		var profileID int64
		if scanError := rows.Scan(&sourceFile, &profileID, &commander, &minTimestamp, &maxTimestamp, &minGameplayTimestamp, &clearSavedTimestamp); scanError != nil {
			return nil, nil, nil, fmt.Errorf("scan per-file event bounds: %w", scanError)
		}
		maxTime, maxValid := parseOptionalTime(maxTimestamp)
		if !maxValid {
			continue
		}
		profileKey := makePlayProfileKey(profileID, commander)
		meta, alreadyKnown := fileMetaByName[sourceFile]
		if !alreadyKnown {
			prefix, parsedPart, hasParts := db.ParseJournalFilenamePart(sourceFile)
			meta.prefix, meta.part = prefix, max(parsedPart, 1)
			if hasParts {
				untrackedFiles = append(untrackedFiles, sourceFile)
			}
		}
		if meta.firstTimestamp == "" || (minTimestamp != "" && minTimestamp < meta.firstTimestamp) {
			meta.firstTimestamp = minTimestamp
		}
		meta.observedEnd = laterTime(meta.resolveObservedEnd(), maxTime)
		if isDistinctJournalFile(sourceFile) {
			meta.spans = append(meta.spans, fileProfileSpan{
				profileKey: profileKey, minTimestamp: minTimestamp, maxTimestamp: maxTimestamp, clearSavedTimestamp: clearSavedTimestamp,
			})
		}
		fileMetaByName[sourceFile] = meta
		if !profileMatcher.Matches(profileID, commander) {
			continue
		}
		if minGameplayTimestamp != "" {
			minGameplayByFile[playFileKey{profileKey: profileKey, sourceFile: sourceFile}] = minGameplayTimestamp
		}
		// Only emit a truncated candidate when the file contains at least one non-boundary gameplay event.
		if isDistinctJournalFile(sourceFile) && meta.part == 1 && minGameplayTimestamp != "" {
			if gameplayStart, validStart := parseOptionalTime(minGameplayTimestamp); validStart {
				candidates = append(candidates, &draftPlaySession{
					profileKey: profileKey, profileID: profileID, commander: commander,
					start: gameplayStart, startTimestamp: minGameplayTimestamp, end: gameplayStart,
					originFile: sourceFile, sourceFile: sourceFile,
				})
			}
		}
	}
	if len(untrackedFiles) > 0 {
		linkUntrackedRolloverFiles(untrackedFiles, fileMetaByName)
	}
	return fileMetaByName, minGameplayByFile, candidates, rows.Err()
}

func populateIntervalObservedEnds(queryer db.Queryer, draftsByProfile map[playProfileKey][]*draftPlaySession, scopeClause string) error {
	earliestNeedStart, latestNeedEnd, hasUnboundedNeed := "", "", false
	upperByDraft := make(map[*draftPlaySession]string)
	for _, drafts := range draftsByProfile {
		for index, draft := range drafts {
			if draft.closed || (!draft.sharedFile && isDistinctJournalFile(draft.originFile)) {
				continue
			}
			upper := draft.intervalUpperBound(drafts, index)
			upperByDraft[draft] = upper
			if earliestNeedStart == "" || draft.startTimestamp < earliestNeedStart {
				earliestNeedStart = draft.startTimestamp
			}
			if upper != "" {
				if latestNeedEnd == "" || upper > latestNeedEnd {
					latestNeedEnd = upper
				}
			} else {
				hasUnboundedNeed = true
			}
		}
	}
	if len(upperByDraft) == 0 {
		return nil
	}
	query := `SELECT timestamp, COALESCE(profile_id, 0), COALESCE(commander, '') FROM journal_events WHERE timestamp >= ?`
	args := []any{earliestNeedStart}
	if !hasUnboundedNeed && latestNeedEnd != "" {
		query += ` AND timestamp < ?`
		args = append(args, latestNeedEnd)
	}
	query += ` AND event NOT IN (` + journal.FormatSQLInClause(nonGameplayBoundaryEvents) + `)`
	rows, queryError := queryer.Query(query+scopeClause+` ORDER BY timestamp ASC, id ASC`, args...)
	if queryError != nil {
		return fmt.Errorf("query unclosed session observed bounds: %w", queryError)
	}
	defer rows.Close()
	cursorByProfile := make(map[playProfileKey]int, len(draftsByProfile))
	maxTimestampByDraft := make(map[*draftPlaySession]string, len(upperByDraft))
	for rows.Next() {
		var eventTimestamp, commander string
		var profileID int64
		if scanError := rows.Scan(&eventTimestamp, &profileID, &commander); scanError != nil {
			return fmt.Errorf("scan unclosed session observed bound: %w", scanError)
		}
		profileKey := makePlayProfileKey(profileID, commander)
		drafts := draftsByProfile[profileKey]
		if len(drafts) == 0 {
			continue
		}
		cursor := cursorByProfile[profileKey]
		for cursor+1 < len(drafts) && eventTimestamp >= drafts[cursor+1].startTimestamp {
			cursor++
		}
		cursorByProfile[profileKey] = cursor
		draft := drafts[cursor]
		if upper, needed := upperByDraft[draft]; needed && eventTimestamp >= draft.startTimestamp && (upper == "" || eventTimestamp < upper) {
			maxTimestampByDraft[draft] = eventTimestamp
		}
	}
	if iterError := rows.Err(); iterError != nil {
		return iterError
	}
	for draft, maxTimestamp := range maxTimestampByDraft {
		if parsedMax, valid := parseOptionalTime(maxTimestamp); valid {
			draft.end = laterTime(draft.end, parsedMax)
		}
	}
	return nil
}
