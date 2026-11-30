package replay

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"planisphere/internal/core/db"
)

type ingestedRolloverRow struct {
	fileName      string
	prefix        string
	utcStart      string
	utcEnd        string
	fileOrder     string
	commanderKey  string
	fidKey        string
	universe      string
	part          int
	continuedPart int
	linked        bool
}

func isDigitsInRange(token string, minValue, maxValue int) bool {
	parsedValue := 0
	for index := 0; index < len(token); index++ {
		if token[index] < '0' || token[index] > '9' {
			return false
		}
		parsedValue = parsedValue*10 + int(token[index]-'0')
	}
	return len(token) > 0 && parsedValue >= minValue && parsedValue <= maxValue
}

func journalFilenameTimestamp(prefix string) string {
	stamp, hasPrefix := strings.CutPrefix(prefix, "Journal.")
	if !hasPrefix {
		return ""
	}
	if len(stamp) >= 17 && stamp[4] == '-' && stamp[7] == '-' && stamp[10] == 'T' && (len(stamp) == 17 || stamp[17] == '-') &&
		isDigitsInRange(stamp[0:4], 1970, 9999) && isDigitsInRange(stamp[5:7], 1, 12) && isDigitsInRange(stamp[8:10], 1, 31) &&
		isDigitsInRange(stamp[11:13], 0, 23) && isDigitsInRange(stamp[13:15], 0, 59) && isDigitsInRange(stamp[15:17], 0, 59) {
		return stamp[:13] + ":" + stamp[13:15] + ":" + stamp[15:17] + "Z"
	}
	if len(stamp) == 12 && isDigitsInRange(stamp[0:2], 0, 99) && isDigitsInRange(stamp[2:4], 1, 12) &&
		isDigitsInRange(stamp[4:6], 1, 31) && isDigitsInRange(stamp[6:8], 0, 23) &&
		isDigitsInRange(stamp[8:10], 0, 59) && isDigitsInRange(stamp[10:12], 0, 59) {
		return "20" + stamp[:2] + "-" + stamp[2:4] + "-" + stamp[4:6] + "T" + stamp[6:8] + ":" + stamp[8:10] + ":" + stamp[10:12] + "Z"
	}
	return ""
}

func comparePartAndName(left, right *ingestedRolloverRow) int {
	return cmp.Or(cmp.Compare(left.part, right.part), cmp.Compare(left.fileName, right.fileName))
}

func sameRolloverContinuity(parent, candidate *ingestedRolloverRow, allowBlankChildIdentity bool) bool {
	if parent.universe != candidate.universe {
		return false
	}
	if allowBlankChildIdentity && candidate.commanderKey == "" && candidate.fidKey == "" {
		return true
	}
	if parent.fidKey != "" && candidate.fidKey != "" {
		return parent.fidKey == candidate.fidKey
	}
	if parent.commanderKey != "" && candidate.commanderKey != "" {
		return parent.commanderKey == candidate.commanderKey
	}
	return parent.commanderKey == "" && parent.fidKey == "" && candidate.commanderKey == "" && candidate.fidKey == ""
}

func compareNonEmptyOrder(leftOrder, rightOrder string) int {
	if leftOrder != "" && rightOrder != "" {
		return cmp.Compare(leftOrder, rightOrder)
	}
	return 0
}

func rolloverFollows(parent, other *ingestedRolloverRow) bool {
	if parent.utcEnd != "" && other.utcStart != "" {
		return cmp.Or(cmp.Compare(other.utcStart, parent.utcEnd), cmp.Compare(other.utcStart, parent.utcStart),
			compareNonEmptyOrder(other.fileOrder, parent.fileOrder), comparePartAndName(other, parent)) > 0
	}
	return parent.fileOrder != "" && other.fileOrder != "" &&
		cmp.Or(cmp.Compare(other.fileOrder, parent.fileOrder), comparePartAndName(other, parent)) > 0
}

func rolloverBefore(left, right *ingestedRolloverRow) bool {
	return cmp.Or(compareNonEmptyOrder(left.utcStart, right.utcStart),
		compareNonEmptyOrder(left.fileOrder, right.fileOrder), comparePartAndName(left, right)) < 0
}

