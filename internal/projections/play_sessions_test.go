package projections_test

import (
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"planisphere/internal/core/db"
	"planisphere/internal/core/events"
	"planisphere/internal/core/projection"
	"planisphere/internal/projections"
	"planisphere/internal/replay"
	"planisphere/internal/sources/journal"
	"planisphere/internal/store/settings"
	"planisphere/internal/testutil/dbtest"
	"planisphere/internal/testutil/journaltest"
)

func TestPlaySessionsCachingSelectiveInvalidationAndCommanderFilter(testingContext *testing.T) {
	databaseConnection := dbtest.OpenMemory(testingContext)
	journaltest.IngestLines(
		testingContext,
		databaseConnection,
		`{"timestamp":"2026-06-01T10:00:00Z","event":"LoadGame","Commander":"CmdrCache","FID":"F701","Ship":"Mandalay"}`,
		`{"timestamp":"2026-06-01T10:00:02Z","event":"Statistics","Exploration":{"Time_Played":7200}}`,
		`{"timestamp":"2026-06-01T11:00:00Z","event":"Shutdown"}`,
		`{"timestamp":"2026-06-02T10:00:00Z","event":"LoadGame","Commander":"CmdrCache","FID":"F701","Ship":"Mandalay"}`,
		`{"timestamp":"2026-06-02T10:20:00Z","event":"FSDJump","StarSystem":"Sol","SystemAddress":1001,"StarPos":[0,0,0],"JumpDist":5.0}`,
	)

	eventBus := projection.NewBus()
	playSessions := projections.NewPlaySessions(databaseConnection, eventBus)
	if !playSessions.Triggers().Journal.Has(journal.EventShutdown) ||
		!playSessions.Triggers().App.Has(events.AppCommanderFilterChanged) ||
		!playSessions.Triggers().App.Has(events.AppPlaySessionBoundsChanged) {
		testingContext.Fatalf("unexpected PlaySessions triggers: %+v", playSessions.Triggers())
	}

	closedSessions, closedErr := playSessions.Sessions("2026-06-01T09:00:00Z", "2026-06-01T12:00:00Z")
	if closedErr != nil || len(closedSessions) != 1 {
		testingContext.Fatalf("initial closed window: len=%d err=%v", len(closedSessions), closedErr)
	}
	openSessions, openErr := playSessions.Sessions("2026-06-02T09:00:00Z", "")
	if openErr != nil || len(openSessions) != 1 || openSessions[0].End.Sub(openSessions[0].Start) != 20*time.Minute {
		testingContext.Fatalf("initial open window: %+v err=%v", openSessions, openErr)
	}
	initialCareer, initialCareerFound, initialCareerErr := playSessions.CareerDurationScoped(replay.ProfileScope{})
	if initialCareerErr != nil || !initialCareerFound || initialCareer <= 0 {
		testingContext.Fatalf("expected populated initial career duration, got %v found=%v err=%v", initialCareer, initialCareerFound, initialCareerErr)
	}

	// Advance ingested_journals.last_timestamp on the active file to 10:35:00Z and remove historical rows in SQL:
	// AppPlaySessionBoundsChanged must preserve the closed historical window (< EarliestTimestamp) while evicting
	// the open window and CareerDurationScoped so both reflect the new 35m tail.
	var activeSourceFile string
	if scanErr := databaseConnection.QueryRow(`SELECT source_file FROM journal_events WHERE timestamp = '2026-06-02T10:00:00Z'`).Scan(&activeSourceFile); scanErr != nil {
		testingContext.Fatal(scanErr)
	}
	if _, execError := databaseConnection.Exec(`DELETE FROM journal_events WHERE timestamp < '2026-06-02T00:00:00Z'`); execError != nil {
		testingContext.Fatal(execError)
	}
	if _, execError := databaseConnection.Exec(`UPDATE ingested_journals SET last_timestamp = '2026-06-02T10:35:00Z' WHERE file_name = ?`, activeSourceFile); execError != nil {
		testingContext.Fatal(execError)
	}
	eventBus.Publish(projection.Triggers{
		App:               events.NewAppSet(events.AppPlaySessionBoundsChanged),
		EarliestTimestamp: "2026-06-02T10:35:00Z",
		LatestTimestamp:   "2026-06-02T10:35:00Z",
	})

	boundsClosed, boundsClosedErr := playSessions.Sessions("2026-06-01T09:00:00Z", "2026-06-01T12:00:00Z")
	if boundsClosedErr != nil || len(boundsClosed) != 1 {
		testingContext.Fatalf("expected closed historical window to remain cached on AppPlaySessionBoundsChanged, got len=%d err=%v", len(boundsClosed), boundsClosedErr)
	}
	boundsOpen, boundsOpenErr := playSessions.Sessions("2026-06-02T09:00:00Z", "")
	if boundsOpenErr != nil || len(boundsOpen) != 1 || boundsOpen[0].End.Sub(boundsOpen[0].Start) != 35*time.Minute {
		testingContext.Fatalf("expected open window to reflect 35m last_timestamp on AppPlaySessionBoundsChanged, got %+v err=%v", boundsOpen, boundsOpenErr)
	}
	boundsCareer, boundsCareerFound, boundsCareerErr := playSessions.CareerDurationScoped(replay.ProfileScope{})
	if boundsCareerErr != nil || !boundsCareerFound || boundsCareer != 35*time.Minute {
		testingContext.Fatalf("expected CareerDurationScoped to evict and reflect 35m active session, got %v found=%v err=%v", boundsCareer, boundsCareerFound, boundsCareerErr)
	}

	// Insert a later live Shutdown (2026-06-02T10:45:00Z) in the active journal file:
	// closed window must still remain cached while open window refreshes to 45m.
	journaltest.InsertParsedLines(
		testingContext,
		databaseConnection,
		`{"timestamp":"2026-06-02T10:45:00Z","event":"Shutdown"}`,
	)
	if _, execError := databaseConnection.Exec(`UPDATE journal_events SET source_file = ? WHERE timestamp = '2026-06-02T10:45:00Z'`, activeSourceFile); execError != nil {
		testingContext.Fatal(execError)
	}
	eventBus.PublishJournalRange(journal.NewEventSet(journal.EventShutdown), "2026-06-02T10:45:00Z", "2026-06-02T10:45:00Z")

	cachedClosed, cachedClosedErr := playSessions.Sessions("2026-06-01T09:00:00Z", "2026-06-01T12:00:00Z")
	if cachedClosedErr != nil || len(cachedClosed) != 1 {
		testingContext.Fatalf("expected closed historical window to stay cached across later live event, got len=%d err=%v", len(cachedClosed), cachedClosedErr)
	}
	refreshedOpen, refreshedOpenErr := playSessions.Sessions("2026-06-02T09:00:00Z", "")
	if refreshedOpenErr != nil || len(refreshedOpen) != 1 || refreshedOpen[0].End.Sub(refreshedOpen[0].Start) != 45*time.Minute {
		testingContext.Fatalf("expected open window to invalidate and refresh to 45m, got %+v err=%v", refreshedOpen, refreshedOpenErr)
	}
	if _, _, warmAfterShutdownErr := playSessions.CareerDurationScoped(replay.ProfileScope{}); warmAfterShutdownErr != nil {
		testingContext.Fatal(warmAfterShutdownErr)
	}

	// Disabling commander and publishing AppCommanderFilterChanged must invalidate both window and career caches.
	if err := settings.SetCommanderEnabled(databaseConnection, "CmdrCache", false); err != nil {
		testingContext.Fatal(err)
	}
	eventBus.PublishApp(events.AppCommanderFilterChanged)

	afterDisable, disableErr := playSessions.Sessions("2026-06-02T09:00:00Z", "")
	if disableErr != nil || len(afterDisable) != 0 {
		testingContext.Fatalf("expected 0 sessions after disabling commander, got %+v err=%v", afterDisable, disableErr)
	}
	careerDur, careerFound, careerErr := playSessions.CareerDurationScoped(replay.ProfileScope{})
	if careerErr != nil || careerFound || careerDur != 0 {
		testingContext.Fatalf("expected empty career duration after disabling commander, got %v found=%v err=%v", careerDur, careerFound, careerErr)
	}
}

