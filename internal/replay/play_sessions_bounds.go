package replay

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"planisphere/internal/core/db"
	"planisphere/internal/sources/journal"
)

var (
	sharedFileBoundaryEvents  = journal.NewEventSet(journal.EventClearSavedGame, journal.EventNewCommander)
	nonGameplayBoundaryEvents = journal.NewEventSet(
		journal.EventCommander, journal.EventClearSavedGame, journal.EventNewCommander, journal.EventShutdown, journal.EventMusic,
	)
)

const openIntervalSentinelUpper = "\uffff"

type fileProfileAggregate struct {
	commander, minTimestamp, maxTimestamp     string
	minGameplayTimestamp, clearSavedTimestamp string
	profileKey                                playProfileKey
	profileID                                 int64
}

func queryDistinctSourceFiles(queryer db.Queryer, candidateSet map[string]bool, query string, queryArguments ...any) error {
	rows, queryError := queryer.Query(query, queryArguments...)
	if queryError != nil {
		return queryError
	}
	defer rows.Close()
	for rows.Next() {
		var sourceFile string
		if scanError := rows.Scan(&sourceFile); scanError != nil {
			return scanError
		}
		if isDistinctJournalFile(sourceFile) {
			candidateSet[sourceFile] = true
		}
	}
	return rows.Err()
}

func mergeUnscopedLoadGameFiles(
	queryer db.Queryer,
	startTimestamp, endTimestamp string,
	fileMetaByName map[string]journalFileMeta,
	filesWithLoadGame map[string]bool,
	firstProfileByFile map[string]playProfileKey,
	candidateSet map[string]bool,
) error {
	// Span the full [earliestStart, latestEnd] of overlapping ingested files so an out-of-scope
	// file's opening LoadGame before startTimestamp is still indexed and suppresses per-file scans.
	var earliestOverlappingStart, latestOverlappingEnd string
	for fileName, meta := range fileMetaByName {
		fileEnd := cmp.Or(meta.lastTimestamp, meta.firstTimestamp)
		if !meta.inIngested || !isDistinctJournalFile(fileName) || meta.firstTimestamp == "" || fileEnd == "" {
			continue
		}
		if (endTimestamp == "" || meta.firstTimestamp <= endTimestamp) && (startTimestamp == "" || fileEnd >= startTimestamp) {
			if earliestOverlappingStart == "" || meta.firstTimestamp < earliestOverlappingStart {
				earliestOverlappingStart = meta.firstTimestamp
			}
			if latestOverlappingEnd == "" || fileEnd > latestOverlappingEnd {
				latestOverlappingEnd = fileEnd
			}
		}
	}
	if earliestOverlappingStart == "" {
		return nil
	}

	boundsClause, boundArguments := appendTimestampBounds("timestamp", earliestOverlappingStart, true, latestOverlappingEnd, nil)
	query := `SELECT COALESCE(source_file, ''), COALESCE(profile_id, 0), COALESCE(commander, '')
		FROM journal_events WHERE event = '` + journal.EventName(journal.EventLoadGame) + `'` + boundsClause
	rows, queryError := queryer.Query(query, boundArguments...)
	if queryError != nil {
		return fmt.Errorf("query unscoped LoadGame source files: %w", queryError)
	}
	defer rows.Close()
	for rows.Next() {
		var sourceFile, commander string
		var profileID int64
		if scanError := rows.Scan(&sourceFile, &profileID, &commander); scanError != nil {
			return fmt.Errorf("scan unscoped LoadGame source file: %w", scanError)
		}
		if !isDistinctJournalFile(sourceFile) {
			continue
		}
		filesWithLoadGame[sourceFile] = true
		profileKey := makePlayProfileKey(profileID, commander)
		if existingProfile, seen := firstProfileByFile[sourceFile]; !seen {
			firstProfileByFile[sourceFile] = profileKey
		} else if existingProfile != profileKey {
			candidateSet[sourceFile] = true
		}
	}
	return rows.Err()
}

