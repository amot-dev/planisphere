package stats_test

import (
	"database/sql"
	"strconv"
	"strings"
	"testing"

	"planisphere/internal/core/events"
	"planisphere/internal/replay"
	"planisphere/internal/replay/stats"
	"planisphere/internal/sources/journal"
	"planisphere/internal/testutil/journaltest"
)

func TestCareerStatsStrictStatisticsSourceAndStringParsing(testingContext *testing.T) {
	lines := []string{
		`{"timestamp":"2026-01-18T19:05:00Z","event":"LoadGame","Commander":"CmdrTest","FID":"F1","Ship":"mandalay","Odyssey":true}`,
		`{"timestamp":"2026-01-18T19:10:00Z","event":"Location","StarSystem":"Sol","SystemAddress":1001,"StarPos":[0,0,0]}`,
		// Passenger ride aboard another commander's carrier (100 Ly)
		`{"timestamp":"2026-01-18T19:30:00Z","event":"CarrierJump","StarSystem":"Alpha Centauri","SystemAddress":1002,"StarPos":[0,0,100]}`,
	}
	harness := newTimeRangeStatsHarness(testingContext, lines, nil)

	// Without any owned carrier Statistics event, passenger rides stay in CarrierPassengerLy and DistanceLy
	// while Personal Carrier Operations (CarrierJumps, CarrierDistanceLy, TritiumUsed) stay 0 / nil.
	unownedSummary, unownedError := harness.careerStats.Get()
	if unownedError != nil {
		testingContext.Fatalf("CareerStats.Get without Statistics: %v", unownedError)
	}
	if unownedSummary.Metrics.CarrierPassengerLy != 100.0 || unownedSummary.Metrics.DistanceLy != 100.0 {
		testingContext.Fatalf("expected passenger carrier distance 100.0, got %+v", unownedSummary.Metrics)
	}
	if unownedSummary.Metrics.CarrierJumps != 0 || unownedSummary.Metrics.CarrierDistanceLy != 0 || unownedSummary.Metrics.TritiumUsed != nil {
		testingContext.Fatalf("expected 0 / nil owned carrier ops without Statistics, got jumps=%d dist=%.1f trit=%v",
			unownedSummary.Metrics.CarrierJumps, unownedSummary.Metrics.CarrierDistanceLy, unownedSummary.Metrics.TritiumUsed)
	}

	// Legacy string-formatted FLEETCARRIER_DISTANCE_TRAVELLED must parse cleanly after EventStatistics invalidation.
	journaltest.PublishParsedLines(
		testingContext,
		harness.conn,
		harness.bus,
		`{"timestamp":"2026-01-19T10:00:00Z","event":"Statistics","FLEETCARRIER":{"FLEETCARRIER_TOTAL_JUMPS":12,"FLEETCARRIER_DISTANCE_TRAVELLED":"1,234.5 LY"}}`,
	)

	stringStatsSummary, stringStatsError := harness.careerStats.Get()
	if stringStatsError != nil {
		testingContext.Fatalf("CareerStats.Get with string FLEETCARRIER distance: %v", stringStatsError)
	}
	if stringStatsSummary.Metrics.CarrierJumps != 12 || stringStatsSummary.Metrics.CarrierDistanceLy != 1234.5 {
		testingContext.Fatalf("expected CarrierJumps=12 CarrierDistanceLy=1234.5, got jumps=%d dist=%.1f",
			stringStatsSummary.Metrics.CarrierJumps, stringStatsSummary.Metrics.CarrierDistanceLy)
	}

	// Numeric FLEETCARRIER fields overwrite on newer Statistics event.
	journaltest.PublishParsedLines(
		testingContext,
		harness.conn,
		harness.bus,
		`{"timestamp":"2026-01-20T10:00:00Z","event":"Statistics","FLEETCARRIER":{"FLEETCARRIER_TOTAL_JUMPS":25,"FLEETCARRIER_DISTANCE_TRAVELLED":9876.25}}`,
	)

	numericStatsSummary, numericStatsError := harness.careerStats.Get()
	if numericStatsError != nil {
		testingContext.Fatalf("CareerStats.Get with numeric FLEETCARRIER distance: %v", numericStatsError)
	}
	if numericStatsSummary.Metrics.CarrierJumps != 25 || numericStatsSummary.Metrics.CarrierDistanceLy != 9876.25 || numericStatsSummary.Metrics.TritiumUsed != nil {
		testingContext.Fatalf("expected CarrierJumps=25 CarrierDistanceLy=9876.25 TritiumUsed=nil, got jumps=%d dist=%.2f trit=%v",
			numericStatsSummary.Metrics.CarrierJumps, numericStatsSummary.Metrics.CarrierDistanceLy, numericStatsSummary.Metrics.TritiumUsed)
	}
}

