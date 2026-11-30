package replay

import (
	"time"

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
	profileKey           playProfileKey
	profileID            int64
	timePlayed           int64
	commander            string
	startTimestamp       string
	originFile           string
	sourceFile           string
	sharedUpperTimestamp string
	start                time.Time
	end                  time.Time
	closed               bool
	hasTimePlayed        bool
	sharedFile           bool
}

func (draft *draftPlaySession) intervalUpperBound(drafts []*draftPlaySession, index int) string {
	upper := draft.sharedUpperTimestamp
	if index+1 < len(drafts) {
		if nextStart := drafts[index+1].startTimestamp; nextStart != "" && (upper == "" || nextStart < upper) {
			upper = nextStart
		}
	}
	return upper
}

type markerLookaheadStage uint8

// Post-window lookahead stages for resolving unclosed play sessions.
const (
	lookaheadAwaitSessionBoundary markerLookaheadStage = iota
	lookaheadAwaitNextStatistics
	lookaheadComplete
)

type markerLookaheadState struct {
	fileMetaByName           map[string]journalFileMeta
	hasOpenSession           bool
	hasUnclosedBeforeCurrent bool
	sourceFile               string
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
	return state.tryAttachRollover(sourceFile)
}

func (state *markerLookaheadState) tryAttachRollover(sourceFile string) bool {
	if state.hasOpenSession && walkRolloverToTarget(state.fileMetaByName, state.sourceFile, sourceFile, nil) {
		state.sourceFile = sourceFile
		return true
	}
	return false
}

func (state *markerLookaheadState) recordInWindowMarker(marker sessionMarkerRow) {
	switch marker.eventType {
	case journal.EventLoadGame:
		if state.tryAttachRollover(marker.sourceFile) {
			return
		}
		if state.hasOpenSession {
			state.hasUnclosedBeforeCurrent = true
		}
		state.hasOpenSession = true
		state.sourceFile = marker.sourceFile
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
		if state.lookaheadStage == lookaheadAwaitSessionBoundary && state.tryAttachRollover(marker.sourceFile) {
			return false
		}
		// Stay at lookaheadAwaitNextStatistics across consecutive post-window LoadGame entries until Statistics(Time_Played) arrives.
		state.lookaheadStage = lookaheadAwaitNextStatistics
		state.sourceFile = marker.sourceFile
	case journal.EventStatistics:
		if state.lookaheadStage == lookaheadAwaitNextStatistics && marker.hasTimePlayed {
			state.lookaheadStage = lookaheadComplete
			return true
		}
	}
	return false
}

type profileDraftBuilder struct {
	profileKey        playProfileKey
	fileMetaByName    map[string]journalFileMeta
	minGameplayByFile map[playFileKey]string
	coveredFiles      map[playFileKey]bool
	drafts            []*draftPlaySession
	currentDraft      *draftPlaySession
	lastClosedFile    string
}