func collectCandidateSourceFiles(
	queryer db.Queryer, startTimestamp, endTimestamp, scopeClause string, fileMetaByName map[string]journalFileMeta, markers []sessionMarkerRow,
) ([]string, error) {
	candidateSet := make(map[string]bool)
	boundsClause, boundArguments := appendTimestampBounds("timestamp", startTimestamp, true, endTimestamp, nil)
	if len(fileMetaByName) == 0 {
		sourcePredicate := "source_file > ''"
		if boundsClause != "" {
			sourcePredicate = "+source_file > ''"
		}
		queryError := queryDistinctSourceFiles(queryer, candidateSet, `SELECT source_file FROM journal_events WHERE `+sourcePredicate+boundsClause, boundArguments...)
		return slices.Sorted(maps.Keys(candidateSet)), queryError
	}

	filesWithLoadGame := make(map[string]bool)
	profileLoadGame := make(map[playFileKey]bool)
	firstProfileByFile := make(map[string]playProfileKey)
	for _, marker := range markers {
		if !isDistinctJournalFile(marker.sourceFile) {
			continue
		}
		profileKey := makePlayProfileKey(marker.profileID, marker.commander)
		if marker.eventType == journal.EventLoadGame {
			filesWithLoadGame[marker.sourceFile] = true
			profileLoadGame[playFileKey{profileKey: profileKey, sourceFile: marker.sourceFile}] = true
		}
		if existingProfile, seen := firstProfileByFile[marker.sourceFile]; !seen {
			firstProfileByFile[marker.sourceFile] = profileKey
		} else if existingProfile != profileKey {
			candidateSet[marker.sourceFile] = true
		}
	}
	for _, marker := range markers {
		profileKey := makePlayProfileKey(marker.profileID, marker.commander)
		if isDistinctJournalFile(marker.sourceFile) &&
			(!fileMetaByName[marker.sourceFile].inIngested || !profileLoadGame[playFileKey{profileKey: profileKey, sourceFile: marker.sourceFile}]) {
			candidateSet[marker.sourceFile] = true
		}
	}

	var splitTimestamps []string
	splitRows, splitError := queryer.Query(`SELECT split_timestamp FROM commander_overrides WHERE rule_type = 'split' AND split_timestamp != ''`)
	if splitError != nil {
		return nil, fmt.Errorf("query commander split overrides: %w", splitError)
	}
	for splitRows.Next() {
		var splitTimestamp string
		if scanError := splitRows.Scan(&splitTimestamp); scanError != nil {
			splitRows.Close()
			return nil, fmt.Errorf("scan commander split override: %w", scanError)
		}
		splitTimestamps = append(splitTimestamps, splitTimestamp)
	}
	if closeError := cmp.Or(splitRows.Err(), splitRows.Close()); closeError != nil {
		return nil, closeError
	}

	if scopeClause != "" {
		if loadError := mergeUnscopedLoadGameFiles(
			queryer, startTimestamp, endTimestamp, fileMetaByName, filesWithLoadGame, firstProfileByFile, candidateSet,
		); loadError != nil {
			return nil, loadError
		}
	}

	for fileName, meta := range fileMetaByName {
		fileEnd := cmp.Or(meta.lastTimestamp, meta.firstTimestamp)
		if !meta.inIngested || !isDistinctJournalFile(fileName) {
			continue
		}
		if meta.firstTimestamp == "" || fileEnd == "" ||
			((endTimestamp == "" || meta.firstTimestamp <= endTimestamp) && (startTimestamp == "" || fileEnd >= startTimestamp) &&
				((meta.part == 1 && !filesWithLoadGame[fileName]) || slices.ContainsFunc(splitTimestamps, func(splitTimestamp string) bool {
					return meta.firstTimestamp <= splitTimestamp && fileEnd >= splitTimestamp
				}))) {
			candidateSet[fileName] = true
		}
	}

	boundaryQuery := `SELECT COALESCE(source_file, '') FROM journal_events WHERE event IN (` + journal.FormatSQLInClause(sharedFileBoundaryEvents) + `)` + boundsClause
	if boundaryError := queryDistinctSourceFiles(queryer, candidateSet, boundaryQuery, boundArguments...); boundaryError != nil {
		return nil, fmt.Errorf("query shared-file boundary events: %w", boundaryError)
	}
	return slices.Sorted(maps.Keys(candidateSet)), nil
}

