package replay_test

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"planisphere/internal/replay"
	"planisphere/internal/testutil/dbtest"
	"planisphere/internal/testutil/journaltest"
)

func TestPlaySessionsShiftedRolloverAndBoundedLookahead(testingContext *testing.T) {
	databaseConnection := dbtest.OpenMemory(testingContext)

	journaltest.IngestFiles(testingContext, databaseConnection, map[string][]string{
		// Closed 3-part rollover with shifted Frontier filename timestamps where Part 2 has no LoadGame or Statistics.
		"Journal.2026-04-12T120000.01.log": {
			`{"timestamp":"2026-04-12T12:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-04-12T12:00:00Z","event":"LoadGame","Commander":"CmdrShift","FID":"F707","Ship":"Mandalay","Odyssey":true}`,
			`{"timestamp":"2026-04-12T12:00:02Z","event":"Statistics","Exploration":{"Time_Played":3600}}`,
			`{"timestamp":"2026-04-12T13:59:59Z","event":"Continued","Part":2}`,
		},
		"Journal.2026-04-12T140000.02.log": {
			`{"timestamp":"2026-04-12T14:00:00Z","event":"Fileheader","part":2,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-04-12T14:30:00Z","event":"FSDJump","StarSystem":"Colonia","SystemAddress":5001,"StarPos":[10,20,30],"JumpDist":65.2}`,
			`{"timestamp":"2026-04-12T15:59:59Z","event":"Continued","Part":3}`,
		},
		"Journal.2026-04-12T160000.03.log": {
			`{"timestamp":"2026-04-12T16:00:00Z","event":"Fileheader","part":3,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-04-12T16:30:00Z","event":"Shutdown"}`,
		},
		// Active 2-part rollover with local-offset shifted filename stems (UTC-7: 110000 -> 130000 while events are 18:00Z -> 20:30Z)
		// where Part 2 stores zero journal_events rows and only advances ingested_journals.last_timestamp via FuelScoop.
		"Journal.2026-04-12T110000.01.log": {
			`{"timestamp":"2026-04-12T18:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-04-12T18:00:00Z","event":"LoadGame","Commander":"CmdrShift","FID":"F707","Ship":"Mandalay","Odyssey":true}`,
			`{"timestamp":"2026-04-12T18:00:02Z","event":"Statistics","Exploration":{"Time_Played":19800}}`,
			`{"timestamp":"2026-04-12T19:00:00Z","event":"FSDJump","StarSystem":"Sagittarius A*","SystemAddress":6001,"StarPos":[25,0,25900],"JumpDist":60.0}`,
			`{"timestamp":"2026-04-12T19:59:59Z","event":"Continued","Part":2}`,
		},
		"Journal.2026-04-12T130000.02.log": {
			`{"timestamp":"2026-04-12T20:00:00Z","event":"Fileheader","part":2,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-04-12T20:30:00Z","event":"FuelScoop","Scooped":4.0,"Total":32.0}`,
		},
	})

	sessions, queryError := replay.QueryPlaySessionsScoped(databaseConnection, "", "", replay.ProfileScope{})
	if queryError != nil {
		testingContext.Fatalf("QueryPlaySessionsScoped: %v", queryError)
	}
	if len(sessions) != 2 {
		testingContext.Fatalf("expected 2 merged rollover sessions, got %d: %+v", len(sessions), sessions)
	}
	if gotThreePart := sessions[0].End.Sub(sessions[0].Start); gotThreePart != 270*time.Minute {
		testingContext.Fatalf("3-part shifted rollover duration = %v, want 4h30m", gotThreePart)
	}
	if gotActiveTail := sessions[1].End.Sub(sessions[1].Start); gotActiveTail != 150*time.Minute {
		testingContext.Fatalf("2-part active shifted rollover duration = %v, want 2h30m", gotActiveTail)
	}

	careerDuration, careerFound, careerError := replay.QueryCareerPlayDurationScoped(databaseConnection, replay.ProfileScope{})
	wantCareer := 19800*time.Second + (150*time.Minute - 2*time.Second)
	if careerError != nil || !careerFound || careerDuration != wantCareer {
		testingContext.Fatalf("career duration with active shifted Part 2 tail = %v (found=%v, err=%v), want %v",
			careerDuration, careerFound, careerError, wantCareer)
	}

	// Bounded window ending inside Part 2 closes lookahead on Part 3's Shutdown without leaking the 18:00 session.
	boundedSessions, boundedError := replay.QueryPlaySessionsScoped(
		databaseConnection, "2026-04-12T12:00:00Z", "2026-04-12T15:00:00Z", replay.ProfileScope{},
	)
	if boundedError != nil {
		testingContext.Fatalf("bounded shifted rollover QueryPlaySessionsScoped: %v", boundedError)
	}
	if len(boundedSessions) != 1 || boundedSessions[0].End.Sub(boundedSessions[0].Start) != 270*time.Minute {
		testingContext.Fatalf("expected single 4h30m session from bounded shifted rollover lookahead, got %+v", boundedSessions)
	}
	clippedDuration, clippedFound := replay.SumPlayDuration(boundedSessions, "2026-04-12T12:00:00Z", "2026-04-12T15:00:00Z")
	if !clippedFound || clippedDuration != 180*time.Minute {
		testingContext.Fatalf("clipped shifted rollover duration = %v (found=%v), want 3h", clippedDuration, clippedFound)
	}
}

