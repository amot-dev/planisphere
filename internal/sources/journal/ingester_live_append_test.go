package journal_test

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"planisphere/internal/core/db"
	"planisphere/internal/sources/journal"
	"planisphere/internal/testutil/dbtest"
)

func appendJournalLines(testingContext *testing.T, logPath string, lines ...string) {
	testingContext.Helper()
	handle, openError := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if openError != nil {
		testingContext.Fatal(openError)
	}
	if _, writeError := handle.WriteString(strings.Join(lines, "\n") + "\n"); writeError != nil {
		if closeError := handle.Close(); closeError != nil {
			testingContext.Logf("close after write failure: %v", closeError)
		}
		testingContext.Fatal(writeError)
	}
	if closeError := handle.Close(); closeError != nil {
		testingContext.Fatal(closeError)
	}
}

func snapshotCommanderTablesState(testingContext *testing.T, databaseConnection *sql.DB) string {
	testingContext.Helper()
	var builder strings.Builder
	queries := []string{
		`SELECT id, event, COALESCE(commander, ''), fid, universe, profile_id FROM journal_events ORDER BY id ASC`,
		`SELECT id, profile_key, display_name, fid, universe, era_index, is_archived_career, has_manual_override, enabled, COALESCE(first_seen, ''), COALESCE(last_seen, '') FROM commander_profiles ORDER BY id ASC`,
		`SELECT profile_id, raw_name, fid, universe, start_timestamp, end_timestamp, event_count, is_current, source FROM commander_aliases ORDER BY profile_id ASC, raw_name ASC`,
		`SELECT name, fid, enabled, COALESCE(first_seen, ''), COALESCE(last_seen, '') FROM commanders ORDER BY name ASC`,
	}
	for queryIndex, sqlQuery := range queries {
		appendQuerySnapshot(testingContext, databaseConnection, &builder, queryIndex, sqlQuery)
		builder.WriteString("---\n")
	}
	return builder.String()
}

func appendQuerySnapshot(
	testingContext *testing.T,
	databaseConnection *sql.DB,
	builder *strings.Builder,
	queryIndex int,
	sqlQuery string,
) {
	testingContext.Helper()
	rows, queryError := databaseConnection.Query(sqlQuery)
	if queryError != nil {
		testingContext.Fatalf("snapshot query %d: %v", queryIndex, queryError)
	}
	defer rows.Close()

	columnNames, columnsError := rows.Columns()
	if columnsError != nil {
		testingContext.Fatalf("snapshot columns %d: %v", queryIndex, columnsError)
	}
	columnValues := make([]any, len(columnNames))
	columnPointers := make([]any, len(columnNames))
	for columnIndex := range columnValues {
		columnPointers[columnIndex] = &columnValues[columnIndex]
	}
	for rows.Next() {
		if scanError := rows.Scan(columnPointers...); scanError != nil {
			testingContext.Fatal(scanError)
		}
		for columnIndex, columnValue := range columnValues {
			if columnIndex > 0 {
				builder.WriteByte('|')
			}
			if byteSlice, ok := columnValue.([]byte); ok {
				builder.Write(byteSlice)
			} else {
				builder.WriteString(fmt.Sprint(columnValue))
			}
		}
		builder.WriteByte('\n')
	}
	if rowsError := rows.Err(); rowsError != nil {
		testingContext.Fatal(rowsError)
	}
}

func connRunResolveChanged(databaseConnection *sql.DB, changed *bool) error {
	return db.WithTx(databaseConnection, func(transaction *sql.Tx) error {
		var resolveError error
		*changed, resolveError = db.ResolveCommandersChanged(transaction)
		return resolveError
	})
}