func TestCareerStatsIsolatesProfilesAndSupportsDisabledArchive(testingContext *testing.T) {
	harness, archivedScope, _, _ := seedScopedMultiProfileArchive(testingContext)
	careerStats := harness.careerStats

	allCareer, err := careerStats.Get()
	if err != nil {
		testingContext.Fatalf("CareerStats.Get: %v", err)
	}
	if allCareer.Metrics.Jumps != 2 || allCareer.Metrics.DistanceLy != 85.0 || allCareer.Metrics.CarrierJumps != 0 {
		testingContext.Fatalf("expected AllEnabled CareerStats to combine main+alt and exclude archived era, got %+v", allCareer.Metrics)
	}

	archivedCareer, err := careerStats.GetScoped(archivedScope)
	if err != nil {
		testingContext.Fatalf("CareerStats.GetScoped(archived): %v", err)
	}
	if archivedCareer.Metrics.Jumps != 1 || archivedCareer.Metrics.DistanceLy != 40.0 || archivedCareer.Metrics.CarrierJumps != 7 {
		testingContext.Fatalf("expected explicit disabled archived CareerStats to return full era metrics, got %+v", archivedCareer.Metrics)
	}
}

func TestCareerStatsScopedSectionIsolationAndCommanderFilterInvalidation(testingContext *testing.T) {
	harness, _, mainScope, altScope := seedScopedMultiProfileArchive(testingContext)
	careerStats := harness.careerStats

	initialMain, initialError := careerStats.GetScoped(mainScope)
	if initialError != nil {
		testingContext.Fatalf("initial CareerStats.GetScoped(main): %v", initialError)
	}
	if initialMain.Metrics.Jumps != 1 || initialMain.Metrics.DistanceLy != 60.0 || initialMain.Metrics.BodiesScanned != 1 || initialMain.Metrics.OrganicSamples != 0 {
		testingContext.Fatalf("unexpected initial mainScope metrics: %+v", initialMain.Metrics)
	}
	if altCareer, altError := careerStats.GetScoped(altScope); altError != nil || altCareer.Metrics.Jumps != 1 || altCareer.Metrics.OrganicSamples != 1 {
		testingContext.Fatalf("unexpected altScope metrics: %+v err=%v", altCareer.Metrics, altError)
	}

	travelGen := careerStats.Travel().Generation()
	carrierGen := careerStats.CarrierOps().Generation()
	cartoGen := careerStats.Cartographics().Generation()
	exoGen := careerStats.Exobiology().Generation()
	realGen := careerStats.Realization().Generation()

	// Insert new rows across all five career sections for mainScope, then publish only EventFSDJump.
	journaltest.InsertParsedLines(
		testingContext,
		harness.conn,
		`{"timestamp":"2026-02-01T12:00:00Z","event":"LoadGame","Commander":"CmdrMain","FID":"F10","Ship":"Mandalay","Odyssey":true}`,
		`{"timestamp":"2026-02-01T12:05:00Z","event":"FSDJump","StarSystem":"MainHop2","SystemAddress":202,"StarPos":[0,95,0],"JumpDist":35.0}`,
		`{"timestamp":"2026-02-01T12:06:00Z","event":"Statistics","FLEETCARRIER":{"FLEETCARRIER_TOTAL_JUMPS":4,"FLEETCARRIER_DISTANCE_TRAVELLED":2000.0}}`,
		`{"timestamp":"2026-02-01T12:10:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"MainHop2","SystemAddress":202,"BodyID":2,"BodyName":"MainHop2 2","PlanetClass":"Water world","MassEM":1.0,"WasDiscovered":false,"WasMapped":false}`,
		`{"timestamp":"2026-02-01T12:15:00Z","event":"ScanOrganic","ScanType":"Analyse","Genus":"Stratum","Species":"$Codex_Ent_Stratum_07_Name;","Species_Localised":"Stratum Tectonicas","WasLogged":true,"SystemAddress":202,"Body":2}`,
		`{"timestamp":"2026-02-01T12:20:00Z","event":"SellOrganicData","MarketID":123,"BioData":[{"Species":"$Codex_Ent_Stratum_07_Name;","Value":19010800,"Bonus":0}]}`,
	)
	harness.bus.PublishJournal(journal.NewEventSet(journal.EventFSDJump))

	if careerStats.Travel().IsValid() || careerStats.Travel().Generation() != travelGen+1 {
		testingContext.Fatalf("expected EventFSDJump to invalidate CareerTravel (valid=%v gen=%d->%d)",
			careerStats.Travel().IsValid(), travelGen, careerStats.Travel().Generation())
	}
	if !careerStats.CarrierOps().IsValid() || !careerStats.Cartographics().IsValid() || !careerStats.Exobiology().IsValid() || !careerStats.Realization().IsValid() ||
		careerStats.CarrierOps().Generation() != carrierGen || careerStats.Cartographics().Generation() != cartoGen ||
		careerStats.Exobiology().Generation() != exoGen || careerStats.Realization().Generation() != realGen {
		testingContext.Fatalf("expected non-travel sections to remain warm with unchanged generations on EventFSDJump")
	}

	afterJump, jumpError := careerStats.GetScoped(mainScope)
	if jumpError != nil {
		testingContext.Fatalf("CareerStats.GetScoped(main) after FSDJump: %v", jumpError)
	}
	if afterJump.Metrics.Jumps != 2 || afterJump.Metrics.DistanceLy != 95.0 {
		testingContext.Fatalf("expected CareerTravel to reload Jumps=2 DistanceLy=95.0, got %+v", afterJump.Metrics)
	}
	if afterJump.Metrics.CarrierJumps != 0 || afterJump.Metrics.BodiesScanned != 1 || afterJump.Metrics.OrganicSamples != 0 || afterJump.Realization != initialMain.Realization {
		testingContext.Fatalf("expected CarrierOps, Cartographics, Exobiology, and Realization to stay cached without reloading, got metrics=%+v real=%+v",
			afterJump.Metrics, afterJump.Realization)
	}

	// AppCommanderFilterChanged must invalidate all five sections so subsequent GetScoped reloads every domain.
	harness.bus.PublishApp(events.AppCommanderFilterChanged)
	if careerStats.Travel().IsValid() || careerStats.CarrierOps().IsValid() || careerStats.Cartographics().IsValid() ||
		careerStats.Exobiology().IsValid() || careerStats.Realization().IsValid() {
		testingContext.Fatalf("expected AppCommanderFilterChanged to invalidate all five career sections")
	}

	afterFilterChange, filterError := careerStats.GetScoped(mainScope)
	if filterError != nil {
		testingContext.Fatalf("CareerStats.GetScoped(main) after AppCommanderFilterChanged: %v", filterError)
	}
	if afterFilterChange.Metrics.Jumps != 2 || afterFilterChange.Metrics.CarrierJumps != 4 ||
		afterFilterChange.Metrics.BodiesScanned != 2 || afterFilterChange.Metrics.OrganicSamples != 1 ||
		afterFilterChange.Realization.TotalRealized != 19010800 {
		testingContext.Fatalf("expected all five career sections reloaded after AppCommanderFilterChanged, got metrics=%+v real=%+v",
			afterFilterChange.Metrics, afterFilterChange.Realization)
	}
}