func TestPlaySessionsDisconnectPreLoadCommanderAndSharedProfileFile(testingContext *testing.T) {
	databaseConnection := dbtest.OpenMemory(testingContext)

	journaltest.IngestFiles(testingContext, databaseConnection, map[string][]string{
		// Disconnect at 10:20 followed by relog emitting Commander 2s before LoadGame at 10:50:
		// offline gap 10:20..10:50 must not be stretched by the pre-LoadGame Commander event.
		"Journal.2026-06-06T100000.01.log": {
			`{"timestamp":"2026-06-06T10:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-06-06T10:00:00Z","event":"LoadGame","Commander":"CmdrDisconnect","FID":"F801","Ship":"Mandalay","Odyssey":true}`,
			`{"timestamp":"2026-06-06T10:20:00Z","event":"FSDJump","StarSystem":"Sol","SystemAddress":1001,"StarPos":[0,0,0],"JumpDist":5.0}`,
			`{"timestamp":"2026-06-06T10:49:58Z","event":"Commander","FID":"F801","Name":"CmdrDisconnect"}`,
			`{"timestamp":"2026-06-06T10:50:00Z","event":"LoadGame","Commander":"CmdrDisconnect","FID":"F801","Ship":"Mandalay","Odyssey":true}`,
			`{"timestamp":"2026-06-06T11:10:00Z","event":"Shutdown"}`,
		},
		// Shared multi-profile file: Profile 1 plays 20m unclosed before ClearSavedGame, then Profile 2
		// plays 1h (without LoadGame, ending on FuelScoop advancing ingested_journals.last_timestamp to 14:25:10Z).
		"Journal.2026-06-06T130000.01.log": {
			`{"timestamp":"2026-06-06T13:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-06-06T13:00:00Z","event":"LoadGame","Commander":"CmdrWipeBefore","FID":"F802","Ship":"CobraMkIII","Odyssey":true}`,
			`{"timestamp":"2026-06-06T13:00:02Z","event":"Statistics","Exploration":{"Time_Played":3600}}`,
			`{"timestamp":"2026-06-06T13:20:00Z","event":"FSDJump","StarSystem":"Achenar","SystemAddress":2002,"StarPos":[10,0,0],"JumpDist":8.0}`,
			`{"timestamp":"2026-06-06T13:25:00Z","event":"ClearSavedGame","Name":"CmdrWipeBefore","FID":"F802"}`,
			`{"timestamp":"2026-06-06T13:25:05Z","event":"NewCommander","Name":"CmdrWipeAfter","FID":"F803","Package":"Sidewinder"}`,
			`{"timestamp":"2026-06-06T13:25:10Z","event":"FSDJump","StarSystem":"Dromi","SystemAddress":3003,"StarPos":[15,0,0],"JumpDist":4.0}`,
			`{"timestamp":"2026-06-06T14:25:10Z","event":"FuelScoop","Scooped":1.5,"Total":8.0}`,
		},
	})

	var disconnectID, beforeID, afterID int64
	if err := databaseConnection.QueryRow(`SELECT id FROM commander_profiles WHERE display_name = 'CmdrDisconnect'`).Scan(&disconnectID); err != nil {
		testingContext.Fatalf("lookup CmdrDisconnect: %v", err)
	}
	if err := databaseConnection.QueryRow(`SELECT id FROM commander_profiles WHERE display_name = 'CmdrWipeBefore'`).Scan(&beforeID); err != nil {
		testingContext.Fatalf("lookup CmdrWipeBefore: %v", err)
	}
	if err := databaseConnection.QueryRow(`SELECT id FROM commander_profiles WHERE display_name = 'CmdrWipeAfter'`).Scan(&afterID); err != nil {
		testingContext.Fatalf("lookup CmdrWipeAfter: %v", err)
	}

	disconnectSessions, disconnectErr := replay.QueryPlaySessionsScoped(databaseConnection, "", "", replay.NewProfileScope([]int64{disconnectID}))
	if disconnectErr != nil || len(disconnectSessions) != 2 {
		testingContext.Fatalf("CmdrDisconnect sessions = %+v (err=%v), want 2", disconnectSessions, disconnectErr)
	}
	firstDuration := disconnectSessions[0].End.Sub(disconnectSessions[0].Start)
	secondDuration := disconnectSessions[1].End.Sub(disconnectSessions[1].Start)
	if firstDuration != 20*time.Minute || secondDuration != 20*time.Minute {
		testingContext.Fatalf("CmdrDisconnect durations = (%v, %v), want (20m, 20m)", firstDuration, secondDuration)
	}

	allSessions, allErr := replay.QueryPlaySessionsScoped(databaseConnection, "", "", replay.ProfileScope{})
	if allErr != nil || len(allSessions) != 4 {
		testingContext.Fatalf("AllEnabled sessions = %+v (err=%v), want 4", allSessions, allErr)
	}
	if gotBefore := allSessions[2].End.Sub(allSessions[2].Start); allSessions[2].ProfileID != beforeID || gotBefore != 20*time.Minute {
		testingContext.Fatalf("CmdrWipeBefore AllEnabled session = %+v (%v), want 20m", allSessions[2], gotBefore)
	}
	if gotAfter := allSessions[3].End.Sub(allSessions[3].Start); allSessions[3].ProfileID != afterID || gotAfter != 60*time.Minute {
		testingContext.Fatalf("CmdrWipeAfter truncated shared-file session = %+v (%v), want 1h", allSessions[3], gotAfter)
	}

	scopedBefore, scopedErr := replay.QueryPlaySessionsScoped(databaseConnection, "", "", replay.NewProfileScope([]int64{beforeID}))
	if scopedErr != nil || len(scopedBefore) != 1 || scopedBefore[0].End.Sub(scopedBefore[0].Start) != 20*time.Minute {
		testingContext.Fatalf("CmdrWipeBefore single-profile scoped session = %+v (err=%v), want 20m", scopedBefore, scopedErr)
	}
}