func seedLiveAppendSession(testingContext *testing.T) (*sql.DB, *journal.Ingester, string, string) {
	testingContext.Helper()
	databaseConnection := dbtest.OpenMemory(testingContext)
	temporaryDirectory := testingContext.TempDir()
	logPath := filepath.Join(temporaryDirectory, "Journal.2026-05-01T100000.01.log")
	ingester := journal.NewIngester(databaseConnection)

	appendJournalLines(testingContext, logPath,
		`{"timestamp":"2026-05-01T10:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
		`{"timestamp":"2026-05-01T10:00:01Z","event":"Commander","Name":"CmdrFast","FID":"F500"}`,
		`{"timestamp":"2026-05-01T10:00:02Z","event":"LoadGame","Commander":"CmdrFast","FID":"F500","Ship":"Mandalay","Odyssey":true}`,
		`{"timestamp":"2026-05-01T10:00:03Z","event":"Statistics","Exploration":{"Systems_Visited":80,"Total_Hyperspace_Jumps":75}}`,
		`{"timestamp":"2026-05-01T10:00:04Z","event":"Location","StarSystem":"Sol","SystemAddress":1001,"StarPos":[0,0,0]}`,
	)
	initialResult, ingestError := ingester.IngestFile(logPath)
	if ingestError != nil || initialResult.NewEvents != 4 || !initialResult.ProfilesChanged {
		testingContext.Fatalf("initial IngestFile = (%+v, %v), want NewEvents=4 ProfilesChanged=true", initialResult, ingestError)
	}
	return databaseConnection, ingester, temporaryDirectory, logPath
}

func TestIngestFileLiveAppendFastPathEquivalenceAndDirectProbe(testingContext *testing.T) {
	databaseConnection, ingester, _, logPath := seedLiveAppendSession(testingContext)

	// Single-event FSDJump and Scan live appends hit the O(added) fast path and match full ResolveCommanders across all 4 tables.
	appendJournalLines(testingContext, logPath,
		`{"timestamp":"2026-05-01T10:05:00Z","event":"FSDJump","StarSystem":"Alpha Centauri","SystemAddress":1002,"StarPos":[1,2,3],"JumpDist":4.3}`,
	)
	jumpResult, jumpError := ingester.IngestFile(logPath)
	if jumpError != nil || jumpResult.NewEvents != 1 || jumpResult.CommandersBackfilled != 0 || jumpResult.ProfilesChanged {
		testingContext.Fatalf("live FSDJump IngestFile = (%+v, %v)", jumpResult, jumpError)
	}
	appendJournalLines(testingContext, logPath,
		`{"timestamp":"2026-05-01T10:06:00Z","event":"Scan","ScanType":"Detailed","BodyName":"Alpha Centauri A 1","BodyID":1,"StarSystem":"Alpha Centauri","SystemAddress":1002,"PlanetClass":"Rocky body"}`,
	)
	scanResult, scanError := ingester.IngestFile(logPath)
	if scanError != nil || scanResult.NewEvents != 1 || scanResult.CommandersBackfilled != 0 || scanResult.ProfilesChanged {
		testingContext.Fatalf("live Scan IngestFile = (%+v, %v)", scanResult, scanError)
	}

	stateAfterFastPath := snapshotCommanderTablesState(testingContext, databaseConnection)
	var changedOnFullVerify bool
	if verifyError := connRunResolveChanged(databaseConnection, &changedOnFullVerify); verifyError != nil {
		testingContext.Fatalf("full ResolveCommandersChanged verification: %v", verifyError)
	}
	stateAfterFullResolve := snapshotCommanderTablesState(testingContext, databaseConnection)
	if changedOnFullVerify || stateAfterFastPath != stateAfterFullResolve {
		testingContext.Fatalf("fast-path DB state diverged from full ResolveCommanders:\nfast:\n%s\nfull:\n%s", stateAfterFastPath, stateAfterFullResolve)
	}

	// Verify TryResolveLiveAppend directly reports matched=true on valid tip append and matched=false with an unbound expedition.
	probeTransaction, beginError := databaseConnection.Begin()
	if beginError != nil {
		testingContext.Fatal(beginError)
	}
	defer func() {
		if rollbackError := probeTransaction.Rollback(); rollbackError != nil && !errors.Is(rollbackError, sql.ErrTxDone) {
			testingContext.Errorf("rollback probe transaction: %v", rollbackError)
		}
	}()

	probeInsert, insertError := probeTransaction.Exec(
		`INSERT INTO journal_events (event_uid, timestamp, event, commander, fid, universe, raw_json, ingested_at) VALUES ('probe-1', '2026-05-01T10:07:00Z', 'Scan', 'CmdrFast', 'F500', 'live', '{}', '2026-05-01T10:07:00Z')`,
	)
	if insertError != nil {
		testingContext.Fatal(insertError)
	}
	probeID, lastIDError := probeInsert.LastInsertId()
	if lastIDError != nil {
		testingContext.Fatal(lastIDError)
	}
	var probeBatch db.LiveAppendBatch
	probeBatch.ObserveInserted(probeID, "Scan", "CmdrFast", "F500", "live", "2026-05-01T10:07:00Z")
	if matched, fastError := db.TryResolveLiveAppend(probeTransaction, probeBatch); fastError != nil || !matched {
		testingContext.Fatalf("expected TryResolveLiveAppend matched=true, got (%v, %v)", matched, fastError)
	}
	if _, expeditionError := probeTransaction.Exec(
		`INSERT INTO expeditions (name, status, commander_profile_id, created_at, updated_at) VALUES ('Unbound', 'planning', 0, '2026-05-01T10:07:00Z', '2026-05-01T10:07:00Z')`,
	); expeditionError != nil {
		testingContext.Fatal(expeditionError)
	}
	if matchedUnbound, fastError := db.TryResolveLiveAppend(probeTransaction, probeBatch); fastError != nil || matchedUnbound {
		testingContext.Fatalf("expected TryResolveLiveAppend matched=false with unbound expedition, got (%v, %v)", matchedUnbound, fastError)
	}
}

func TestIngestFileLiveAppendFallbacksRenameAndCareerWipe(testingContext *testing.T) {
	databaseConnection, ingester, temporaryDirectory, logPath := seedLiveAppendSession(testingContext)

	// Routine non-splitting Statistics falls back cleanly without flagging ProfilesChanged.
	appendJournalLines(testingContext, logPath,
		`{"timestamp":"2026-05-01T10:10:00Z","event":"Statistics","Exploration":{"Systems_Visited":82,"Total_Hyperspace_Jumps":76}}`,
	)
	routineStatsResult, statsError := ingester.IngestFile(logPath)
	if statsError != nil || routineStatsResult.NewEvents != 1 || routineStatsResult.ProfilesChanged {
		testingContext.Fatalf("routine Statistics IngestFile = (%+v, %v), want ProfilesChanged=false", routineStatsResult, statsError)
	}

	// Out-of-order historical timestamp (< last_seen) falls back cleanly and stamps profile_id accurately.
	backfillPath := filepath.Join(temporaryDirectory, "Journal.2026-05-01T095000.01.log")
	appendJournalLines(testingContext, backfillPath,
		`{"timestamp":"2026-05-01T10:02:00Z","event":"LoadGame","Commander":"CmdrFast","FID":"F500","Ship":"Mandalay","Odyssey":true}`,
		`{"timestamp":"2026-05-01T10:02:30Z","event":"FSDJump","StarSystem":"Sirius","SystemAddress":1003,"StarPos":[3,4,5],"JumpDist":8.6}`,
	)
	outOfOrderResult, outOfOrderError := ingester.IngestFile(backfillPath)
	if outOfOrderError != nil || outOfOrderResult.NewEvents != 2 || outOfOrderResult.ProfilesChanged {
		testingContext.Fatalf("out-of-order IngestFile = (%+v, %v)", outOfOrderResult, outOfOrderError)
	}

	// Commander rename alias on same FID falls back to full ResolveCommanders and reports ProfilesChanged=true.
	appendJournalLines(testingContext, logPath,
		`{"timestamp":"2026-05-01T10:20:00Z","event":"LoadGame","Commander":"CmdrFastRenamed","FID":"F500","Ship":"Mandalay","Odyssey":true}`,
	)
	renameResult, renameError := ingester.IngestFile(logPath)
	if renameError != nil || renameResult.NewEvents != 1 || !renameResult.ProfilesChanged {
		testingContext.Fatalf("rename IngestFile = (%+v, %v), want ProfilesChanged=true", renameResult, renameError)
	}

	// Live Statistics career-wipe drop falls back to full ResolveCommanders, splits eras, and reports ProfilesChanged=true.
	wipeLogPath := filepath.Join(temporaryDirectory, "Journal.2026-05-01T110000.01.log")
	appendJournalLines(testingContext, wipeLogPath,
		`{"timestamp":"2026-05-01T11:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
		`{"timestamp":"2026-05-01T11:00:01Z","event":"Commander","Name":"CmdrFastRenamed","FID":"F500"}`,
		`{"timestamp":"2026-05-01T11:00:02Z","event":"LoadGame","Commander":"CmdrFastRenamed","FID":"F500","Ship":"SideWinder","Odyssey":true}`,
		`{"timestamp":"2026-05-01T11:00:03Z","event":"Statistics","Exploration":{"Systems_Visited":1,"Total_Hyperspace_Jumps":0}}`,
	)
	wipeResult, wipeError := ingester.IngestFile(wipeLogPath)
	if wipeError != nil || wipeResult.NewEvents != 3 || !wipeResult.ProfilesChanged {
		testingContext.Fatalf("Statistics career-wipe IngestFile = (%+v, %v), want NewEvents=3 ProfilesChanged=true", wipeResult, wipeError)
	}
	var eraCount int
	if queryError := databaseConnection.QueryRow(`SELECT COUNT(*) FROM commander_profiles WHERE fid = 'F500'`).Scan(&eraCount); queryError != nil || eraCount != 2 {
		testingContext.Fatalf("expected 2 commander_profiles eras after Statistics wipe drop, got %d (err=%v)", eraCount, queryError)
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