func queryCandidateFileGroups(statement *sql.Stmt, queryArguments []any, fileGroups []fileProfileAggregate) ([]fileProfileAggregate, error) {
	rows, queryError := statement.Query(queryArguments...)
	if queryError != nil {
		return nil, fmt.Errorf("query per-file event bounds: %w", queryError)
	}
	defer rows.Close()
	fileGroups = fileGroups[:0]
	for rows.Next() {
		var commander, eventTimestamp, eventName string
		var profileID int64
		if scanError := rows.Scan(&profileID, &commander, &eventTimestamp, &eventName); scanError != nil {
			return nil, fmt.Errorf("scan per-file event bounds: %w", scanError)
		}
		profileKey := makePlayProfileKey(profileID, commander)
		groupIndex := slices.IndexFunc(fileGroups, func(item fileProfileAggregate) bool { return item.profileKey == profileKey })
		if groupIndex < 0 {
			fileGroups = append(fileGroups, fileProfileAggregate{
				commander: commander, minTimestamp: eventTimestamp, maxTimestamp: eventTimestamp, profileKey: profileKey, profileID: profileID,
			})
			groupIndex = len(fileGroups) - 1
		} else {
			fileGroups[groupIndex].minTimestamp = min(fileGroups[groupIndex].minTimestamp, eventTimestamp)
			fileGroups[groupIndex].maxTimestamp = max(fileGroups[groupIndex].maxTimestamp, eventTimestamp)
		}
		parsedType, knownEvent := journal.ParseEventType(eventName)
		if (!knownEvent || !nonGameplayBoundaryEvents.Has(parsedType)) &&
			(fileGroups[groupIndex].minGameplayTimestamp == "" || eventTimestamp < fileGroups[groupIndex].minGameplayTimestamp) {
			fileGroups[groupIndex].minGameplayTimestamp = eventTimestamp
		}
		if knownEvent && parsedType == journal.EventClearSavedGame && eventTimestamp > fileGroups[groupIndex].clearSavedTimestamp {
			fileGroups[groupIndex].clearSavedTimestamp = eventTimestamp
		}
	}
	if iterError := rows.Err(); iterError != nil {
		return nil, iterError
	}
	return fileGroups, nil
}