func TestPlaySessionsClosedSessionFollowedByTruncatedHeadFile(testingContext *testing.T) {
	databaseConnection := dbtest.OpenMemory(testingContext)
	journaltest.IngestFiles(testingContext, databaseConnection, map[string][]string{
		// File 1 closes via Music:MainMenu at 10:30 with a trailing Shutdown at 10:35 that must be ignored.
		"Journal.2026-06-07T100000.01.log": {
			`{"timestamp":"2026-06-07T10:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-06-07T10:00:00Z","event":"LoadGame","Commander":"CmdrTruncNext","FID":"F901","Ship":"Mandalay","Odyssey":true}`,
			`{"timestamp":"2026-06-07T10:30:00Z","event":"Music","MusicTrack":"MainMenu"}`,
			`{"timestamp":"2026-06-07T10:35:00Z","event":"Shutdown"}`,
		},
		// File 2 lacks LoadGame (truncated head) and exits via Music:MainMenu at 12:25 before Shutdown at 12:30.
		"Journal.2026-06-07T120000.01.log": {
			`{"timestamp":"2026-06-07T12:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-06-07T12:00:00Z","event":"Commander","FID":"F901","Name":"CmdrTruncNext"}`,
			`{"timestamp":"2026-06-07T12:05:00Z","event":"FSDJump","StarSystem":"Sol","SystemAddress":1001,"StarPos":[0,0,0],"JumpDist":5.0}`,
			`{"timestamp":"2026-06-07T12:25:00Z","event":"Music","MusicTrack":"MainMenu"}`,
			`{"timestamp":"2026-06-07T12:30:00Z","event":"Shutdown"}`,
		},
		// File 3 lacks LoadGame and follows a closed EDDiscovery session (13:00..13:15) without being suppressed.
		"Journal.2026-06-07T140000.01.log": {
			`{"timestamp":"2026-06-07T14:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-06-07T14:00:00Z","event":"Commander","FID":"F901","Name":"CmdrTruncNext"}`,
			`{"timestamp":"2026-06-07T14:10:00Z","event":"FSDJump","StarSystem":"Colonia","SystemAddress":2002,"StarPos":[10,0,0],"JumpDist":5.0}`,
			`{"timestamp":"2026-06-07T14:25:00Z","event":"Music","MusicTrack":"MainMenu"}`,
			`{"timestamp":"2026-06-07T14:30:00Z","event":"Shutdown"}`,
		},
	})
	journaltest.InsertParsedLines(
		testingContext,
		databaseConnection,
		`{"timestamp":"2026-06-07T13:00:00Z","event":"LoadGame","Commander":"CmdrTruncNext","FID":"F901","Ship":"Mandalay"}`,
		`{"timestamp":"2026-06-07T13:15:00Z","event":"Music","MusicTrack":"MainMenu"}`,
		`{"timestamp":"2026-06-07T13:20:00Z","event":"Shutdown"}`,
	)
	if _, err := databaseConnection.Exec(`UPDATE journal_events SET source_file = 'EDDiscovery' WHERE timestamp BETWEEN '2026-06-07T13:00:00Z' AND '2026-06-07T13:20:00Z'`); err != nil {
		testingContext.Fatalf("set EDDiscovery source_file: %v", err)
	}

	sessions, queryError := replay.QueryPlaySessionsScoped(databaseConnection, "", "", replay.ProfileScope{})
	if queryError != nil || len(sessions) != 4 {
		testingContext.Fatalf("QueryPlaySessionsScoped = %+v (err=%v), want 4 sessions", sessions, queryError)
	}
	wantDurations := []time.Duration{30 * time.Minute, 20 * time.Minute, 15 * time.Minute, 15 * time.Minute}
	for index, want := range wantDurations {
		if got := sessions[index].End.Sub(sessions[index].Start); got != want {
			testingContext.Fatalf("session[%d] duration = %v (%s..%s), want %v",
				index, got, sessions[index].Start.Format(time.RFC3339), sessions[index].End.Format(time.RFC3339), want)
		}
	}
}

