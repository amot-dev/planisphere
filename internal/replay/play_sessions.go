package replay

import (
	"cmp"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"planisphere/internal/core/db"
	"planisphere/internal/reference"
)

// PlaySession represents one reconstructed contiguous in-game play session for a commander profile.
type PlaySession struct {
	ProfileID int64
	Start     time.Time
	End       time.Time
	maxEnd    time.Time
}

type playProfileKey struct {
	profileID    int64
	commanderKey string
}

type playFileKey struct {
	profileKey playProfileKey
	sourceFile string
}

type fileProfileSpan struct {
	profileKey          playProfileKey
	minTimestamp        string
	maxTimestamp        string
	clearSavedTimestamp string
}

type journalFileMeta struct {
	firstTimestamp   string
	lastTimestamp    string
	prefix           string
	nextRolloverFile string
	spans            []fileProfileSpan
	part             int
	continuedPart    int
	observedEnd      time.Time
	inIngested       bool
}

// IngestedJournalMeta holds an immutable snapshot of ingested_journals file
// bounds and linked multi-part rollover successors for play-session queries.
type IngestedJournalMeta struct {
	byName map[string]journalFileMeta
}

func (meta *IngestedJournalMeta) clone() map[string]journalFileMeta {
	if meta == nil || len(meta.byName) == 0 {
		return make(map[string]journalFileMeta)
	}
	return maps.Clone(meta.byName)
}

func (meta *journalFileMeta) resolveObservedEnd() time.Time {
	if meta.observedEnd.IsZero() && meta.lastTimestamp != "" {
		if parsedLast, valid := parseOptionalTime(meta.lastTimestamp); valid {
			meta.observedEnd = parsedLast
		}
		meta.lastTimestamp = ""
	}
	return meta.observedEnd
}

type careerStatAnchor struct {
	timestamp string
	seconds   int64
}

func makePlayProfileKey(profileID int64, commander string) playProfileKey {
	if profileID > 0 {
		return playProfileKey{profileID: profileID}
	}
	return playProfileKey{commanderKey: sqliteNocaseKey(strings.TrimSpace(commander))}
}

func isDistinctJournalFile(fileName string) bool {
	return fileName != "" && !strings.EqualFold(fileName, "EDDiscovery")
}

func laterTime(left, right time.Time) time.Time {
	if right.After(left) {
		return right
	}
	return left
}

func parseOptionalTime(rawTimestamp string) (time.Time, bool) {
	if rawTimestamp == "" {
		return time.Time{}, false
	}
	parsedTime, parseError := reference.ParseISO(rawTimestamp)
	return parsedTime, parseError == nil
}

func parseTimePlayedBytes(rawJSON []byte) (int64, bool) {
	var payload struct {
		Exploration struct {
			TimePlayed *float64 `json:"Time_Played"`
		} `json:"Exploration"`
	}
	if json.Unmarshal(rawJSON, &payload) != nil ||
		payload.Exploration.TimePlayed == nil ||
		*payload.Exploration.TimePlayed < 0 {
		return 0, false
	}
	return int64(math.Round(*payload.Exploration.TimePlayed)), true
}

// QueryPlaySessionsScoped reconstructs contiguous play sessions per commander
// profile overlapping [startTimestamp, endTimestamp] for scope.
func QueryPlaySessionsScoped(queryer db.Queryer, startTimestamp, endTimestamp string, scope ProfileScope) ([]PlaySession, error) {
	return QueryPlaySessionsWithMetaScoped(queryer, startTimestamp, endTimestamp, scope, nil)
}

// QueryPlaySessionsWithMetaScoped reconstructs contiguous play sessions per
// commander profile overlapping [startTimestamp, endTimestamp] for scope,
// cloning ingestedMeta when non-nil instead of rescanning ingested_journals.
func QueryPlaySessionsWithMetaScoped(
	queryer db.Queryer,
	startTimestamp, endTimestamp string,
	scope ProfileScope,
	ingestedMeta *IngestedJournalMeta,
) ([]PlaySession, error) {
	sessionsByProfile, queryError := queryPlaySessionsByProfile(queryer, startTimestamp, endTimestamp, scope, ingestedMeta)
	if queryError != nil {
		return nil, queryError
	}
	totalSessions := 0
	for _, profileSessions := range sessionsByProfile {
		totalSessions += len(profileSessions)
	}
	resolved := make([]PlaySession, 0, totalSessions)
	for _, profileSessions := range sessionsByProfile {
		resolved = append(resolved, profileSessions...)
	}
	slices.SortFunc(resolved, func(left, right PlaySession) int {
		return cmp.Or(
			left.Start.Compare(right.Start),
			left.End.Compare(right.End),
			cmp.Compare(left.ProfileID, right.ProfileID),
		)
	})
	var runningMaxEnd time.Time
	for index := range resolved {
		runningMaxEnd = laterTime(runningMaxEnd, resolved[index].End)
		resolved[index].maxEnd = runningMaxEnd
	}
	return resolved, nil
}