func assertCareerCartographicsMatchesColdEngine(
	testingContext *testing.T,
	harness *timeRangeStatsHarness,
	phaseLabel string,
	scopes ...replay.ProfileScope,
) {
	testingContext.Helper()
	cartographicsProj := harness.careerStats.Cartographics()

	allActual, allError := cartographicsProj.Get()
	if allError != nil {
		testingContext.Fatalf("%s: CareerCartographics.Get: %v", phaseLabel, allError)
	}
	allExpected, coldError := stats.NewEngine(harness.conn).ComputeCartographics(stats.Range{}, nil)
	if coldError != nil {
		testingContext.Fatalf("%s: cold ComputeCartographics(AllEnabled): %v", phaseLabel, coldError)
	}
	if allActual != allExpected {
		testingContext.Fatalf("%s: AllEnabled mismatch:\ngot  %+v\nwant %+v", phaseLabel, allActual, allExpected)
	}

	for _, scope := range scopes {
		scopedActual, scopedError := cartographicsProj.GetScoped(scope)
		if scopedError != nil {
			testingContext.Fatalf("%s: CareerCartographics.GetScoped(%s): %v", phaseLabel, scope.CacheKeySuffix(), scopedError)
		}
		scopedEngine := stats.NewEngine(harness.conn)
		scopedEngine.Scope = scope
		scopedExpected, scopedColdError := scopedEngine.ComputeCartographics(stats.Range{}, nil)
		if scopedColdError != nil {
			testingContext.Fatalf("%s: cold ComputeCartographics(%s): %v", phaseLabel, scope.CacheKeySuffix(), scopedColdError)
		}
		if scopedActual != scopedExpected {
			testingContext.Fatalf("%s: scope %s mismatch:\ngot  %+v\nwant %+v",
				phaseLabel, scope.CacheKeySuffix(), scopedActual, scopedExpected)
		}
	}
	if !cartographicsProj.IsValid() {
		testingContext.Fatalf("%s: expected CareerCartographics to be valid after query", phaseLabel)
	}
}

