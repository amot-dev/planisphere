package replay

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"planisphere/internal/core/db"
	"planisphere/internal/sources/journal"
)

type sessionMarkerRow struct {
	profileID     int64
	timePlayed    int64
	timestamp     string
	eventType     journal.EventType
	commander     string
	sourceFile    string
	parsedTime    time.Time
	hasTimePlayed bool
}

type draftPlaySession struct {
	profileKey     playProfileKey
	profileID      int64
	timePlayed     int64
	commander      string
	startTimestamp string
	sourceFile     string
	prefix         string
	start          time.Time
	end            time.Time
	closed         bool
	hasTimePlayed  bool
	sharedFile     bool
	lastPart       int
	continuedPart  int
}

type markerLookaheadStage uint8

// Post-window lookahead stages for resolving unclosed play sessions.
const (
	lookaheadAwaitSessionBoundary markerLookaheadStage = iota
	lookaheadAwaitNextStatistics
	lookaheadComplete
)

type markerLookaheadState struct {
	hasOpenSession           bool
	hasUnclosedBeforeCurrent bool
	sourceFile               string
	filePrefix               string
	filePart                 int
	lastTimePlayed           int64
	hasTimePlayed            bool
	lookaheadStage           markerLookaheadStage
}

func (state *markerLookaheadState) matchesActiveFile(sourceFile string) bool {
	if !state.hasOpenSession {
		return false
	}
	if !isDistinctJournalFile(state.sourceFile) || !isDistinctJournalFile(sourceFile) || sourceFile == state.sourceFile {
		return true
	}
	candidatePrefix, candidatePart, _ := db.ParseJournalFilenamePart(sourceFile)
	return isRolloverPart(state.filePrefix, state.filePart, 0, candidatePrefix, max(candidatePart, 1))
}

func (state *markerLookaheadState) tryAttachRollover(sourceFile string) (string, int, bool) {
	candidatePrefix, candidatePart, _ := db.ParseJournalFilenamePart(sourceFile)
	normalizedPart := max(candidatePart, 1)
	if state.hasOpenSession &&
		isDistinctJournalFile(state.sourceFile) &&
		isDistinctJournalFile(sourceFile) &&
		sourceFile != state.sourceFile &&
		isRolloverPart(state.filePrefix, state.filePart, 0, candidatePrefix, normalizedPart) {
		state.sourceFile = sourceFile
		state.filePart = normalizedPart
		return candidatePrefix, normalizedPart, true
	}
	return candidatePrefix, normalizedPart, false
}

func (state *markerLookaheadState) recordInWindowMarker(marker sessionMarkerRow) {
	switch marker.eventType {
	case journal.EventLoadGame:
		candidatePrefix, normalizedPart, attached := state.tryAttachRollover(marker.sourceFile)
		if attached {
			return
		}
		if state.hasOpenSession {
			state.hasUnclosedBeforeCurrent = true
		}
		state.hasOpenSession = true
		state.sourceFile = marker.sourceFile
		state.filePrefix = candidatePrefix
		state.filePart = normalizedPart
	case journal.EventStatistics:
		if marker.hasTimePlayed && state.matchesActiveFile(marker.sourceFile) {
			if state.hasTimePlayed && marker.timePlayed > state.lastTimePlayed {
				state.hasUnclosedBeforeCurrent = false
			}
			state.lastTimePlayed = marker.timePlayed
			state.hasTimePlayed = true
		}
	case journal.EventShutdown, journal.EventMusic:
		if state.matchesActiveFile(marker.sourceFile) {
			state.hasOpenSession = false
		}
	}
}