func buildProfileDraftSessions(
	profileKey playProfileKey,
	markers []sessionMarkerRow,
	fileMetaByName map[string]journalFileMeta,
	minGameplayByFile map[playFileKey]string,
	coveredFiles map[playFileKey]bool,
) []*draftPlaySession {
	builder := profileDraftBuilder{
		profileKey:        profileKey,
		fileMetaByName:    fileMetaByName,
		minGameplayByFile: minGameplayByFile,
		coveredFiles:      coveredFiles,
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
	return builder.drafts
}

func (builder *profileDraftBuilder) markCovered(fileName string) {
	builder.coveredFiles[playFileKey{profileKey: builder.profileKey, sourceFile: fileName}] = true
	// Record the zero profile key so resolved sessions suppress anonymous pre-identity truncated candidates in the same file.
	if builder.profileKey != (playProfileKey{}) {
		builder.coveredFiles[playFileKey{sourceFile: fileName}] = true
	}
}

func (builder *profileDraftBuilder) openDraft(marker sessionMarkerRow, sessionStart time.Time, startTimestamp string) *draftPlaySession {
	builder.markCovered(marker.sourceFile)
	return &draftPlaySession{
		profileKey:     builder.profileKey,
		profileID:      marker.profileID,
		commander:      marker.commander,
		start:          sessionStart,
		startTimestamp: startTimestamp,
		end:            marker.parsedTime,
		originFile:     marker.sourceFile,
		sourceFile:     marker.sourceFile,
	}
}

func (builder *profileDraftBuilder) attachRollover(fileName string) bool {
	current := builder.currentDraft
	if current == nil || current.closed || !walkRolloverToTarget(builder.fileMetaByName, current.sourceFile, fileName, builder.markCovered) {
		return false
	}
	current.sourceFile = fileName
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

func (builder *profileDraftBuilder) matchesLastClosedSession(fileName string) bool {
	if builder.lastClosedFile == "" {
		return false
	}
	if fileName == builder.lastClosedFile || (!isDistinctJournalFile(builder.lastClosedFile) && !isDistinctJournalFile(fileName)) {
		return true
	}
	if walkRolloverToTarget(builder.fileMetaByName, builder.lastClosedFile, fileName, builder.markCovered) {
		builder.lastClosedFile = fileName
		return true
	}
	return false
}

func (builder *profileDraftBuilder) handleLoadGame(marker sessionMarkerRow) {
	if builder.attachRollover(marker.sourceFile) {
		builder.currentDraft.end = laterTime(builder.currentDraft.end, marker.parsedTime)
		return
	}
	builder.lastClosedFile = ""
	if builder.currentDraft != nil {
		if isDistinctJournalFile(builder.currentDraft.sourceFile) && builder.currentDraft.sourceFile == marker.sourceFile {
			builder.currentDraft.sharedFile = true
			builder.currentDraft.sharedUpperTimestamp = marker.timestamp
		}
		builder.drafts = append(builder.drafts, builder.currentDraft)
	}
	builder.currentDraft = builder.openDraft(marker, marker.parsedTime, marker.timestamp)
}

func (builder *profileDraftBuilder) handleStatistics(marker sessionMarkerRow) {
	if !builder.belongsToCurrentSession(marker.sourceFile) {
		return
	}
	builder.currentDraft.end = laterTime(builder.currentDraft.end, marker.parsedTime)
	builder.markCovered(marker.sourceFile)
	if marker.hasTimePlayed && !builder.currentDraft.hasTimePlayed {
		builder.currentDraft.timePlayed = marker.timePlayed
		builder.currentDraft.hasTimePlayed = true
	}
}

func (builder *profileDraftBuilder) handleSessionExit(marker sessionMarkerRow) {
	if builder.currentDraft != nil {
		if builder.belongsToCurrentSession(marker.sourceFile) {
			builder.currentDraft.end = laterTime(builder.currentDraft.start, marker.parsedTime)
			builder.currentDraft.closed = true
			builder.markCovered(marker.sourceFile)
			closedFile := marker.sourceFile
			if isDistinctJournalFile(builder.currentDraft.sourceFile) && !isDistinctJournalFile(closedFile) {
				closedFile = builder.currentDraft.sourceFile
			}
			builder.lastClosedFile = closedFile
			builder.drafts = append(builder.drafts, builder.currentDraft)
			builder.currentDraft = nil
			return
		}
		// A Shutdown or Music:MainMenu from a different distinct journal file cannot close
		// a prior unclosed session; flush the prior session as unclosed first.
		builder.drafts = append(builder.drafts, builder.currentDraft)
		builder.currentDraft = nil
		builder.lastClosedFile = ""
	}
	if builder.matchesLastClosedSession(marker.sourceFile) {
		builder.markCovered(marker.sourceFile)
		return
	}
	builder.lastClosedFile = ""
	// Recover [minGameplayTimestamp, marker.parsedTime] when a distinct journal file lacks
	// an opening LoadGame (truncated head), while ignoring menu-only files with no prior gameplay.
	if isDistinctJournalFile(marker.sourceFile) {
		minGameplayTimestamp := builder.minGameplayByFile[playFileKey{profileKey: builder.profileKey, sourceFile: marker.sourceFile}]
		if minGameplayTimestamp != "" && minGameplayTimestamp < marker.timestamp {
			if gameplayStart, valid := parseOptionalTime(minGameplayTimestamp); valid {
				closedDraft := builder.openDraft(marker, gameplayStart, minGameplayTimestamp)
				closedDraft.end = laterTime(closedDraft.start, marker.parsedTime)
				closedDraft.closed = true
				builder.lastClosedFile = marker.sourceFile
				builder.drafts = append(builder.drafts, closedDraft)
			}
		}
	}
}

func earliestSubsequentStartInFile(draft *draftPlaySession, starts []string, spans []fileProfileSpan) (string, bool) {
	bound := ""
	shared := false
	updateBound := func(candidate string) {
		if candidate != "" && (bound == "" || candidate < bound) {
			bound, shared = candidate, true
		}
	}
	for _, startTimestamp := range starts {
		if startTimestamp > draft.startTimestamp {
			updateBound(startTimestamp)
		}
	}
	for _, span := range spans {
		if span.profileKey == draft.profileKey {
			if span.clearSavedTimestamp > draft.startTimestamp {
				updateBound(span.clearSavedTimestamp)
			}
			continue
		}
		if span.minTimestamp > draft.startTimestamp {
			updateBound(span.minTimestamp)
		} else if span.maxTimestamp > draft.startTimestamp {
			// Append ASCII '~' (>'Z') to turn populateIntervalObservedEnds's strict < upper filter into <= span.maxTimestamp on interleaved spans.
			updateBound(span.maxTimestamp + "~")
		}
	}
	return bound, shared
}

func extendRolloverObservedEnds(draftsByProfile map[playProfileKey][]*draftPlaySession, fileMetaByName map[string]journalFileMeta) {
	startsByFile := make(map[string][]string)
	for _, drafts := range draftsByProfile {
		for _, draft := range drafts {
			if isDistinctJournalFile(draft.originFile) && draft.startTimestamp != "" {
				startsByFile[draft.originFile] = append(startsByFile[draft.originFile], draft.startTimestamp)
			}
		}
	}
	for _, drafts := range draftsByProfile {
		for index, draft := range drafts {
			if draft.closed || !isDistinctJournalFile(draft.originFile) {
				continue
			}
			nextProfileStart := ""
			if index+1 < len(drafts) {
				nextProfileStart = drafts[index+1].startTimestamp
			}
			fileName := draft.originFile
			for step := 0; step < 64; step++ {
				meta := fileMetaByName[fileName]
				bound, isShared := earliestSubsequentStartInFile(draft, startsByFile[fileName], meta.spans)
				if !isShared && draft.sharedFile && fileName == draft.sourceFile {
					bound, isShared = draft.sharedUpperTimestamp, true
				}
				if isShared {
					draft.sharedFile = true
					if nextProfileStart != "" && (bound == "" || nextProfileStart < bound) {
						bound = nextProfileStart
					}
					draft.sharedUpperTimestamp = bound
					break
				}
				draft.end = laterTime(draft.end, meta.resolveObservedEnd())
				fileMetaByName[fileName] = meta
				successor := meta.nextRolloverFile
				nextMeta, exists := fileMetaByName[successor]
				if successor == "" || !exists || (nextProfileStart != "" && nextMeta.firstTimestamp != "" && nextMeta.firstTimestamp >= nextProfileStart) {
					break
				}
				fileName = successor
			}
			if index+1 < len(drafts) && draft.end.After(drafts[index+1].start) {
				draft.end = drafts[index+1].start
			}
		}
	}
}