type prepareSpyQueryer struct {
	*sql.DB
	perFilePrepareCount int
}

func (spy *prepareSpyQueryer) Prepare(query string) (*sql.Stmt, error) {
	if strings.Contains(query, "source_file = ?") {
		spy.perFilePrepareCount++
	}
	return spy.DB.Prepare(query)
}

func TestPlaySessionsScopedSharedFileAndOutOfScopeLoadGame(testingContext *testing.T) {
	databaseConnection := dbtest.OpenMemory(testingContext)
	journaltest.IngestFiles(testingContext, databaseConnection, map[string][]string{
		// Out-of-scope Profile B file whose LoadGame precedes the bounded query start (08:15Z).
		"Journal.2026-06-08T080000.01.log": {
			`{"timestamp":"2026-06-08T08:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-06-08T08:00:00Z","event":"LoadGame","Commander":"CmdrBeta","FID":"F951","Ship":"Asp","Odyssey":true}`,
			`{"timestamp":"2026-06-08T08:25:00Z","event":"FSDJump","StarSystem":"Sol","SystemAddress":1001,"StarPos":[0,0,0],"JumpDist":5.0}`,
			`{"timestamp":"2026-06-08T08:40:00Z","event":"Shutdown"}`,
		},
		// In-scope Profile A closed file overlapping the bounded window.
		"Journal.2026-06-08T082000.01.log": {
			`{"timestamp":"2026-06-08T08:20:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-06-08T08:20:00Z","event":"LoadGame","Commander":"CmdrAlpha","FID":"F950","Ship":"Mandalay","Odyssey":true}`,
			`{"timestamp":"2026-06-08T08:30:00Z","event":"Shutdown"}`,
		},
		// Shared file: Profile A unclosed at 10:15Z, then Profile B LoadGame at 10:30Z advancing last_timestamp to 11:00Z.
		"Journal.2026-06-08T100000.01.log": {
			`{"timestamp":"2026-06-08T10:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-06-08T10:00:00Z","event":"LoadGame","Commander":"CmdrAlpha","FID":"F950","Ship":"Mandalay","Odyssey":true}`,
			`{"timestamp":"2026-06-08T10:15:00Z","event":"FSDJump","StarSystem":"Achenar","SystemAddress":2002,"StarPos":[10,0,0],"JumpDist":8.0}`,
			`{"timestamp":"2026-06-08T10:30:00Z","event":"LoadGame","Commander":"CmdrBeta","FID":"F951","Ship":"Asp","Odyssey":true}`,
			`{"timestamp":"2026-06-08T11:00:00Z","event":"FuelScoop","Scooped":2.0,"Total":10.0}`,
		},
	})

	var alphaProfileID int64
	if err := databaseConnection.QueryRow(`SELECT id FROM commander_profiles WHERE display_name = 'CmdrAlpha'`).Scan(&alphaProfileID); err != nil {
		testingContext.Fatalf("lookup CmdrAlpha: %v", err)
	}

	spy := &prepareSpyQueryer{DB: databaseConnection}
	boundedAlpha, boundedErr := replay.QueryPlaySessionsScoped(
		spy, "2026-06-08T08:15:00Z", "2026-06-08T08:50:00Z", replay.NewProfileScope([]int64{alphaProfileID}),
	)
	if boundedErr != nil || len(boundedAlpha) != 1 || boundedAlpha[0].End.Sub(boundedAlpha[0].Start) != 10*time.Minute {
		testingContext.Fatalf("boundedAlpha = %+v (err=%v), want single 10m session", boundedAlpha, boundedErr)
	}
	if spy.perFilePrepareCount != 0 {
		testingContext.Fatalf("perFilePrepareCount = %d, want 0 (out-of-scope LoadGame file must not trigger per-file scan)", spy.perFilePrepareCount)
	}

	unscopedAll, allErr := replay.QueryPlaySessionsScoped(databaseConnection, "2026-06-08T09:50:00Z", "", replay.ProfileScope{})
	if allErr != nil || len(unscopedAll) != 2 {
		testingContext.Fatalf("unscopedAll = %+v (err=%v), want 2 sessions", unscopedAll, allErr)
	}
	scopedAlpha, scopedErr := replay.QueryPlaySessionsScoped(
		databaseConnection, "2026-06-08T09:50:00Z", "", replay.NewProfileScope([]int64{alphaProfileID}),
	)
	if scopedErr != nil || len(scopedAlpha) != 1 {
		testingContext.Fatalf("scopedAlpha = %+v (err=%v), want 1 session", scopedAlpha, scopedErr)
	}
	wantDuration := unscopedAll[0].End.Sub(unscopedAll[0].Start)
	gotDuration := scopedAlpha[0].End.Sub(scopedAlpha[0].Start)
	if wantDuration != 15*time.Minute || gotDuration != wantDuration {
		testingContext.Fatalf("scoped shared-file duration = %v (unscoped=%v), want 15m without Profile B bleed", gotDuration, wantDuration)
	}
}