func TestCareerCartographicsIncrementalWatermarkLiveAppendAndFallbacks(testingContext *testing.T) {
	harness, archivedScope, mainScope, altScope := seedScopedMultiProfileArchive(testingContext)
	cartographicsProj := harness.careerStats.Cartographics()
	if cartographicsProj.Name() != "CareerCartographics" {
		testingContext.Fatalf("expected projection name CareerCartographics, got %q", cartographicsProj.Name())
	}

	assertCareerCartographicsMatchesColdEngine(testingContext, harness, "initial cold build", mainScope, altScope, archivedScope)
	initialGeneration := cartographicsProj.Generation()

	// Preceding FSDJump rows stay silent on the bus for CareerCartographics, then get picked up on the next Scan.
	journaltest.PublishParsedLines(
		testingContext,
		harness.conn,
		harness.bus,
		`{"timestamp":"2026-02-01T12:00:00Z","event":"LoadGame","Commander":"CmdrMain","FID":"F10","Ship":"Mandalay","Odyssey":true}`,
		`{"timestamp":"2026-02-01T12:02:00Z","event":"FSDJump","StarSystem":"PopulatedSys","SystemAddress":210,"Population":5000000,"StarPos":[10,60,0],"JumpDist":10.0}`,
	)
	if !cartographicsProj.IsValid() || cartographicsProj.Generation() != initialGeneration {
		testingContext.Fatalf("expected LoadGame and FSDJump to preserve warm CareerCartographics")
	}

	journaltest.PublishParsedLines(
		testingContext,
		harness.conn,
		harness.bus,
		`{"timestamp":"2026-02-01T12:03:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"PopulatedSys","SystemAddress":210,"BodyID":1,"BodyName":"PopulatedSys 1","PlanetClass":"Water world","MassEM":1.0,"WasDiscovered":false,"WasMapped":false}`,
		`{"timestamp":"2026-02-01T12:10:00Z","event":"FSDJump","StarSystem":"DeepWilds","SystemAddress":220,"Population":0,"StarPos":[20,60,0],"JumpDist":10.0}`,
		`{"timestamp":"2026-02-01T12:12:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"DeepWilds","SystemAddress":220,"BodyID":2,"BodyName":"DeepWilds 2","PlanetClass":"Earthlike body","MassEM":1.1,"WasDiscovered":false,"WasMapped":false}`,
	)
	if cartographicsProj.IsValid() || cartographicsProj.Generation() != initialGeneration+1 {
		testingContext.Fatalf("expected EventScan to mark CareerCartographics invalid and increment generation")
	}
	assertCareerCartographicsMatchesColdEngine(testingContext, harness, "monotonic FSDJump and Scan", mainScope, altScope, archivedScope)

	// Map DeepWilds 2 in a separate later batch so parent Scan resolves via SQLite lookup rather than retained ScanEvent heap state.
	journaltest.PublishParsedLines(
		testingContext,
		harness.conn,
		harness.bus,
		`{"timestamp":"2026-02-01T12:18:00Z","event":"SAAScanComplete","BodyName":"DeepWilds 2","SystemAddress":220,"BodyID":2,"ProbesUsed":4,"EfficiencyTarget":6}`,
	)
	assertCareerCartographicsMatchesColdEngine(testingContext, harness, "cross-batch SAAScanComplete", mainScope, altScope, archivedScope)

	// Re-scanning and re-mapping the already-credited body across another batch must deduplicate valuation and mapping counts.
	beforeRescanMain, _ := cartographicsProj.GetScoped(mainScope)
	journaltest.PublishParsedLines(
		testingContext,
		harness.conn,
		harness.bus,
		`{"timestamp":"2026-02-01T12:20:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"DeepWilds","SystemAddress":220,"BodyID":2,"BodyName":"DeepWilds 2","PlanetClass":"Earthlike body","MassEM":1.1,"WasDiscovered":false,"WasMapped":false}`,
		`{"timestamp":"2026-02-01T12:21:00Z","event":"SAAScanComplete","BodyName":"DeepWilds 2","SystemAddress":220,"BodyID":2,"ProbesUsed":4,"EfficiencyTarget":6}`,
	)
	assertCareerCartographicsMatchesColdEngine(testingContext, harness, "duplicate scan and mapping deduplication", mainScope, altScope, archivedScope)
	afterRescanMain, _ := cartographicsProj.GetScoped(mainScope)
	if afterRescanMain.BodiesScanned != beforeRescanMain.BodiesScanned+1 ||
		afterRescanMain.ScanValueTotal != beforeRescanMain.ScanValueTotal ||
		afterRescanMain.FirstDiscoveries != beforeRescanMain.FirstDiscoveries ||
		afterRescanMain.BodiesMapped != beforeRescanMain.BodiesMapped {
		testingContext.Fatalf("expected duplicate scan and mapping to preserve value and mapped totals, before=%+v after=%+v",
			beforeRescanMain, afterRescanMain)
	}

	// Toggle Odyssey off via LoadGame for CmdrMain and append an interleaved CmdrAlt scan and mapping.
	journaltest.PublishParsedLines(
		testingContext,
		harness.conn,
		harness.bus,
		`{"timestamp":"2026-02-01T13:00:00Z","event":"LoadGame","Commander":"CmdrMain","FID":"F10","Ship":"Mandalay","Odyssey":false}`,
		`{"timestamp":"2026-02-01T13:05:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"DeepWilds","SystemAddress":220,"BodyID":3,"BodyName":"DeepWilds 3","PlanetClass":"Water world","MassEM":1.2,"TerraformState":"Terraformable","WasDiscovered":false,"WasMapped":false}`,
		`{"timestamp":"2026-02-01T13:08:00Z","event":"SAAScanComplete","BodyName":"DeepWilds 3","SystemAddress":220,"BodyID":3,"ProbesUsed":5,"EfficiencyTarget":6}`,
		`{"timestamp":"2026-02-01T13:10:00Z","event":"LoadGame","Commander":"CmdrAlt","FID":"F20","Ship":"Explorer_NX","Odyssey":true}`,
		`{"timestamp":"2026-02-01T13:12:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"AltHop","SystemAddress":301,"BodyID":4,"BodyName":"AltHop 4","PlanetClass":"Ammonia world","MassEM":0.9,"WasDiscovered":false,"WasMapped":false}`,
	)
	assertCareerCartographicsMatchesColdEngine(testingContext, harness, "LoadGame Horizons toggle and multi-profile tail", mainScope, altScope, archivedScope)

	// Out-of-order historical backfill (timestamp < lastTimestamp) must fall back to full cold rebuild cleanly.
	journaltest.PublishParsedLines(
		testingContext,
		harness.conn,
		harness.bus,
		`{"timestamp":"2026-01-10T09:00:00Z","event":"LoadGame","Commander":"CmdrMain","FID":"F10","Ship":"Mandalay","Odyssey":true}`,
		`{"timestamp":"2026-01-10T09:05:00Z","event":"FSDJump","StarSystem":"BackfillSys","SystemAddress":190,"Population":0,"StarPos":[-20,0,0],"JumpDist":20.0}`,
		`{"timestamp":"2026-01-10T09:10:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"BackfillSys","SystemAddress":190,"BodyID":1,"BodyName":"BackfillSys 1","PlanetClass":"High metal content body","MassEM":0.8,"TerraformState":"Terraformable","WasDiscovered":false,"WasMapped":false}`,
		`{"timestamp":"2026-01-10T09:15:00Z","event":"SAAScanComplete","BodyName":"BackfillSys 1","SystemAddress":190,"BodyID":1,"ProbesUsed":4,"EfficiencyTarget":6}`,
	)
	assertCareerCartographicsMatchesColdEngine(testingContext, harness, "out-of-order historical backfill", mainScope, altScope, archivedScope)

	// AppCommanderFilterChanged and explicit Invalidate must drop retained state and rebuild accurately.
	if _, execError := harness.conn.Exec(`UPDATE commander_profiles SET enabled = 0 WHERE id = ?`, altScope.ProfileIDs[0]); execError != nil {
		testingContext.Fatalf("disable alt profile: %v", execError)
	}
	preFilterGeneration := cartographicsProj.Generation()
	harness.bus.PublishApp(events.AppCommanderFilterChanged)
	if cartographicsProj.IsValid() || cartographicsProj.Generation() != preFilterGeneration+1 {
		testingContext.Fatalf("expected AppCommanderFilterChanged to reset CareerCartographics validity and increment generation")
	}
	assertCareerCartographicsMatchesColdEngine(testingContext, harness, "after AppCommanderFilterChanged disable alt", mainScope, altScope, archivedScope)

	if _, execError := harness.conn.Exec(`UPDATE commander_profiles SET enabled = 1 WHERE id = ?`, altScope.ProfileIDs[0]); execError != nil {
		testingContext.Fatalf("re-enable alt profile: %v", execError)
	}
	preInvalidateGeneration := cartographicsProj.Generation()
	cartographicsProj.Invalidate()
	if cartographicsProj.IsValid() || cartographicsProj.Generation() != preInvalidateGeneration+1 {
		testingContext.Fatalf("expected explicit Invalidate to clear validity and increment generation")
	}
	assertCareerCartographicsMatchesColdEngine(testingContext, harness, "after explicit Invalidate re-enable alt", mainScope, altScope, archivedScope)
}