func TestPlaySessionsIngestedMetaReuseInvalidationAndConcurrentRaceSafety(testingContext *testing.T) {
	databasePath := filepath.Join(testingContext.TempDir(), "play_sessions_meta.db")
	databaseConnection, openError := db.Open(databasePath)
	if openError != nil {
		testingContext.Fatalf("open file-backed sqlite db: %v", openError)
	}
	testingContext.Cleanup(func() {
		_ = databaseConnection.Close()
	})

	journaltest.IngestFiles(testingContext, databaseConnection, map[string][]string{
		"Journal.2026-07-01T100000.01.log": {
			`{"timestamp":"2026-07-01T10:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-07-01T10:00:00Z","event":"LoadGame","Commander":"CmdrMeta","FID":"F801","Ship":"Mandalay","Odyssey":true}`,
			`{"timestamp":"2026-07-01T10:20:00Z","event":"Continued","Part":2}`,
		},
		"Journal.2026-07-01T100000.02.log": {
			`{"timestamp":"2026-07-01T10:20:01Z","event":"Fileheader","part":2,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-07-01T10:40:00Z","event":"FSDJump","StarSystem":"Sol","SystemAddress":1001,"StarPos":[0,0,0],"JumpDist":10.0}`,
		},
		"Journal.2026-07-03T140000.01.log": {
			`{"timestamp":"2026-07-03T14:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-07-03T14:00:00Z","event":"LoadGame","Commander":"CmdrMeta","FID":"F801","Ship":"Mandalay","Odyssey":true}`,
			`{"timestamp":"2026-07-03T15:00:00Z","event":"Shutdown"}`,
		},
	})
	// Include an untracked synthetic source file so concurrent queries mutate their cloned fileMetaByName maps.
	journaltest.InsertParsedLines(
		testingContext,
		databaseConnection,
		`{"timestamp":"2026-07-02T09:00:00Z","event":"LoadGame","Commander":"CmdrMeta","FID":"F801","Ship":"Mandalay"}`,
		`{"timestamp":"2026-07-02T09:30:00Z","event":"FSDJump","StarSystem":"Colonia","SystemAddress":2002,"StarPos":[10,0,0],"JumpDist":20.0}`,
	)

	eventBus := projection.NewBus()
	playSessions := projections.NewPlaySessions(databaseConnection, eventBus)

	// Warm ingestedMeta via the July 3 leg window alone, leaving July 1 uncached in windows.
	july3Sessions, july3Err := playSessions.SessionsScoped("2026-07-03T13:30:00Z", "2026-07-03T15:30:00Z", replay.ProfileScope{})
	if july3Err != nil || len(july3Sessions) != 1 || july3Sessions[0].End.Sub(july3Sessions[0].Start) != time.Hour {
		testingContext.Fatalf("unexpected July 3 sessions: %+v err=%v", july3Sessions, july3Err)
	}

	// Mutate ingested_journals.last_timestamp in SQL without publishing a bus event:
	// an uncached July 1 window query must reuse the already-cached IngestedJournalMeta (40m) rather than rescanning SQL (55m).
	if _, execError := databaseConnection.Exec(
		`UPDATE ingested_journals SET last_timestamp = '2026-07-01T10:55:00Z' WHERE file_name = 'Journal.2026-07-01T100000.02.log'`,
	); execError != nil {
		testingContext.Fatal(execError)
	}
	july1CachedMeta, july1Err := playSessions.SessionsScoped("2026-07-01T09:30:00Z", "2026-07-01T11:30:00Z", replay.ProfileScope{})
	if july1Err != nil || len(july1CachedMeta) != 1 || july1CachedMeta[0].End.Sub(july1CachedMeta[0].Start) != 40*time.Minute {
		testingContext.Fatalf("expected uncached July 1 window to reuse cached ingestedMeta (40m), got %+v err=%v", july1CachedMeta, july1Err)
	}

	// Publishing a journal trigger covering July 1 invalidates both windows and ingestedMeta so reload observes 55m.
	eventBus.PublishJournalRange(journal.NewEventSet(journal.EventFSDJump), "2026-07-01T10:55:00Z", "2026-07-01T10:55:00Z")
	july1Reloaded, reloadErr := playSessions.SessionsScoped("2026-07-01T09:30:00Z", "2026-07-01T11:30:00Z", replay.ProfileScope{})
	if reloadErr != nil || len(july1Reloaded) != 1 || july1Reloaded[0].End.Sub(july1Reloaded[0].Start) != 55*time.Minute {
		testingContext.Fatalf("expected reloaded July 1 window to reflect invalidated ingestedMeta (55m), got %+v err=%v", july1Reloaded, reloadErr)
	}

	// Hammer concurrent uncached window and career queries sharing one cached IngestedJournalMeta under -race.
	eventBus.PublishApp(events.AppCommanderFilterChanged)
	legWindows := [][2]string{
		{"2026-07-01T09:30:00Z", "2026-07-01T11:30:00Z"},
		{"2026-07-01T10:10:00Z", "2026-07-01T10:50:00Z"},
		{"2026-07-02T08:30:00Z", "2026-07-02T10:00:00Z"},
		{"2026-07-03T13:45:00Z", "2026-07-03T15:15:00Z"},
		{"", ""},
	}
	var waitGroup sync.WaitGroup
	for worker := 0; worker < 16; worker++ {
		waitGroup.Add(1)
		go func(workerIndex int) {
			defer waitGroup.Done()
			window := legWindows[workerIndex%len(legWindows)]
			if _, err := playSessions.SessionsScoped(window[0], window[1], replay.ProfileScope{}); err != nil {
				testingContext.Errorf("concurrent SessionsScoped(%v): %v", window, err)
			}
			if _, _, err := playSessions.CareerDurationScoped(replay.ProfileScope{}); err != nil {
				testingContext.Errorf("concurrent CareerDurationScoped: %v", err)
			}
		}(worker)
	}
	waitGroup.Wait()
}