func (state *markerLookaheadState) advanceLookahead(marker sessionMarkerRow) bool {
	switch marker.eventType {
	case journal.EventShutdown, journal.EventMusic:
		if state.lookaheadStage == lookaheadAwaitSessionBoundary && state.matchesActiveFile(marker.sourceFile) {
			state.hasOpenSession = false
			if !state.hasUnclosedBeforeCurrent {
				state.lookaheadStage = lookaheadComplete
				return true
			}
		}
	case journal.EventLoadGame:
		candidatePrefix, normalizedPart, attached := state.tryAttachRollover(marker.sourceFile)
		if state.lookaheadStage == lookaheadAwaitSessionBoundary && attached {
			return false
		}
		// Stay at lookaheadAwaitNextStatistics across consecutive post-window LoadGame entries until Statistics(Time_Played) arrives.
		state.lookaheadStage = lookaheadAwaitNextStatistics
		state.sourceFile = marker.sourceFile
		state.filePrefix = candidatePrefix
		state.filePart = normalizedPart
	case journal.EventStatistics:
		if state.lookaheadStage == lookaheadAwaitNextStatistics && marker.hasTimePlayed {
			state.lookaheadStage = lookaheadComplete
			return true
		}
	}
	return false
}

type profileDraftBuilder struct {
	profileKey     playProfileKey
	fileMetaByName map[string]journalFileMeta
	coveredFiles   map[string]bool
	drafts         []*draftPlaySession
	currentDraft   *draftPlaySession
}

func buildProfileDraftSessions(
	queryer db.Queryer,
	profileKey playProfileKey,
	markers []sessionMarkerRow,
	fileMetaByName map[string]journalFileMeta,
	coveredFiles map[string]bool,
) ([]*draftPlaySession, error) {
	builder := profileDraftBuilder{
		profileKey:     profileKey,
		fileMetaByName: fileMetaByName,
		coveredFiles:   coveredFiles,
	}
	for _, marker := range markers {
		switch marker.eventType {
		case journal.EventLoadGame:
			builder.handleLoadGame(marker)
		case journal.EventStatistics:
			builder.handleStatistics(marker)
		case journal.EventShutdown, journal.EventMusic:
			builder.handleSessionExit(marker)
		}
	}
	if builder.currentDraft != nil {
		builder.drafts = append(builder.drafts, builder.currentDraft)
	}
	if rolloverError := extendRolloverObservedEnds(queryer, builder.drafts, fileMetaByName, coveredFiles); rolloverError != nil {
		return nil, rolloverError
	}
	return builder.drafts, nil
}

func (builder *profileDraftBuilder) openDraft(marker sessionMarkerRow, sessionStart time.Time, startTimestamp string) *draftPlaySession {
	fileMeta := builder.fileMetaByName[marker.sourceFile]
	builder.coveredFiles[marker.sourceFile] = true
	return &draftPlaySession{
		profileKey:     builder.profileKey,
		profileID:      marker.profileID,
		commander:      marker.commander,
		start:          sessionStart,
		startTimestamp: startTimestamp,
		end:            marker.parsedTime,
		sourceFile:     marker.sourceFile,
		prefix:         fileMeta.prefix,
		lastPart:       max(fileMeta.part, 1),
		continuedPart:  fileMeta.continuedPart,
	}
}

func (builder *profileDraftBuilder) attachRollover(fileName string) bool {
	current := builder.currentDraft
	if current == nil || current.closed || !isDistinctJournalFile(fileName) || fileName == current.sourceFile {
		return false
	}
	fileMeta := builder.fileMetaByName[fileName]
	if !isRolloverPart(current.prefix, current.lastPart, current.continuedPart, fileMeta.prefix, fileMeta.part) {
		return false
	}
	current.sourceFile = fileName
	current.lastPart = fileMeta.part
	current.continuedPart = fileMeta.continuedPart
	builder.coveredFiles[fileName] = true
	return true
}

func (builder *profileDraftBuilder) belongsToCurrentSession(fileName string) bool {
	current := builder.currentDraft
	if current == nil || current.closed {
		return false
	}
	if !isDistinctJournalFile(current.sourceFile) || !isDistinctJournalFile(fileName) || fileName == current.sourceFile {
		return true
	}
	return builder.attachRollover(fileName)
}

func (builder *profileDraftBuilder) handleLoadGame(marker sessionMarkerRow) {
	if builder.attachRollover(marker.sourceFile) {
		builder.currentDraft.end = laterTime(builder.currentDraft.end, marker.parsedTime)
		return
	}
	if builder.currentDraft != nil {
		builder.currentDraft.sharedFile = isDistinctJournalFile(builder.currentDraft.sourceFile) &&
			builder.currentDraft.sourceFile == marker.sourceFile
		builder.drafts = append(builder.drafts, builder.currentDraft)
	}
	builder.currentDraft = builder.openDraft(marker, marker.parsedTime, marker.timestamp)
}