func loadFileBoundsAndTruncated(
	queryer db.Queryer, startTimestamp, endTimestamp string, scope ProfileScope, scopeClause string,
	fileMetaByName map[string]journalFileMeta, markers []sessionMarkerRow,
) (map[string]journalFileMeta, map[playFileKey]string, []*draftPlaySession, error) {
	candidateFiles, candidateError := collectCandidateSourceFiles(queryer, startTimestamp, endTimestamp, scopeClause, fileMetaByName, markers)
	if candidateError != nil || len(candidateFiles) == 0 {
		return fileMetaByName, nil, nil, candidateError
	}
	profileMatcher, matcherError := LoadProfileMatcher(queryer, scope)
	if matcherError != nil {
		return nil, nil, nil, matcherError
	}
	// Unary +timestamp keeps SQLite pinned to idx_journal_events_source without a temp B-tree.
	boundsClause, boundArguments := appendTimestampBounds("+timestamp", startTimestamp, true, endTimestamp, nil)
	statement, prepareError := queryer.Prepare(
		`SELECT COALESCE(profile_id, 0), COALESCE(commander, ''), timestamp, event FROM journal_events WHERE source_file = ?` + boundsClause,
	)
	if prepareError != nil {
		return nil, nil, nil, fmt.Errorf("prepare per-file event bounds query: %w", prepareError)
	}
	defer statement.Close()

	minGameplayByFile := make(map[playFileKey]string, len(candidateFiles))
	var candidates []*draftPlaySession
	var untrackedFiles []string
	var fileGroups []fileProfileAggregate
	queryArguments := append([]any{""}, boundArguments...)
	for _, sourceFile := range candidateFiles {
		queryArguments[0] = sourceFile
		var groupError error
		fileGroups, groupError = queryCandidateFileGroups(statement, queryArguments, fileGroups)
		if groupError != nil {
			return nil, nil, nil, groupError
		}
		for _, aggregate := range fileGroups {
			maxTime, maxValid := parseOptionalTime(aggregate.maxTimestamp)
			if !maxValid {
				continue
			}
			meta, alreadyKnown := fileMetaByName[sourceFile]
			if !alreadyKnown {
				prefix, parsedPart, hasParts := db.ParseJournalFilenamePart(sourceFile)
				meta.prefix, meta.part = prefix, max(parsedPart, 1)
				if hasParts {
					untrackedFiles = append(untrackedFiles, sourceFile)
				}
			}
			if meta.firstTimestamp == "" || (aggregate.minTimestamp != "" && aggregate.minTimestamp < meta.firstTimestamp) {
				meta.firstTimestamp = aggregate.minTimestamp
			}
			meta.observedEnd = laterTime(meta.resolveObservedEnd(), maxTime)
			meta.spans = append(meta.spans, fileProfileSpan{
				profileKey: aggregate.profileKey, minTimestamp: aggregate.minTimestamp,
				maxTimestamp: aggregate.maxTimestamp, clearSavedTimestamp: aggregate.clearSavedTimestamp,
			})
			fileMetaByName[sourceFile] = meta
			if !profileMatcher.Matches(aggregate.profileID, aggregate.commander) {
				continue
			}
			if aggregate.minGameplayTimestamp != "" {
				minGameplayByFile[playFileKey{profileKey: aggregate.profileKey, sourceFile: sourceFile}] = aggregate.minGameplayTimestamp
			}
			// Only emit a truncated candidate when the file contains at least one non-boundary gameplay event.
			if meta.part == 1 && aggregate.minGameplayTimestamp != "" {
				if gameplayStart, validStart := parseOptionalTime(aggregate.minGameplayTimestamp); validStart {
					candidates = append(candidates, &draftPlaySession{
						profileKey: aggregate.profileKey, profileID: aggregate.profileID, commander: aggregate.commander,
						start: gameplayStart, startTimestamp: aggregate.minGameplayTimestamp, end: gameplayStart,
						originFile: sourceFile, sourceFile: sourceFile,
					})
				}
			}
		}
	}
	if len(untrackedFiles) > 0 {
		linkUntrackedRolloverFiles(untrackedFiles, fileMetaByName)
	}
	return fileMetaByName, minGameplayByFile, candidates, nil
}

func populateIntervalObservedEnds(queryer db.Queryer, draftsByProfile map[playProfileKey][]*draftPlaySession, scopeClause string) error {
	// Unary +event and +profile_id keep SQLite walking idx_journal_events_ts backward to stop on the first gameplay row.
	query := `SELECT timestamp FROM journal_events WHERE timestamp >= ? AND timestamp < ?` +
		` AND +event NOT IN (` + journal.FormatSQLInClause(nonGameplayBoundaryEvents) + `)` +
		` AND CASE WHEN ? > 0 THEN +profile_id = ? ELSE COALESCE(profile_id, 0) = 0 AND TRIM(COALESCE(commander, '')) = ? COLLATE NOCASE END` +
		scopeClause + ` ORDER BY timestamp DESC, id DESC LIMIT 1`

	var statement *sql.Stmt
	for _, drafts := range draftsByProfile {
		for index, draft := range drafts {
			if draft.closed || (!draft.sharedFile && isDistinctJournalFile(draft.originFile)) {
				continue
			}
			if statement == nil {
				var prepareError error
				statement, prepareError = queryer.Prepare(query)
				if prepareError != nil {
					return fmt.Errorf("prepare session observed bound query: %w", prepareError)
				}
				defer statement.Close()
			}
			upperBound := cmp.Or(draft.intervalUpperBound(drafts, index), openIntervalSentinelUpper)
			var maxTimestamp string
			scanError := statement.QueryRow(
				draft.startTimestamp, upperBound, draft.profileID, draft.profileID, strings.TrimSpace(draft.commander),
			).Scan(&maxTimestamp)
			if errors.Is(scanError, sql.ErrNoRows) {
				continue
			}
			if scanError != nil {
				return fmt.Errorf("scan unclosed session observed bound: %w", scanError)
			}
			if parsedMax, valid := parseOptionalTime(maxTimestamp); valid {
				draft.end = laterTime(draft.end, parsedMax)
			}
		}
	}
	return nil
}