func lowerBoundRolloverUTC(rows []*ingestedRolloverRow, minUTC string) int {
	if minUTC == "" {
		return 0
	}
	index, _ := slices.BinarySearchFunc(rows, minUTC, func(row *ingestedRolloverRow, target string) int {
		return cmp.Compare(row.utcStart, target)
	})
	return index
}

func findBestRolloverChild(
	parent *ingestedRolloverRow,
	requireContinued bool,
	claimed map[string]bool,
	utcRows []*ingestedRolloverRow,
	noUTCRows []*ingestedRolloverRow,
) *ingestedRolloverRow {
	var best *ingestedRolloverRow
	consider := func(candidate *ingestedRolloverRow) {
		if candidate != parent && !claimed[candidate.fileName] &&
			rolloverFollows(parent, candidate) && sameRolloverContinuity(parent, candidate, requireContinued) &&
			(best == nil || rolloverBefore(candidate, best)) {
			best = candidate
		}
	}
	for index := lowerBoundRolloverUTC(utcRows, parent.utcEnd); index < len(utcRows) && (best == nil || utcRows[index].utcStart <= best.utcStart); index++ {
		consider(utcRows[index])
	}
	for _, candidate := range noUTCRows {
		consider(candidate)
	}
	return best
}

func hasInterveningPartOne(parent, best *ingestedRolloverRow, utcPartOnes, noUTCPartOnes []*ingestedRolloverRow) bool {
	matches := func(other *ingestedRolloverRow) bool {
		return other != parent && other != best && sameRolloverContinuity(parent, other, false) &&
			rolloverFollows(parent, other) && rolloverBefore(other, best)
	}
	for index := lowerBoundRolloverUTC(utcPartOnes, parent.utcEnd); index < len(utcPartOnes) && (best.utcStart == "" || utcPartOnes[index].utcStart <= best.utcStart); index++ {
		if matches(utcPartOnes[index]) {
			return true
		}
	}
	return slices.ContainsFunc(noUTCPartOnes, matches)
}

func linkIngestedRolloverSuccessors(entries []ingestedRolloverRow, metaByName map[string]journalFileMeta) {
	unclaimedMultiPart := 0
	for index := range entries {
		if entries[index].part > 1 {
			unclaimedMultiPart++
		}
	}
	if unclaimedMultiPart == 0 {
		return
	}
	ordered := make([]*ingestedRolloverRow, len(entries))
	multiPartPrefixes := make(map[string]bool, unclaimedMultiPart)
	unclaimedByPart := make(map[int]int, 4)
	for index := range entries {
		entries[index].fileOrder = journalFilenameTimestamp(entries[index].prefix)
		ordered[index] = &entries[index]
		if entries[index].part > 1 {
			unclaimedByPart[entries[index].part]++
			if entries[index].prefix != "" {
				multiPartPrefixes[entries[index].prefix] = true
			}
		}
	}
	slices.SortFunc(ordered, func(left, right *ingestedRolloverRow) int {
		if left.utcStart == "" && right.utcStart != "" {
			return 1
		}
		if left.utcStart != "" && right.utcStart == "" {
			return -1
		}
		return cmp.Or(cmp.Compare(left.utcStart, right.utcStart), cmp.Compare(left.fileOrder, right.fileOrder), comparePartAndName(left, right))
	})

	claimedChild := make(map[string]bool, unclaimedMultiPart)
	assignSuccessor := func(parent *ingestedRolloverRow, childName string, childPart int) {
		parentMeta := metaByName[parent.fileName]
		parentMeta.nextRolloverFile = childName
		metaByName[parent.fileName] = parentMeta
		claimedChild[childName] = true
		parent.linked = true
		if childPart > 1 {
			unclaimedByPart[childPart]--
			unclaimedMultiPart--
		}
	}
	for _, parent := range ordered {
		if !multiPartPrefixes[parent.prefix] {
			continue
		}
		exactChild := fmt.Sprintf("%s.%02d.log", parent.prefix, max(parent.part+1, parent.continuedPart))
		if childMeta, exists := metaByName[exactChild]; exists && !claimedChild[exactChild] {
			assignSuccessor(parent, exactChild, childMeta.part)
		}
	}
	if unclaimedMultiPart == 0 {
		return
	}

	utcByPart := make(map[int][]*ingestedRolloverRow, len(unclaimedByPart))
	noUTCByPart := make(map[int][]*ingestedRolloverRow)
	utcPartOnes := make([]*ingestedRolloverRow, 0, len(ordered))
	var noUTCPartOnes []*ingestedRolloverRow
	for _, row := range ordered {
		switch {
		case row.part == 1 && row.utcStart != "":
			utcPartOnes = append(utcPartOnes, row)
		case row.part == 1:
			noUTCPartOnes = append(noUTCPartOnes, row)
		case !claimedChild[row.fileName] && row.utcStart != "":
			utcByPart[row.part] = append(utcByPart[row.part], row)
		case !claimedChild[row.fileName]:
			noUTCByPart[row.part] = append(noUTCByPart[row.part], row)
		}
	}
	for _, requireContinued := range []bool{true, false} {
		for _, parent := range ordered {
			targetPart := max(parent.part+1, parent.continuedPart)
			if parent.linked || unclaimedByPart[targetPart] <= 0 ||
				(requireContinued && parent.continuedPart <= parent.part) || (!requireContinued && parent.continuedPart != 0) {
				continue
			}
			best := findBestRolloverChild(parent, requireContinued, claimedChild, utcByPart[targetPart], noUTCByPart[targetPart])
			if best != nil && !hasInterveningPartOne(parent, best, utcPartOnes, noUTCPartOnes) {
				assignSuccessor(parent, best.fileName, best.part)
				if unclaimedMultiPart == 0 {
					return
				}
			}
		}
	}
}