func (builder *profileDraftBuilder) handleStatistics(marker sessionMarkerRow) {
	if !builder.belongsToCurrentSession(marker.sourceFile) {
		return
	}
	builder.currentDraft.end = laterTime(builder.currentDraft.end, marker.parsedTime)
	builder.coveredFiles[marker.sourceFile] = true
	if marker.hasTimePlayed && !builder.currentDraft.hasTimePlayed {
		builder.currentDraft.timePlayed = marker.timePlayed
		builder.currentDraft.hasTimePlayed = true
	}
}

func (builder *profileDraftBuilder) handleSessionExit(marker sessionMarkerRow) {
	if builder.currentDraft != nil && !builder.currentDraft.closed {
		if builder.belongsToCurrentSession(marker.sourceFile) {
			builder.currentDraft.end = laterTime(builder.currentDraft.start, marker.parsedTime)
			builder.currentDraft.closed = true
			builder.coveredFiles[marker.sourceFile] = true
			return
		}
		// A Shutdown or Music:MainMenu from a different distinct journal file cannot close
		// a prior unclosed session; flush the prior session as unclosed first.
		builder.drafts = append(builder.drafts, builder.currentDraft)
		builder.currentDraft = nil
	}
	// Recover [minGameplayTimestamp, marker.parsedTime] when a distinct journal file lacks
	// an opening LoadGame (truncated head), while ignoring menu-only files with no prior gameplay.
	if builder.currentDraft == nil && isDistinctJournalFile(marker.sourceFile) {
		fileMeta := builder.fileMetaByName[marker.sourceFile]
		if fileMeta.minGameplayTimestamp != "" && fileMeta.minGameplayTimestamp < marker.timestamp {
			if gameplayStart, valid := parseOptionalTime(fileMeta.minGameplayTimestamp); valid {
				builder.currentDraft = builder.openDraft(marker, gameplayStart, fileMeta.minGameplayTimestamp)
				builder.currentDraft.end = laterTime(builder.currentDraft.start, marker.parsedTime)
				builder.currentDraft.closed = true
			}
		}
	}
}

func extendRolloverObservedEnds(
	queryer db.Queryer,
	drafts []*draftPlaySession,
	fileMetaByName map[string]journalFileMeta,
	coveredFiles map[string]bool,
) error {
	for index, draft := range drafts {
		if draft.closed || draft.sharedFile || !isDistinctJournalFile(draft.sourceFile) {
			continue
		}
		fileName := draft.sourceFile
		meta := fileMetaByName[fileName]
		for {
			coveredFiles[fileName] = true
			draft.end = laterTime(draft.end, meta.observedEnd)
			if draft.continuedPart <= draft.lastPart || draft.prefix == "" {
				break
			}
			nextFile := fmt.Sprintf("%s.%02d.log", draft.prefix, draft.continuedPart)
			nextMeta, exists := fileMetaByName[nextFile]
			if !exists {
				var lastTimestamp string
				scanError := queryer.QueryRow(
					`SELECT COALESCE(first_timestamp, ''), COALESCE(last_timestamp, ''), continued_part FROM ingested_journals WHERE file_name = ?`,
					nextFile,
				).Scan(&nextMeta.firstTimestamp, &lastTimestamp, &nextMeta.continuedPart)
				if scanError != nil {
					if errors.Is(scanError, sql.ErrNoRows) {
						break
					}
					return fmt.Errorf("query rollover journal metadata for %s: %w", nextFile, scanError)
				}
				nextMeta.observedEnd, _ = parseOptionalTime(lastTimestamp)
			}
			if index+1 < len(drafts) && nextMeta.firstTimestamp != "" && nextMeta.firstTimestamp >= drafts[index+1].startTimestamp {
				break
			}
			fileName = nextFile
			meta = nextMeta
			draft.lastPart = draft.continuedPart
			draft.continuedPart = nextMeta.continuedPart
		}
		if index+1 < len(drafts) && draft.end.After(drafts[index+1].start) {
			draft.end = drafts[index+1].start
		}
	}
	return nil
}
