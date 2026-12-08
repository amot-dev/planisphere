package replay

import (
	"bytes"
	"cmp"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"planisphere/internal/core/db"
	"planisphere/internal/sources/journal"
)

var (
	playSessionMarkerEvents  = journal.NewEventSet(journal.EventLoadGame, journal.EventStatistics, journal.EventShutdown, journal.EventMusic)
	playSessionPayloadEvents = journal.NewEventSet(journal.EventStatistics, journal.EventMusic)
	mainMenuMarkerBytes      = []byte("MainMenu")
)

const postWindowLookaheadHorizon = 30 * 24 * time.Hour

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
	var rawJSONBuffer sql.RawBytes
	for rows.Next() {
		var timestamp, commander string
		var profileID int64
		if scanError := rows.Scan(&timestamp, &profileID, &commander, &rawJSONBuffer); scanError != nil {
			return nil, "", nil, fmt.Errorf("scan Statistics Time_Played: %w", scanError)
		}
		profileKey := makePlayProfileKey(profileID, commander)
		if anchors[profileKey].timestamp != "" {
			continue
		}
		seconds, valid := parseTimePlayedBytes(rawJSONBuffer)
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

// LoadIngestedJournalMeta queries ingested_journals once, pre-resolves each
// file's observed end timestamp, links multi-part rollover successors, and
// returns an immutable snapshot reusable across concurrent play-session queries.
func LoadIngestedJournalMeta(queryer db.Queryer) (*IngestedJournalMeta, error) {
	metaByName, loadError := loadIngestedJournalMeta(queryer)
	if loadError != nil {
		return nil, loadError
	}
	return &IngestedJournalMeta{byName: metaByName}, nil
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
		observedEnd, _ := parseOptionalTime(lastTimestamp)
		metaByName[fileName] = journalFileMeta{
			firstTimestamp: utcStart,
			lastTimestamp:  lastTimestamp,
			prefix:         prefix,
			part:           normalizedPart,
			continuedPart:  continuedPart,
			observedEnd:    observedEnd,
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

type indexedSessionMarker struct {
	rowID  int64
	marker sessionMarkerRow
}

func appendTimestampBounds(columnExpr, lowerTimestamp string, lowerInclusive bool, upperTimestamp string, queryArguments []any) (string, []any) {
	var clause string
	if lowerTimestamp != "" {
		operator := " > ?"
		if lowerInclusive {
			operator = " >= ?"
		}
		clause += " AND " + columnExpr + operator
		queryArguments = append(queryArguments, lowerTimestamp)
	}
	if upperTimestamp != "" {
		clause += " AND " + columnExpr + " <= ?"
		queryArguments = append(queryArguments, upperTimestamp)
	}
	return clause, queryArguments
}

func decodeSessionMarkerRow(scanner rowScanner, rawJSONBuffer *sql.RawBytes) (indexedSessionMarker, bool, error) {
	var entry indexedSessionMarker
	var rawEventName string
	if scanError := scanner.Scan(
		&entry.rowID, &entry.marker.timestamp, &rawEventName,
		&entry.marker.profileID, &entry.marker.commander, &entry.marker.sourceFile, rawJSONBuffer,
	); scanError != nil {
		return indexedSessionMarker{}, false, fmt.Errorf("scan play session marker: %w", scanError)
	}
	eventType, knownEvent := journal.ParseEventType(rawEventName)
	parsedTime, validTimestamp := parseOptionalTime(entry.marker.timestamp)
	if !knownEvent || !validTimestamp {
		return indexedSessionMarker{}, false, nil
	}
	entry.marker.eventType = eventType
	entry.marker.parsedTime = parsedTime
	switch eventType {
	case journal.EventStatistics:
		entry.marker.timePlayed, entry.marker.hasTimePlayed = parseTimePlayedBytes(*rawJSONBuffer)
	case journal.EventMusic:
		var musicPayload struct {
			MusicTrack string `json:"MusicTrack"`
		}
		if !bytes.Contains(*rawJSONBuffer, mainMenuMarkerBytes) ||
			json.Unmarshal(*rawJSONBuffer, &musicPayload) != nil ||
			!strings.EqualFold(strings.TrimSpace(musicPayload.MusicTrack), "MainMenu") {
			return indexedSessionMarker{}, false, nil
		}
	}
	return entry, true, nil
}

func querySortedSessionMarkers(
	queryer db.Queryer, lowerTimestamp string, lowerInclusive bool, upperTimestamp, scopeClause string,
) ([]sessionMarkerRow, error) {
	// Seek idx_journal_events_event_ts without SQL ORDER BY and sort the marker slice in Go to avoid a temp B-tree.
	boundsClause, queryArguments := appendTimestampBounds("timestamp", lowerTimestamp, lowerInclusive, upperTimestamp, nil)
	query := `SELECT id, timestamp, event, COALESCE(profile_id, 0), COALESCE(commander, ''), COALESCE(source_file, ''),
		CASE WHEN event IN (` + journal.FormatSQLInClause(playSessionPayloadEvents) + `) THEN raw_json ELSE '' END
		FROM journal_events WHERE event IN (` + journal.FormatSQLInClause(playSessionMarkerEvents) + `)` + boundsClause + scopeClause
	rows, queryError := queryer.Query(query, queryArguments...)
	if queryError != nil {
		return nil, fmt.Errorf("query play session markers: %w", queryError)
	}
	defer rows.Close()

	var indexedMarkers []indexedSessionMarker
	var rawJSONBuffer sql.RawBytes
	for rows.Next() {
		entry, keepMarker, decodeError := decodeSessionMarkerRow(rows, &rawJSONBuffer)
		if decodeError != nil {
			return nil, decodeError
		}
		if keepMarker {
			indexedMarkers = append(indexedMarkers, entry)
		}
	}
	if iterationError := rows.Err(); iterationError != nil {
		return nil, iterationError
	}
	slices.SortFunc(indexedMarkers, func(left, right indexedSessionMarker) int {
		return cmp.Or(cmp.Compare(left.marker.timestamp, right.marker.timestamp), cmp.Compare(left.rowID, right.rowID))
	})
	sortedMarkers := make([]sessionMarkerRow, len(indexedMarkers))
	for index, entry := range indexedMarkers {
		sortedMarkers[index] = entry.marker
	}
	return sortedMarkers, nil
}

func loadSessionMarkers(
	queryer db.Queryer, startTimestamp, endTimestamp string, scope ProfileScope, scopeClause string, fileMetaByName map[string]journalFileMeta,
) ([]sessionMarkerRow, string, string, error) {
	queryStart, seedError := resolveSessionSeedStart(queryer, startTimestamp, scope)
	if seedError != nil {
		return nil, "", "", seedError
	}
	inWindowMarkers, windowError := querySortedSessionMarkers(queryer, queryStart, true, endTimestamp, scopeClause)
	if windowError != nil || endTimestamp == "" {
		return inWindowMarkers, queryStart, "", windowError
	}

	stateByProfile := make(map[playProfileKey]*markerLookaheadState)
	for _, marker := range inWindowMarkers {
		profileKey := makePlayProfileKey(marker.profileID, marker.commander)
		profileState := stateByProfile[profileKey]
		if profileState == nil {
			profileState = &markerLookaheadState{fileMetaByName: fileMetaByName}
			stateByProfile[profileKey] = profileState
		}
		profileState.recordInWindowMarker(marker)
	}
	pendingLookaheadCount := 0
	for _, profileState := range stateByProfile {
		if profileState.hasOpenSession || profileState.hasUnclosedBeforeCurrent {
			pendingLookaheadCount++
		} else {
			profileState.lookaheadStage = lookaheadComplete
		}
	}
	if pendingLookaheadCount == 0 {
		return inWindowMarkers, queryStart, endTimestamp, nil
	}

	loadedMarkers, maxLookahead, lookaheadLower := inWindowMarkers, "", endTimestamp
	horizons := []string{""}
	if parsedEnd, validEnd := parseOptionalTime(endTimestamp); validEnd && parsedEnd.Year() < 9900 {
		horizons = []string{parsedEnd.Add(postWindowLookaheadHorizon).UTC().Format("2006-01-02T15:04:05Z"), ""}
	}
	for _, horizonUpper := range horizons {
		if pendingLookaheadCount == 0 {
			break
		}
		postWindowMarkers, postError := querySortedSessionMarkers(queryer, lookaheadLower, false, horizonUpper, scopeClause)
		if postError != nil {
			return nil, "", "", postError
		}
		for _, marker := range postWindowMarkers {
			profileState := stateByProfile[makePlayProfileKey(marker.profileID, marker.commander)]
			if profileState == nil || profileState.lookaheadStage >= lookaheadComplete {
				continue
			}
			if profileState.advanceLookahead(marker) {
				pendingLookaheadCount--
			}
			maxLookahead = max(maxLookahead, marker.timestamp)
			loadedMarkers = append(loadedMarkers, marker)
			if pendingLookaheadCount == 0 {
				break
			}
		}
		lookaheadLower = horizonUpper
	}
	boundsEnd := ""
	if pendingLookaheadCount == 0 {
		boundsEnd = max(endTimestamp, maxLookahead)
	}
	return loadedMarkers, queryStart, boundsEnd, nil
}