func playSessionScopeClause(queryer db.Queryer, scope ProfileScope, tableAlias string) string {
	if !scope.IsAllEnabled() {
		return " AND " + scope.SQLPredicate(tableAlias)
	}
	hasDisabled, checkError := HasDisabledCommanders(queryer)
	if checkError != nil || hasDisabled {
		return " AND " + scope.SQLPredicate(tableAlias)
	}
	return ""
}

func resolveIngestedJournalMetaMap(queryer db.Queryer, ingestedMeta *IngestedJournalMeta) (map[string]journalFileMeta, error) {
	if ingestedMeta != nil {
		return ingestedMeta.clone(), nil
	}
	return loadIngestedJournalMeta(queryer)
}

func queryPlaySessionsByProfile(
	queryer db.Queryer,
	startTimestamp, endTimestamp string,
	scope ProfileScope,
	ingestedMeta *IngestedJournalMeta,
) (map[playProfileKey][]PlaySession, error) {
	scopeClause := playSessionScopeClause(queryer, scope, "")
	ingestedMetaByName, ingestedError := resolveIngestedJournalMetaMap(queryer, ingestedMeta)
	if ingestedError != nil {
		return nil, ingestedError
	}
	markers, queryStart, boundsEnd, markerError := loadSessionMarkers(queryer, startTimestamp, endTimestamp, scope, scopeClause, ingestedMetaByName)
	if markerError != nil {
		return nil, markerError
	}
	fileMetaByName, minGameplayByFile, truncatedCandidates, boundsError := loadFileBoundsAndTruncated(
		queryer, queryStart, boundsEnd, scope, scopeClause, ingestedMetaByName, markers,
	)
	if boundsError != nil {
		return nil, boundsError
	}

	markersByProfile := make(map[playProfileKey][]sessionMarkerRow)
	for _, marker := range markers {
		profileKey := makePlayProfileKey(marker.profileID, marker.commander)
		markersByProfile[profileKey] = append(markersByProfile[profileKey], marker)
	}

	draftsByProfile := make(map[playProfileKey][]*draftPlaySession, len(markersByProfile))
	coveredFiles := make(map[playFileKey]bool)
	for profileKey, profileMarkers := range markersByProfile {
		draftsByProfile[profileKey] = buildProfileDraftSessions(profileKey, profileMarkers, fileMetaByName, minGameplayByFile, coveredFiles)
	}
	for _, candidate := range truncatedCandidates {
		if !coveredFiles[playFileKey{profileKey: candidate.profileKey, sourceFile: candidate.sourceFile}] {
			draftsByProfile[candidate.profileKey] = append(draftsByProfile[candidate.profileKey], candidate)
		}
	}

	for _, drafts := range draftsByProfile {
		slices.SortFunc(drafts, func(left, right *draftPlaySession) int {
			return left.start.Compare(right.start)
		})
	}
	extendRolloverObservedEnds(draftsByProfile, fileMetaByName)
	if intervalError := populateIntervalObservedEnds(queryer, draftsByProfile, scopeClause); intervalError != nil {
		return nil, intervalError
	}

	windowStart, hasStart := parseOptionalTime(startTimestamp)
	windowEnd, hasEnd := parseOptionalTime(endTimestamp)
	resolvedByProfile := make(map[playProfileKey][]PlaySession, len(draftsByProfile))
	for profileKey, drafts := range draftsByProfile {
		resolveProfileSessionEnds(drafts)
		for _, draft := range drafts {
			endTime := laterTime(draft.start, draft.end)
			if hasStart && endTime.Before(windowStart) {
				continue
			}
			if hasEnd && draft.start.After(windowEnd) {
				continue
			}
			resolvedByProfile[profileKey] = append(resolvedByProfile[profileKey], PlaySession{
				ProfileID: draft.profileID,
				Start:     draft.start,
				End:       endTime,
			})
		}
	}
	return resolvedByProfile, nil
}

// SumPlayDuration clips sessions against [fromTimestamp, toTimestamp] (empty
// bounds are unbounded) and returns the summed play duration and overlap flag.
func SumPlayDuration(sessions []PlaySession, fromTimestamp, toTimestamp string) (time.Duration, bool) {
	fromTime, hasFrom := parseOptionalTime(fromTimestamp)
	toTime, hasTo := parseOptionalTime(toTimestamp)
	if len(sessions) == 0 ||
		(fromTimestamp != "" && !hasFrom) ||
		(toTimestamp != "" && !hasTo) ||
		(hasFrom && hasTo && toTime.Before(fromTime)) {
		return 0, false
	}
	startIndex := 0
	if hasFrom && !sessions[0].maxEnd.IsZero() {
		startIndex = sort.Search(len(sessions), func(index int) bool {
			return !sessions[index].maxEnd.Before(fromTime)
		})
	}
	var totalDuration time.Duration
	hasOverlap := false
	isPointInterval := hasFrom && hasTo && fromTime.Equal(toTime)
	for _, session := range sessions[startIndex:] {
		if hasTo && session.Start.After(toTime) {
			break
		}
		clipStart := laterTime(session.Start, fromTime)
		clipEnd := session.End
		if hasTo && clipEnd.After(toTime) {
			clipEnd = toTime
		}
		if clipEnd.After(clipStart) {
			totalDuration += clipEnd.Sub(clipStart)
			hasOverlap = true
		} else if isPointInterval && !session.Start.After(fromTime) && !session.End.Before(toTime) {
			hasOverlap = true
		}
	}
	return totalDuration, hasOverlap
}