func resolveRolloverMeta(fileMetaByName map[string]journalFileMeta, fileName string) (string, int, int, bool) {
	if meta, exists := fileMetaByName[fileName]; exists && meta.part > 0 {
		return meta.prefix, meta.part, meta.continuedPart, meta.inIngested
	}
	prefix, parsedPart, _ := db.ParseJournalFilenamePart(fileName)
	return prefix, max(parsedPart, 1), 0, false
}

func linkUntrackedRolloverFiles(untrackedFiles []string, fileMetaByName map[string]journalFileMeta) {
	slices.Sort(untrackedFiles)
	for _, fileName := range untrackedFiles {
		meta := fileMetaByName[fileName]
		if meta.nextRolloverFile == "" {
			nextCandidate := fmt.Sprintf("%s.%02d.log", meta.prefix, max(meta.part+1, meta.continuedPart))
			if _, exists := fileMetaByName[nextCandidate]; exists {
				meta.nextRolloverFile = nextCandidate
				fileMetaByName[fileName] = meta
			}
		}
		for parentPart := meta.part - 1; parentPart >= 1; parentPart-- {
			parentName := fmt.Sprintf("%s.%02d.log", meta.prefix, parentPart)
			parentMeta, exists := fileMetaByName[parentName]
			if !exists {
				continue
			}
			if parentMeta.nextRolloverFile == "" &&
				(!parentMeta.inIngested || parentPart == meta.part-1 || parentMeta.continuedPart == meta.part) {
				parentMeta.nextRolloverFile = fileName
				fileMetaByName[parentName] = parentMeta
			}
			break
		}
	}
}

func walkRolloverToTarget(fileMetaByName map[string]journalFileMeta, startFile, targetFile string, onStep func(string)) bool {
	if !isDistinctJournalFile(startFile) || !isDistinctJournalFile(targetFile) || startFile == targetFile {
		return false
	}
	cursorFile := startFile
	for step := 0; step < 64; step++ {
		successor := fileMetaByName[cursorFile].nextRolloverFile
		if successor == "" {
			break
		}
		if successor == targetFile {
			for replayFile := startFile; onStep != nil && replayFile != targetFile; {
				replayFile = fileMetaByName[replayFile].nextRolloverFile
				onStep(replayFile)
			}
			return true
		}
		cursorFile = successor
	}
	cursorPrefix, cursorPart, cursorContinued, cursorIngested := resolveRolloverMeta(fileMetaByName, cursorFile)
	targetPrefix, targetPart, _, targetIngested := resolveRolloverMeta(fileMetaByName, targetFile)
	if targetPart <= 1 || (cursorIngested && targetIngested) {
		return false
	}
	matched := (cursorPrefix != "" && cursorPrefix == targetPrefix && targetPart > cursorPart) ||
		(!targetIngested && cursorContinued > 0 && targetPart == cursorContinued)
	if matched && onStep != nil {
		onStep(targetFile)
	}
	return matched
}
