package journal_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"planisphere/internal/sources/journal"
	"planisphere/internal/testutil/dbtest"
)

func TestPeekTimestamp(testingContext *testing.T) {
	testCases := []struct {
		name     string
		rawLine  []byte
		expected string
	}{
		{
			name:     "standard journal line",
			rawLine:  []byte(`{"timestamp":"2026-06-01T14:22:33Z","event":"FuelScoop","Scooped":2.5}`),
			expected: "2026-06-01T14:22:33Z",
		},
		{
			name:     "utf8 bom and flexible whitespace",
			rawLine:  []byte("\xef\xbb\xbf  { \"timestamp\" : \"2026-06-01T14:22:33Z\" , \"event\" : \"Shutdown\" } \r\n"),
			expected: "2026-06-01T14:22:33Z",
		},
		{
			name:     "missing timestamp field",
			rawLine:  []byte(`{"event":"Shutdown"}`),
			expected: "",
		},
		{
			name:     "non-string timestamp value",
			rawLine:  []byte(`{"timestamp":null,"event":"Shutdown"}`),
			expected: "",
		},
		{
			name:     "non-json line",
			rawLine:  []byte(`not a json object`),
			expected: "",
		},
		{
			name:     "timestamp literal inside earlier string value",
			rawLine:  []byte(`{"note":"see \"timestamp\"","timestamp":"2026-06-01T15:00:00Z","event":"FuelScoop"}`),
			expected: "2026-06-01T15:00:00Z",
		},
		{
			name:     "json unicode escape inside timestamp value",
			rawLine:  []byte(`{"timestamp":"2026-06-01T15:00:00\u005a","event":"FuelScoop"}`),
			expected: "2026-06-01T15:00:00Z",
		},
	}

	for _, testCase := range testCases {
		actualTimestamp := journal.PeekTimestamp(testCase.rawLine)
		if actualTimestamp != testCase.expected {
			testingContext.Errorf("%s: PeekTimestamp = %q, want %q", testCase.name, actualTimestamp, testCase.expected)
		}
	}
}