func TestPlaySessionsBusOrderInvalidatesIngestedMetaBeforeDownstreamCaches(testingContext *testing.T) {
	if nilSessions, warm := projections.NewPlaySessions(nil, nil).PeekScoped("", "", replay.ProfileScope{}); warm || nilSessions != nil {
		testingContext.Fatalf("expected nil-db PeekScoped miss, got (%v, %v)", nilSessions, warm)
	}
	if nilSwitches, warm := projections.NewShipHistory(nil, nil).PeekScoped("", "", replay.ProfileScope{}); warm || nilSwitches != nil {
		testingContext.Fatalf("expected nil-db ShipHistory.PeekScoped miss, got (%v, %v)", nilSwitches, warm)
	}

	databasePath := filepath.Join(testingContext.TempDir(), "play_sessions_bus_order.db")
	databaseConnection, openError := db.Open(databasePath)
	if openError != nil {
		testingContext.Fatalf("open file-backed sqlite db: %v", openError)
	}
	testingContext.Cleanup(func() {
		_ = databaseConnection.Close()
	})

	const activeJournalFile = "Journal.2026-08-01T100000.01.log"
	const openWindowStart = "2026-08-01T09:00:00Z"
	journaltest.IngestFiles(testingContext, databaseConnection, map[string][]string{
		activeJournalFile: {
			`{"timestamp":"2026-08-01T10:00:00Z","event":"Fileheader","part":1,"gameversion":"4.0.0.1800","build":"r301234/r0 ","Odyssey":true}`,
			`{"timestamp":"2026-08-01T10:00:00Z","event":"LoadGame","Commander":"CmdrOrder","FID":"F901","Ship":"Mandalay","Odyssey":true}`,
			`{"timestamp":"2026-08-01T10:10:00Z","event":"FSDJump","StarSystem":"Sol","SystemAddress":1001,"StarPos":[0,0,0],"JumpDist":10.0}`,
		},
	})

	eventBus := projection.NewBus()
	playSessions := projections.NewPlaySessions(databaseConnection, eventBus)
	scope := replay.ProfileScope{}
	if _, warmError := playSessions.SessionsScoped(openWindowStart, "", scope); warmError != nil {
		testingContext.Fatal(warmError)
	}
	if _, _, warmCareerErr := playSessions.CareerDurationScoped(scope); warmCareerErr != nil {
		testingContext.Fatal(warmCareerErr)
	}

	for step := 1; step <= 24; step++ {
		expectedDuration := time.Duration(10+step) * time.Minute
		nextTimestamp := time.Date(2026, 8, 1, 10, 10+step, 0, 0, time.UTC).Format(time.RFC3339)
		if _, execError := databaseConnection.Exec(
			`UPDATE ingested_journals SET last_timestamp = ? WHERE file_name = ?`,
			nextTimestamp, activeJournalFile,
		); execError != nil {
			testingContext.Fatal(execError)
		}

		var readersReady, readersDone sync.WaitGroup
		readersReady.Add(2)
		readersDone.Add(2)
		go func() {
			defer readersDone.Done()
			readersReady.Done()
			for spins := 0; ; spins++ {
				if _, stillWarm := playSessions.PeekScoped(openWindowStart, "", scope); !stillWarm {
					reloaded, reloadError := playSessions.SessionsScoped(openWindowStart, "", scope)
					if reloadError != nil || len(reloaded) != 1 || reloaded[0].End.Sub(reloaded[0].Start) != expectedDuration {
						testingContext.Errorf("step %d post-eviction SessionsScoped saw stale ingestedMeta: got %+v err=%v want %v",
							step, reloaded, reloadError, expectedDuration)
					}
					return
				}
				if spins%64 == 63 {
					runtime.Gosched()
				}
			}
		}()
		go func() {
			defer readersDone.Done()
			readersReady.Done()
			for poll := 0; poll < 4; poll++ {
				if _, _, careerError := playSessions.CareerDurationScoped(scope); careerError != nil {
					testingContext.Errorf("step %d concurrent CareerDurationScoped: %v", step, careerError)
				}
			}
		}()

		readersReady.Wait()
		eventBus.Publish(projection.Triggers{
			App:               events.NewAppSet(events.AppPlaySessionBoundsChanged),
			EarliestTimestamp: nextTimestamp,
			LatestTimestamp:   nextTimestamp,
		})
		readersDone.Wait()

		settledSessions, settledErr := playSessions.SessionsScoped(openWindowStart, "", scope)
		if settledErr != nil || len(settledSessions) != 1 || settledSessions[0].End.Sub(settledSessions[0].Start) != expectedDuration {
			testingContext.Fatalf("step %d settled SessionsScoped poisoned: got %+v err=%v want %v",
				step, settledSessions, settledErr, expectedDuration)
		}
		settledCareer, careerFound, settledCareerErr := playSessions.CareerDurationScoped(scope)
		if settledCareerErr != nil || !careerFound || settledCareer != expectedDuration {
			testingContext.Fatalf("step %d settled CareerDurationScoped poisoned: got %v found=%v err=%v want %v",
				step, settledCareer, careerFound, settledCareerErr, expectedDuration)
		}
	}
}