type cartographicsQuerySpy struct {
	*sql.DB
	fullScanQueries int
	tailQueries     int
}

func (spy *cartographicsQuerySpy) Query(query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "FROM journal_events WHERE") {
		if strings.Contains(query, "WHERE id > ?") {
			spy.tailQueries++
		} else if strings.Contains(query, "timestamp > ? AND timestamp <= ?") {
			spy.fullScanQueries++
		}
	}
	return spy.DB.Query(query, args...)
}

func TestCareerCartographicsUnresolvedProfileHealingAndNamelessOrphanIncremental(testingContext *testing.T) {
	harness, _, mainScope, _ := seedScopedMultiProfileArchive(testingContext)
	mainProfileID := mainScope.ProfileIDs[0]
	cartographicsProj := harness.careerStats.Cartographics()

	// Simulate a cold mid-ScanDir build while a newly ingested CmdrMain row still has profile_id = 0.
	journaltest.InsertParsedLines(
		testingContext,
		harness.conn,
		`{"timestamp":"2026-02-01T14:00:00Z","event":"LoadGame","Commander":"CmdrMain","FID":"F10","Ship":"Mandalay","Odyssey":true}`,
		`{"timestamp":"2026-02-01T14:05:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"MidScanCold","SystemAddress":250,"BodyID":1,"BodyName":"MidScanCold 1","PlanetClass":"Water world","MassEM":1.0,"WasDiscovered":false,"WasMapped":false}`,
	)
	if _, execError := harness.conn.Exec(`UPDATE journal_events SET profile_id = 0 WHERE system_address = 250`); execError != nil {
		testingContext.Fatalf("set mid-ScanDir cold profile_id=0: %v", execError)
	}
	coldMidScan, coldError := cartographicsProj.GetScoped(mainScope)
	if coldError != nil || coldMidScan.BodiesScanned != 1 {
		testingContext.Fatalf("expected 1 resolved body during mid-ScanDir cold build, got %+v err=%v", coldMidScan, coldError)
	}

	// ResolveCommanders stamps profile_id > 0 in place; a journal-only EventScan invalidation must heal explicit scope.
	if _, execError := harness.conn.Exec(`UPDATE journal_events SET profile_id = ? WHERE system_address = 250`, mainProfileID); execError != nil {
		testingContext.Fatalf("stamp resolved profile_id after cold build: %v", execError)
	}
	harness.bus.PublishJournal(journal.NewEventSet(journal.EventScan))
	healedFromCold, healColdError := cartographicsProj.GetScoped(mainScope)
	if healColdError != nil || healedFromCold.BodiesScanned != 2 {
		testingContext.Fatalf("expected cold mid-ScanDir explicit scope to heal to BodiesScanned=2, got %+v err=%v", healedFromCold, healColdError)
	}
	assertCareerCartographicsMatchesColdEngine(testingContext, harness, "healed cold mid-ScanDir explicit scope", mainScope)

	// Simulate an incremental mid-ScanDir Advance on an already-warm explicit scope before profile_id > 0 is stamped.
	journaltest.InsertParsedLines(
		testingContext,
		harness.conn,
		`{"timestamp":"2026-02-01T14:15:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"MidScanAdvance","SystemAddress":251,"BodyID":2,"BodyName":"MidScanAdvance 2","PlanetClass":"Earthlike body","MassEM":1.0,"WasDiscovered":false,"WasMapped":false}`,
	)
	if _, execError := harness.conn.Exec(`UPDATE journal_events SET profile_id = 0 WHERE system_address = 251`); execError != nil {
		testingContext.Fatalf("set mid-ScanDir advance profile_id=0: %v", execError)
	}
	harness.bus.PublishJournal(journal.NewEventSet(journal.EventScan))
	advanceMidScan, advanceMidError := cartographicsProj.GetScoped(mainScope)
	if advanceMidError != nil || advanceMidScan.BodiesScanned != 2 {
		testingContext.Fatalf("expected 2 resolved bodies during mid-ScanDir advance, got %+v err=%v", advanceMidScan, advanceMidError)
	}

	if _, execError := harness.conn.Exec(`UPDATE journal_events SET profile_id = ? WHERE system_address = 251`, mainProfileID); execError != nil {
		testingContext.Fatalf("stamp resolved profile_id after advance: %v", execError)
	}
	harness.bus.PublishJournal(journal.NewEventSet(journal.EventScan))
	healedFromAdvance, healAdvanceError := cartographicsProj.GetScoped(mainScope)
	if healAdvanceError != nil || healedFromAdvance.BodiesScanned != 3 {
		testingContext.Fatalf("expected incremental mid-ScanDir explicit scope to heal to BodiesScanned=3, got %+v err=%v", healedFromAdvance, healAdvanceError)
	}
	assertCareerCartographicsMatchesColdEngine(testingContext, harness, "healed incremental mid-ScanDir explicit scope", mainScope)

	// Simulate an incremental mid-ScanDir FID-only Scan row (profile_id = 0, commander = "", fid = "F10").
	journaltest.InsertParsedLines(
		testingContext,
		harness.conn,
		`{"timestamp":"2026-02-01T14:25:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"MidScanFIDOnly","SystemAddress":253,"BodyID":5,"BodyName":"MidScanFIDOnly 5","PlanetClass":"Water world","MassEM":1.0,"WasDiscovered":false,"WasMapped":false}`,
	)
	if _, execError := harness.conn.Exec(`UPDATE journal_events SET profile_id = 0, commander = '' WHERE system_address = 253`); execError != nil {
		testingContext.Fatalf("set mid-ScanDir FID-only profile_id=0 and empty commander: %v", execError)
	}
	harness.bus.PublishJournal(journal.NewEventSet(journal.EventScan))
	fidOnlyMidScan, fidMidError := cartographicsProj.GetScoped(mainScope)
	if fidMidError != nil || fidOnlyMidScan.BodiesScanned != 3 {
		testingContext.Fatalf("expected 3 resolved bodies during mid-ScanDir FID-only advance, got %+v err=%v", fidOnlyMidScan, fidMidError)
	}
	if _, execError := harness.conn.Exec(`UPDATE journal_events SET profile_id = ? WHERE system_address = 253`, mainProfileID); execError != nil {
		testingContext.Fatalf("stamp resolved profile_id on FID-only row: %v", execError)
	}
	harness.bus.PublishJournal(journal.NewEventSet(journal.EventScan))
	healedFIDOnly, healFIDError := cartographicsProj.GetScoped(mainScope)
	if healFIDError != nil || healedFIDOnly.BodiesScanned != 4 {
		testingContext.Fatalf("expected incremental mid-ScanDir FID-only explicit scope to heal to BodiesScanned=4, got %+v err=%v", healedFIDOnly, healFIDError)
	}
	assertCareerCartographicsMatchesColdEngine(testingContext, harness, "healed incremental mid-ScanDir FID-only explicit scope", mainScope)

	// Nameless orphan rows (profile_id = 0, empty commander, empty or whitespace fid) must stay incremental on WHERE id > ? tail queries.
	insertNamelessOrphanScan := func(uid, timestamp, rawFID string, systemAddress int64) {
		rawScan := `{"timestamp":"` + timestamp + `","event":"Scan","ScanType":"AutoScan","StarSystem":"OrphanSys","SystemAddress":` + strconv.FormatInt(systemAddress, 10) + `,"BodyID":1,"BodyName":"OrphanSys A","StarType":"K","StellarMass":0.7,"WasDiscovered":true,"WasMapped":false}`
		_, execError := harness.conn.Exec(
			`INSERT INTO journal_events (event_uid, timestamp, event, system_name, system_address, body_id, body_name, commander, fid, universe, profile_id, source_file, raw_json, ingested_at) VALUES (?, ?, 'Scan', 'OrphanSys', ?, 1, 'OrphanSys A', '', ?, 'live', 0, 'orphan.log', ?, ?)`,
			uid, timestamp, systemAddress, rawFID, rawScan, timestamp,
		)
		if execError != nil {
			testingContext.Fatalf("insert nameless orphan scan %s: %v", uid, execError)
		}
	}
	insertNamelessOrphanScan("nameless-orphan-history", "2025-01-01T00:00:00Z", "   ", 909)

	querySpy := &cartographicsQuerySpy{DB: harness.conn}
	incrementalState, buildError := stats.BuildCareerCartographicsState(querySpy, replay.ProfileScope{}, true)
	if buildError != nil {
		testingContext.Fatalf("BuildCareerCartographicsState with nameless orphan: %v", buildError)
	}
	if querySpy.fullScanQueries != 1 || querySpy.tailQueries != 0 {
		testingContext.Fatalf("expected 1 cold scan and 0 tail queries on initial build, got full=%d tail=%d",
			querySpy.fullScanQueries, querySpy.tailQueries)
	}

	journaltest.InsertParsedLines(
		testingContext,
		harness.conn,
		`{"timestamp":"2026-02-02T10:00:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"TailSys","SystemAddress":252,"BodyID":3,"BodyName":"TailSys 3","PlanetClass":"Ammonia world","MassEM":0.9,"WasDiscovered":false,"WasMapped":false}`,
	)
	insertNamelessOrphanScan("nameless-orphan-tail", "2026-02-02T10:05:00Z", "", 910)
	incrementalState, buildError = incrementalState.Advance(querySpy)
	if buildError != nil {
		testingContext.Fatalf("first Advance with nameless orphan: %v", buildError)
	}
	if querySpy.fullScanQueries != 1 || querySpy.tailQueries != 1 {
		testingContext.Fatalf("expected incremental tail query without full-archive fallback after historical nameless row, got full=%d tail=%d",
			querySpy.fullScanQueries, querySpy.tailQueries)
	}

	journaltest.InsertParsedLines(
		testingContext,
		harness.conn,
		`{"timestamp":"2026-02-02T10:10:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"TailSys","SystemAddress":252,"BodyID":4,"BodyName":"TailSys 4","PlanetClass":"Water world","MassEM":1.1,"WasDiscovered":false,"WasMapped":false}`,
	)
	incrementalState, buildError = incrementalState.Advance(querySpy)
	if buildError != nil {
		testingContext.Fatalf("second Advance after tail nameless orphan: %v", buildError)
	}
	if querySpy.fullScanQueries != 1 || querySpy.tailQueries != 2 {
		testingContext.Fatalf("expected second Advance to stay incremental after tail nameless row, got full=%d tail=%d",
			querySpy.fullScanQueries, querySpy.tailQueries)
	}

	coldAllExpected, coldAllError := stats.NewEngine(harness.conn).ComputeCartographics(stats.Range{}, nil)
	if coldAllError != nil {
		testingContext.Fatalf("cold ComputeCartographics with nameless orphans: %v", coldAllError)
	}
	if incrementalState.Metrics() != coldAllExpected {
		testingContext.Fatalf("nameless orphan incremental metrics mismatch:\ngot  %+v\nwant %+v", incrementalState.Metrics(), coldAllExpected)
	}
}