// QueryCareerPlayDurationScoped computes cumulative career play duration across
// scoped profiles using Frontier's latest Statistics.Exploration.Time_Played
// plus post-Statistics active play time, falling back to session replay.
func QueryCareerPlayDurationScoped(queryer db.Queryer, scope ProfileScope) (time.Duration, bool, error) {
	return QueryCareerPlayDurationWithMetaScoped(queryer, scope, nil)
}

// QueryCareerPlayDurationWithMetaScoped computes cumulative career play duration
// across scoped profiles using ingestedMeta when non-nil instead of rescanning
// ingested_journals.
func QueryCareerPlayDurationWithMetaScoped(
	queryer db.Queryer,
	scope ProfileScope,
	ingestedMeta *IngestedJournalMeta,
) (time.Duration, bool, error) {
	if !scope.IsAllEnabled() && len(scope.normalizedIDs()) == 0 {
		return 0, false, nil
	}
	anchors, earliestAnchor, uncoveredIDs, anchorError := loadCareerAnchors(queryer, scope)
	if anchorError != nil {
		return 0, false, anchorError
	}
	if len(anchors) == 0 {
		sessions, sessionsError := QueryPlaySessionsWithMetaScoped(queryer, "", "", scope, ingestedMeta)
		if sessionsError != nil {
			return 0, false, sessionsError
		}
		duration, found := SumPlayDuration(sessions, "", "")
		return duration, found, nil
	}

	tailSessionsByProfile, tailError := queryPlaySessionsByProfile(queryer, earliestAnchor, "", scope, ingestedMeta)
	if tailError != nil {
		return 0, false, tailError
	}
	var totalDuration time.Duration
	for profileKey, anchor := range anchors {
		tailDuration, _ := SumPlayDuration(tailSessionsByProfile[profileKey], anchor.timestamp, "")
		totalDuration += time.Duration(anchor.seconds)*time.Second + tailDuration
	}
	if len(uncoveredIDs) == 0 {
		return totalDuration, true, nil
	}
	fallbackSessions, fallbackError := QueryPlaySessionsWithMetaScoped(queryer, "", "", NewProfileScope(uncoveredIDs), ingestedMeta)
	if fallbackError != nil {
		return 0, false, fallbackError
	}
	fallbackDuration, _ := SumPlayDuration(fallbackSessions, "", "")
	return totalDuration + fallbackDuration, true, nil
}

func resolveProfileSessionEnds(drafts []*draftPlaySession) {
	for index := 0; index < len(drafts); {
		draft := drafts[index]
		nextAnchor := -1
		if draft.hasTimePlayed {
			// Scan past relog sub-sessions that share an unchanged Time_Played counter;
			// stop without anchoring if Time_Played drops across a save wipe.
			for lookahead := index + 1; lookahead < len(drafts); lookahead++ {
				candidate := drafts[lookahead]
				if candidate.hasTimePlayed && candidate.timePlayed != draft.timePlayed {
					if candidate.timePlayed > draft.timePlayed {
						nextAnchor = lookahead
					}
					break
				}
			}
		}
		if nextAnchor < 0 {
			index++
			continue
		}
		hasUnclosed := false
		var sumObserved time.Duration
		for subIndex := index; subIndex < nextAnchor; subIndex++ {
			if !drafts[subIndex].closed {
				hasUnclosed = true
			}
			sumObserved += max(drafts[subIndex].end.Sub(drafts[subIndex].start), 0)
		}
		if !hasUnclosed {
			index = nextAnchor
			continue
		}
		// Distribute unaccounted Time_Played slack greedily across unclosed sub-sessions,
		// clamping each grant at nextStart so recovered tail time never overlaps the next session.
		slack := time.Duration(drafts[nextAnchor].timePlayed-draft.timePlayed)*time.Second - sumObserved
		for subIndex := index; subIndex < nextAnchor; subIndex++ {
			subSession := drafts[subIndex]
			if subSession.closed {
				continue
			}
			baseEnd := subSession.end
			nextStart := drafts[subIndex+1].start
			if baseEnd.After(nextStart) {
				baseEnd = nextStart
			}
			grant := min(max(slack, 0), nextStart.Sub(baseEnd))
			subSession.end = baseEnd.Add(grant)
			slack -= grant
		}
		index = nextAnchor
	}
}