func TestIngestSessionExitEventsAndMusicFilter(testingContext *testing.T) {
	databaseConnection := dbtest.OpenMemory(testingContext)
	temporaryDirectory := testingContext.TempDir()
	logFilePath := filepath.Join(temporaryDirectory, "Journal.2026-06-02T180000.01.log")
	journalLines := []string{
		`{"timestamp":"2026-06-02T18:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
		`{"timestamp":"2026-06-02T18:00:01Z","event":"Commander","Name":"CmdrExit","FID":"F900"}`,
		`{"timestamp":"2026-06-02T18:00:02Z","event":"LoadGame","Commander":"CmdrExit","FID":"F900","Ship":"Mandalay","Odyssey":true}`,
		`{"timestamp":"2026-06-02T18:05:00Z","event":"Music","MusicTrack":"Exploration"}`,
		`{"timestamp":"2026-06-02T18:10:00Z","event":"Music","MusicTrack":"NoTrack"}`,
		`{"timestamp":"2026-06-02T18:15:00Z","event":"Music","MusicTrack":"MainMenu"}`,
		`{"timestamp":"2026-06-02T18:16:00Z","event":"Shutdown"}`,
	}
	if writeError := os.WriteFile(logFilePath, []byte(strings.Join(journalLines, "\n")+"\n"), 0o644); writeError != nil {
		testingContext.Fatal(writeError)
	}

	ingesterInstance := journal.NewIngester(databaseConnection)
	ingestResult, ingestError := ingesterInstance.IngestFile(logFilePath)
	if ingestError != nil {
		testingContext.Fatalf("IngestFile: %v", ingestError)
	}
	if ingestResult.NewEvents != 4 {
		testingContext.Fatalf("NewEvents = %d, want 4 (Commander, LoadGame, Music MainMenu, Shutdown)", ingestResult.NewEvents)
	}

	rows, queryError := databaseConnection.Query(`
		SELECT event, event_uid, COALESCE(commander, ''), fid, profile_id
		FROM journal_events
		ORDER BY timestamp ASC, id ASC`)
	if queryError != nil {
		testingContext.Fatal(queryError)
	}
	defer rows.Close()

	var observedEvents []string
	expectedMainMenuUID := journal.ComputeUID("2026-06-02T18:15:00Z", "Music", "mainmenu")
	expectedShutdownUID := journal.ComputeUID("2026-06-02T18:16:00Z", "Shutdown")
	for rows.Next() {
		var eventName, eventUID, commanderName, frontierID string
		var profileID int64
		if scanError := rows.Scan(&eventName, &eventUID, &commanderName, &frontierID, &profileID); scanError != nil {
			testingContext.Fatal(scanError)
		}
		observedEvents = append(observedEvents, eventName)
		if commanderName != "CmdrExit" || frontierID != "F900" || profileID <= 0 {
			testingContext.Errorf("event %s attribution = (%q, %q, profile=%d), want (CmdrExit, F900, >0)", eventName, commanderName, frontierID, profileID)
		}
		if eventName == "Music" && eventUID != expectedMainMenuUID {
			testingContext.Errorf("Music UID = %q, want %q", eventUID, expectedMainMenuUID)
		}
		if eventName == "Shutdown" && eventUID != expectedShutdownUID {
			testingContext.Errorf("Shutdown UID = %q, want %q", eventUID, expectedShutdownUID)
		}
	}
	if rowsError := rows.Err(); rowsError != nil {
		testingContext.Fatal(rowsError)
	}
	expectedEvents := []string{"Commander", "LoadGame", "Music", "Shutdown"}
	if !slices.Equal(observedEvents, expectedEvents) {
		testingContext.Fatalf("stored events = %v, want %v", observedEvents, expectedEvents)
	}
}

func TestIngestNonPersistedTrailingEventAdvancesRawLastTimestamp(testingContext *testing.T) {
	databaseConnection := dbtest.OpenMemory(testingContext)
	temporaryDirectory := testingContext.TempDir()
	logFileName := "Journal.2026-06-03T100000.01.log"
	logFilePath := filepath.Join(temporaryDirectory, logFileName)
	ingesterInstance := journal.NewIngester(databaseConnection)

	assertJournalMetadata := func(wantStored int64, wantContinuedPart int, wantFirst, wantLast string) {
		testingContext.Helper()
		var eventsStored, persistedCount int64
		var continuedPart int
		var firstTimestamp, lastTimestamp string
		if scanError := databaseConnection.QueryRow(`
			SELECT events_stored, continued_part, COALESCE(first_timestamp, ''), COALESCE(last_timestamp, '')
			FROM ingested_journals WHERE file_name = ?`, logFileName,
		).Scan(&eventsStored, &continuedPart, &firstTimestamp, &lastTimestamp); scanError != nil {
			testingContext.Fatalf("query ingested_journals: %v", scanError)
		}
		if countError := databaseConnection.QueryRow(`SELECT COUNT(*) FROM journal_events WHERE source_file = ?`, logFileName).Scan(&persistedCount); countError != nil {
			testingContext.Fatalf("count journal_events: %v", countError)
		}
		if eventsStored != wantStored || persistedCount != wantStored || continuedPart != wantContinuedPart || firstTimestamp != wantFirst || lastTimestamp != wantLast {
			testingContext.Fatalf("journal metadata = (stored=%d rows=%d cont=%d first=%q last=%q), want (stored=%d rows=%d cont=%d first=%q last=%q)",
				eventsStored, persistedCount, continuedPart, firstTimestamp, lastTimestamp, wantStored, wantStored, wantContinuedPart, wantFirst, wantLast)
		}
	}

	// Fileheader alone advances last_timestamp and marks SessionBoundsChanged=true with NewEvents=0.
	appendJournalLines(testingContext, logFilePath,
		`{"timestamp":"2026-06-03T10:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
	)
	headerResult, headerError := ingesterInstance.IngestFile(logFilePath)
	if headerError != nil {
		testingContext.Fatalf("Fileheader IngestFile: %v", headerError)
	}
	if headerResult.NewEvents != 0 || !headerResult.SessionBoundsChanged || !headerResult.HasChanges() ||
		headerResult.EarliestTimestamp != "2026-06-03T10:00:00Z" || headerResult.LatestTimestamp != "2026-06-03T10:00:00Z" {
		testingContext.Fatalf("unexpected Fileheader result: %+v", headerResult)
	}
	assertJournalMetadata(0, 0, "", "2026-06-03T10:00:00Z")

	appendJournalLines(testingContext, logFilePath,
		`{"timestamp":"2026-06-03T10:00:05Z","event":"LoadGame","Commander":"CmdrCrash","FID":"F901","Ship":"Mandalay","Odyssey":true}`,
		`{"timestamp":"2026-06-03T10:01:00Z","event":"Location","StarSystem":"Sol","SystemAddress":1001,"StarPos":[0,0,0]}`,
		`{"timestamp":"2026-06-03T10:15:00Z","event":"FuelScoop","Scooped":1.4,"Total":32.0}`,
	)
	initialResult, initialError := ingesterInstance.IngestFile(logFilePath)
	if initialError != nil {
		testingContext.Fatalf("initial IngestFile: %v", initialError)
	}
	if initialResult.NewEvents != 2 || !initialResult.SessionBoundsChanged || initialResult.LatestTimestamp != "2026-06-03T10:15:00Z" {
		testingContext.Fatalf("unexpected initial gameplay result: %+v", initialResult)
	}
	assertJournalMetadata(2, 0, "2026-06-03T10:00:05Z", "2026-06-03T10:15:00Z")

	// Append non-persisted SupercruiseExit: advances last_timestamp and sets SessionBoundsChanged=true (HasChanges=true).
	appendJournalLines(testingContext, logFilePath,
		`{"timestamp":"2026-06-03T10:42:30Z","event":"SupercruiseExit","StarSystem":"Sol","SystemAddress":1001,"Body":"Sol"}`,
	)
	trailingResult, trailingError := ingesterInstance.IngestFile(logFilePath)
	if trailingError != nil {
		testingContext.Fatalf("trailing IngestFile: %v", trailingError)
	}
	if trailingResult.NewEvents != 0 || !trailingResult.SessionBoundsChanged || !trailingResult.HasChanges() ||
		trailingResult.EarliestTimestamp != "2026-06-03T10:42:30Z" || trailingResult.LatestTimestamp != "2026-06-03T10:42:30Z" {
		testingContext.Fatalf("expected trailing non-persisted line to set SessionBoundsChanged=true, got %+v", trailingResult)
	}
	assertJournalMetadata(2, 0, "2026-06-03T10:00:05Z", "2026-06-03T10:42:30Z")

	// Append Continued rollover marker: advances last_timestamp and continued_part with SessionBoundsChanged=true.
	appendJournalLines(testingContext, logFilePath,
		`{"timestamp":"2026-06-03T10:59:59Z","event":"Continued","Part":2}`,
	)
	continuedResult, continuedError := ingesterInstance.IngestFile(logFilePath)
	if continuedError != nil {
		testingContext.Fatalf("Continued IngestFile: %v", continuedError)
	}
	if continuedResult.NewEvents != 0 || !continuedResult.SessionBoundsChanged || !continuedResult.HasChanges() ||
		continuedResult.EarliestTimestamp != "2026-06-03T10:59:59Z" || continuedResult.LatestTimestamp != "2026-06-03T10:59:59Z" {
		testingContext.Fatalf("expected Continued line to set SessionBoundsChanged=true, got %+v", continuedResult)
	}
	assertJournalMetadata(2, 2, "2026-06-03T10:00:05Z", "2026-06-03T10:59:59Z")

	// Subsequent idempotent IngestFile and ScanDir passes must report SessionBoundsChanged=false and HasChanges=false,
	// whereas a new rollover file with only Fileheader propagates SessionBoundsChanged=true through ScanDir merge.
	noopFileResult, noopFileErr := ingesterInstance.IngestFile(logFilePath)
	if noopFileErr != nil || noopFileResult.SessionBoundsChanged || noopFileResult.HasChanges() {
		testingContext.Fatalf("expected idempotent IngestFile no-op, got (%+v, %v)", noopFileResult, noopFileErr)
	}
	noopDirResult, noopDirErr := ingesterInstance.ScanDir(testingContext.Context(), temporaryDirectory)
	if noopDirErr != nil || noopDirResult.SessionBoundsChanged || noopDirResult.HasChanges() {
		testingContext.Fatalf("expected idempotent ScanDir no-op, got (%+v, %v)", noopDirResult, noopDirErr)
	}
	partTwoPath := filepath.Join(temporaryDirectory, "Journal.2026-06-03T110000.02.log")
	appendJournalLines(testingContext, partTwoPath,
		`{"timestamp":"2026-06-03T11:00:00Z","event":"Fileheader","part":2,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
	)
	rolloverDirResult, rolloverDirErr := ingesterInstance.ScanDir(testingContext.Context(), temporaryDirectory)
	if rolloverDirErr != nil || !rolloverDirResult.SessionBoundsChanged || !rolloverDirResult.HasChanges() || rolloverDirResult.LatestTimestamp != "2026-06-03T11:00:00Z" {
		testingContext.Fatalf("expected ScanDir merge to propagate SessionBoundsChanged=true, got (%+v, %v)", rolloverDirResult, rolloverDirErr)
	}
	secondNoopDir, secondNoopErr := ingesterInstance.ScanDir(testingContext.Context(), temporaryDirectory)
	if secondNoopErr != nil || secondNoopDir.SessionBoundsChanged || secondNoopDir.HasChanges() {
		testingContext.Fatalf("expected post-rollover ScanDir no-op, got (%+v, %v)", secondNoopDir, secondNoopErr)
	}
}

func TestCanonicalUTCValidationOffsetFallbackAndNonAdvancingIgnoredLines(testingContext *testing.T) {
	databaseConnection := dbtest.OpenMemory(testingContext)
	temporaryDirectory := testingContext.TempDir()
	logFileName := "Journal.2024-02-28T235000.01.log"
	logFilePath := filepath.Join(temporaryDirectory, logFileName)
	ingesterInstance := journal.NewIngester(databaseConnection)

	readLastTimestamp := func() string {
		testingContext.Helper()
		var lastTimestamp string
		if err := databaseConnection.QueryRow(`SELECT COALESCE(last_timestamp, '') FROM ingested_journals WHERE file_name = ?`, logFileName).Scan(&lastTimestamp); err != nil {
			testingContext.Fatalf("read last_timestamp: %v", err)
		}
		return lastTimestamp
	}

	// Valid 400-year (2000) and 4-year (2024) leap-year Feb 29 dates advance last_timestamp via the canonical 20-byte UTC fast path.
	appendJournalLines(testingContext, logFilePath,
		`{"timestamp":"2000-02-28T23:55:00Z","event":"LoadGame","Commander":"CmdrISO","FID":"F902","Ship":"Mandalay","Odyssey":true}`,
		`{"timestamp":"2000-02-29T12:00:00Z","event":"FuelScoop","Scooped":1.0,"Total":16.0}`,
		`{"timestamp":"2024-02-29T23:59:59Z","event":"FuelScoop","Scooped":2.0,"Total":16.0}`,
	)
	leapResult, leapErr := ingesterInstance.IngestFile(logFilePath)
	if leapErr != nil || !leapResult.SessionBoundsChanged || readLastTimestamp() != "2024-02-29T23:59:59Z" {
		testingContext.Fatalf("leap-year Feb 29 result=(%+v, %v) last=%q", leapResult, leapErr, readLastTimestamp())
	}

	// Invalid 20-byte UTC-shaped calendar dates and out-of-range clock components (all > 2024 lexicographically) must be rejected.
	appendJournalLines(testingContext, logFilePath,
		`{"timestamp":"2025-02-29T12:00:00Z","event":"FuelScoop","Scooped":1.0}`,
		`{"timestamp":"2100-02-29T12:00:00Z","event":"FuelScoop","Scooped":1.0}`,
		`{"timestamp":"2026-02-30T12:00:00Z","event":"FuelScoop","Scooped":1.0}`,
		`{"timestamp":"2026-04-31T12:00:00Z","event":"FuelScoop","Scooped":1.0}`,
		`{"timestamp":"2026-13-01T12:00:00Z","event":"FuelScoop","Scooped":1.0}`,
		`{"timestamp":"2026-00-15T12:00:00Z","event":"FuelScoop","Scooped":1.0}`,
		`{"timestamp":"2026-06-00T12:00:00Z","event":"FuelScoop","Scooped":1.0}`,
		`{"timestamp":"2026-06-01T24:00:00Z","event":"FuelScoop","Scooped":1.0}`,
		`{"timestamp":"2026-06-01T12:60:00Z","event":"FuelScoop","Scooped":1.0}`,
		`{"timestamp":"2026-06-01T12:00:60Z","event":"FuelScoop","Scooped":1.0}`,
	)
	invalidResult, invalidErr := ingesterInstance.IngestFile(logFilePath)
	if invalidErr != nil || invalidResult.SessionBoundsChanged || invalidResult.HasChanges() || readLastTimestamp() != "2024-02-29T23:59:59Z" {
		testingContext.Fatalf("expected invalid calendar timestamps to be ignored, got (%+v, %v) last=%q", invalidResult, invalidErr, readLastTimestamp())
	}

	// Non-UTC offset timestamp falls back to NormalizeISO and stores canonical UTC.
	appendJournalLines(testingContext, logFilePath,
		`{"timestamp":"2026-06-03T12:30:00+02:00","event":"FuelScoop","Scooped":1.5}`,
	)
	offsetResult, offsetErr := ingesterInstance.IngestFile(logFilePath)
	if offsetErr != nil || !offsetResult.SessionBoundsChanged || readLastTimestamp() != "2026-06-03T10:30:00Z" {
		testingContext.Fatalf("expected non-UTC offset normalization to 2026-06-03T10:30:00Z, got (%+v, %v) last=%q", offsetResult, offsetErr, readLastTimestamp())
	}

	// Non-advancing canonical UTC ignored lines (earlier or equal timestamp) must keep SessionBoundsChanged=false.
	appendJournalLines(testingContext, logFilePath,
		`{"timestamp":"2026-06-03T10:15:00Z","event":"FuelScoop","Scooped":1.0}`,
		`{"timestamp":"2026-06-03T10:30:00Z","event":"FuelScoop","Scooped":1.0}`,
	)
	nonAdvancingResult, nonAdvancingErr := ingesterInstance.IngestFile(logFilePath)
	if nonAdvancingErr != nil || nonAdvancingResult.SessionBoundsChanged || nonAdvancingResult.HasChanges() || readLastTimestamp() != "2026-06-03T10:30:00Z" {
		testingContext.Fatalf("expected non-advancing ignored lines to report HasChanges=false, got (%+v, %v) last=%q",
			nonAdvancingResult, nonAdvancingErr, readLastTimestamp())
	}
}
