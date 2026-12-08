package stats_test

import (
	"database/sql"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"planisphere/internal/core/db"
	"planisphere/internal/core/events"
	"planisphere/internal/replay/stats"
	"planisphere/internal/sources/journal"
	"planisphere/internal/testutil/expeditiontest"
	"planisphere/internal/testutil/journaltest"
)

func seedMultiLegBatchParityLines() []string {
	return []string{
		// Pre-window history: inhabited system scan, departure to uninhabited staging system, and Odyssey enabled.
		`{"timestamp":"2026-03-10T08:00:00Z","event":"LoadGame","Commander":"CmdrBatch","FID":"FB9","Ship":"mandalay","Odyssey":true}`,
		`{"timestamp":"2026-03-10T08:10:00Z","event":"Location","StarSystem":"InhabitedBase","SystemAddress":9001,"StarPos":[0,0,0],"Population":12000000}`,
		`{"timestamp":"2026-03-10T08:15:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"InhabitedBase","SystemAddress":9001,"BodyID":2,"BodyName":"InhabitedBase 2","PlanetClass":"Earthlike body","MassEM":1.0,"WasDiscovered":false,"WasMapped":false}`,
		`{"timestamp":"2026-03-10T08:30:00Z","event":"FSDJump","StarSystem":"StagingOutpost","SystemAddress":9002,"StarPos":[0,0,50],"JumpDist":50.0,"Population":0}`,
		`{"timestamp":"2026-03-10T08:40:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"StagingOutpost","SystemAddress":9002,"BodyID":1,"BodyName":"StagingOutpost 1","PlanetClass":"Water world","MassEM":1.2,"WasDiscovered":false,"WasMapped":false}`,

		// Leg 1 (09:00..10:00]: leading CarrierJump seeded from 08:30 StarPos, pre-window parent-scan DSS mappings
		// in both inhabited and uninhabited systems, FSD jump with jet-cone boost, Taxi jump, and Multicrew jump.
		`{"timestamp":"2026-03-10T09:05:00Z","event":"CarrierJump","StarSystem":"CarrierDropA","SystemAddress":9003,"StarPos":[0,0,550],"Population":0}`,
		`{"timestamp":"2026-03-10T09:10:00Z","event":"SAAScanComplete","BodyName":"InhabitedBase 2","BodyID":2,"SystemAddress":9001,"ProbesUsed":5,"EfficiencyTarget":6}`,
		`{"timestamp":"2026-03-10T09:15:00Z","event":"SAAScanComplete","BodyName":"StagingOutpost 1","BodyID":1,"SystemAddress":9002,"ProbesUsed":4,"EfficiencyTarget":6}`,
		`{"timestamp":"2026-03-10T09:25:00Z","event":"FSDJump","StarSystem":"JetHopSys","SystemAddress":9004,"StarPos":[0,100,550],"JumpDist":100.0,"BoostUsed":4,"Population":0}`,
		`{"timestamp":"2026-03-10T09:35:00Z","event":"FSDJump","StarSystem":"TaxiRelay","SystemAddress":9005,"StarPos":[0,120,550],"JumpDist":20.0,"Taxi":true,"Population":50000}`,
		`{"timestamp":"2026-03-10T09:45:00Z","event":"FSDJump","StarSystem":"MulticrewGhost","SystemAddress":9999,"StarPos":[8000,0,0],"JumpDist":50.0,"Multicrew":true,"Population":0}`,

		// Leg 2 (10:00..11:00]: CarrierJump seeded from Leg 1 Taxi StarPos, crash-recovered hyperspace jump,
		// and LoadGame switch to Odyssey=false before planet scan and mapping.
		`{"timestamp":"2026-03-10T10:05:00Z","event":"CarrierJump","StarSystem":"CarrierDropB","SystemAddress":9006,"StarPos":[0,320,550],"Population":0}`,
		`{"timestamp":"2026-03-10T10:15:00Z","event":"JetConeBoost","BoostValue":4.0}`,
		`{"timestamp":"2026-03-10T10:15:20Z","event":"StartJump","JumpType":"Hyperspace","StarSystem":"RecoveredSys","SystemAddress":9007}`,
		`{"timestamp":"2026-03-10T10:17:00Z","event":"LoadGame","Commander":"CmdrBatch","FID":"FB9","Ship":"mandalay","Odyssey":false}`,
		`{"timestamp":"2026-03-10T10:17:10Z","event":"Location","StarSystem":"RecoveredSys","SystemAddress":9007,"StarPos":[0,400,550],"Docked":false,"Population":0}`,
		`{"timestamp":"2026-03-10T10:25:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"RecoveredSys","SystemAddress":9007,"BodyID":3,"BodyName":"RecoveredSys 3","PlanetClass":"High metal content body","TerraformState":"Terraformable","MassEM":0.8,"WasDiscovered":false,"WasMapped":false}`,
		`{"timestamp":"2026-03-10T10:30:00Z","event":"SAAScanComplete","BodyName":"RecoveredSys 3","BodyID":3,"SystemAddress":9007,"ProbesUsed":4,"EfficiencyTarget":6}`,

		// Leg 3 (11:00..12:00]: LoadGame switch back to Odyssey=true, uninhabited exobiology system with
		// pre-footfall and post-footfall bodies, plus duplicate scan to verify per-window deduplication.
		`{"timestamp":"2026-03-10T11:05:00Z","event":"LoadGame","Commander":"CmdrBatch","FID":"FB9","Ship":"mandalay","Odyssey":true}`,
		`{"timestamp":"2026-03-10T11:10:00Z","event":"FSDJump","StarSystem":"BioFrontier","SystemAddress":9008,"StarPos":[30,400,550],"JumpDist":30.0,"Population":0}`,
		`{"timestamp":"2026-03-10T11:15:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"BioFrontier","SystemAddress":9008,"BodyID":1,"BodyName":"BioFrontier 1","PlanetClass":"Rocky body","MassEM":0.2,"WasDiscovered":true,"WasMapped":true,"WasFootfalled":true}`,
		`{"timestamp":"2026-03-10T11:16:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"BioFrontier","SystemAddress":9008,"BodyID":1,"BodyName":"BioFrontier 1","PlanetClass":"Rocky body","MassEM":0.2,"WasDiscovered":true,"WasMapped":true,"WasFootfalled":true}`,
		`{"timestamp":"2026-03-10T11:20:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"BioFrontier","SystemAddress":9008,"BodyID":2,"BodyName":"BioFrontier 2","PlanetClass":"Earthlike body","MassEM":1.0,"WasDiscovered":false,"WasMapped":false}`,
		`{"timestamp":"2026-03-10T11:25:00Z","event":"ScanOrganic","ScanType":"Analyse","Genus":"Stratum","Species":"$Codex_Ent_Stratum_07_Name;","Species_Localised":"Stratum Tectonicas","WasLogged":false,"SystemAddress":9008,"Body":1}`,
		`{"timestamp":"2026-03-10T11:35:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"BioFrontier","SystemAddress":9008,"BodyID":4,"BodyName":"BioFrontier 4","PlanetClass":"Rocky body","MassEM":0.15,"WasDiscovered":false,"WasMapped":false,"WasFootfalled":false}`,
		`{"timestamp":"2026-03-10T11:45:00Z","event":"ScanOrganic","ScanType":"Analyse","Genus":"Bacterial","Species":"$Codex_Ent_Bacterial_01_Name;","Species_Localised":"Bacterium Aurasus","WasLogged":false,"SystemAddress":9008,"Body":4}`,

		// Leg 4 (12:00..13:00]: in-batch cross-leg parent-scan DSS mapping of BioFrontier 2 without an arrival in Leg 4,
		// re-scan of BioFrontier 1 in a fresh window, and retroactive Vista Genomics and Universal Cartographics sales.
		`{"timestamp":"2026-03-10T12:10:00Z","event":"SAAScanComplete","BodyName":"BioFrontier 2","BodyID":2,"SystemAddress":9008,"ProbesUsed":5,"EfficiencyTarget":6}`,
		`{"timestamp":"2026-03-10T12:15:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"BioFrontier","SystemAddress":9008,"BodyID":1,"BodyName":"BioFrontier 1","PlanetClass":"Rocky body","MassEM":0.2,"WasDiscovered":true,"WasMapped":true,"WasFootfalled":true}`,
		`{"timestamp":"2026-03-10T12:30:00Z","event":"SellOrganicData","MarketID":501,"BioData":[{"Genus":"Stratum","Species":"$Codex_Ent_Stratum_07_Name;","Species_Localised":"Stratum Tectonicas","Value":19010800,"Bonus":76043200}]}`,
		`{"timestamp":"2026-03-10T12:40:00Z","event":"MultiSellExplorationData","Discovered":[{"SystemName":"RecoveredSys","NumBodies":1}],"BaseValue":500000,"Bonus":250000,"TotalEarnings":750000}`,

		// Leg 5 (13:00..""]: open-ended active leg with synthesis-boosted jump.
		`{"timestamp":"2026-03-10T13:15:00Z","event":"FSDJump","StarSystem":"OpenTailSys","SystemAddress":9009,"StarPos":[75,400,550],"JumpDist":45.0,"BoostUsed":3,"Population":0}`,
	}
}

func assertComputeBatchParity(
	testingContext *testing.T,
	label string,
	batchHarness *timeRangeStatsHarness,
	singleHarness *timeRangeStatsHarness,
	ranges []stats.Range,
	filter *stats.Filter,
) []stats.TelemetrySummary {
	testingContext.Helper()
	batchResults, batchError := batchHarness.timeRangeStats.ComputeBatch(ranges, filter)
	if batchError != nil {
		testingContext.Fatalf("%s ComputeBatch failed: %v", label, batchError)
	}
	if len(batchResults) != len(ranges) {
		testingContext.Fatalf("%s length mismatch: got %d, want %d", label, len(batchResults), len(ranges))
	}
	for index, timeRange := range ranges {
		singleResult, singleError := singleHarness.timeRangeStats.Compute(timeRange, filter)
		if singleError != nil {
			testingContext.Fatalf("%s Compute[%d] (%+v) failed: %v", label, index, timeRange, singleError)
		}
		if !reflect.DeepEqual(batchResults[index], singleResult) {
			testingContext.Fatalf("%s mismatch at range[%d] (%+v):\nbatch:  %+v\nsingle: %+v",
				label, index, timeRange, batchResults[index], singleResult)
		}
	}
	return batchResults
}

func TestTimeRangeStatsComputeBatchMatchesSingleComputeAcrossDomainsAndOrdering(testingContext *testing.T) {
	lines := seedMultiLegBatchParityLines()
	var batchLoaderCalls atomic.Int32
	var explorationModeID, tourismModeID, fallbackModeID int64

	modeLookupForTimestamp := func(timestamp string) int64 {
		switch {
		case timestamp >= "2026-03-10T09:00:00Z" && timestamp < "2026-03-10T11:30:00Z":
			return explorationModeID
		case timestamp >= "2026-03-10T11:30:00Z" && timestamp < "2026-03-10T13:00:00Z":
			return tourismModeID
		default:
			return fallbackModeID
		}
	}
	batchHarness := newTimeRangeStatsHarness(testingContext, lines, func(_ db.Queryer, _ int64) (stats.ModeLookup, error) {
		batchLoaderCalls.Add(1)
		return modeLookupForTimestamp, nil
	})
	defaultModes := expeditiontest.LookupDefaultModes(testingContext, batchHarness.conn)
	explorationModeID = defaultModes.Exploration
	tourismModeID = defaultModes.Tourism
	fallbackModeID = defaultModes.Fallback

	singleHarness := wireTimeRangeStatsHarness(batchHarness.conn, func(_ db.Queryer, _ int64) (stats.ModeLookup, error) {
		return modeLookupForTimestamp, nil
	})

	if emptyResults, emptyError := batchHarness.timeRangeStats.ComputeBatch(nil, nil); emptyError != nil || len(emptyResults) != 0 {
		testingContext.Fatalf("expected empty ComputeBatch slice, got %+v err=%v", emptyResults, emptyError)
	}

	leg1 := stats.Range{After: "2026-03-10T09:00:00Z", Until: "2026-03-10T10:00:00Z"}
	leg2 := stats.Range{After: "2026-03-10T10:00:00Z", Until: "2026-03-10T11:00:00Z"}
	leg3 := stats.Range{After: "2026-03-10T11:00:00Z", Until: "2026-03-10T12:00:00Z"}
	leg4 := stats.Range{After: "2026-03-10T12:00:00Z", Until: "2026-03-10T13:00:00Z"}
	leg5Open := stats.Range{After: "2026-03-10T13:00:00Z", Until: ""}
	originBounded := stats.Range{After: "", Until: "2026-03-10T09:00:00Z"}
	emptyGap := stats.Range{After: "2026-03-10T14:00:00Z", Until: "2026-03-10T15:00:00Z"}
	spanningOverlap := stats.Range{After: "2026-03-10T09:20:00Z", Until: "2026-03-10T12:20:00Z"}

	assertComputeBatchParity(testingContext, "single-element delegation", batchHarness, singleHarness, []stats.Range{leg1}, nil)

	orderedSummaries := assertComputeBatchParity(
		testingContext,
		"ordered multi-leg unfiltered",
		wireTimeRangeStatsHarness(batchHarness.conn, nil),
		singleHarness,
		[]stats.Range{leg1, leg2, leg3, leg4, leg5Open},
		nil,
	)
	if orderedSummaries[0].Metrics.CarrierPassengerLy != 500 ||
		orderedSummaries[1].Metrics.CarrierPassengerLy != 200 ||
		orderedSummaries[1].Metrics.Jumps != 1 ||
		orderedSummaries[2].Metrics.OrganicSamples != 2 ||
		orderedSummaries[2].Metrics.FirstLogged != 2 ||
		orderedSummaries[3].Metrics.BodiesMapped != 1 ||
		orderedSummaries[4].Metrics.PremiumBoosts != 1 {
		testingContext.Fatalf("unexpected domain metrics in ordered batch summaries: %+v", orderedSummaries)
	}

	mixedRanges := []stats.Range{leg4, originBounded, emptyGap, spanningOverlap, leg2, leg1, leg4, leg5Open}
	assertComputeBatchParity(
		testingContext,
		"unordered overlapping origin and duplicate ranges",
		wireTimeRangeStatsHarness(batchHarness.conn, nil),
		singleHarness,
		mixedRanges,
		nil,
	)

	modeFilter := &stats.Filter{
		Enabled:      true,
		ExpeditionID: 7,
		Modes: []stats.ModeSelection{
			{ModeID: explorationModeID, Travel: true, Discovery: false},
			{ModeID: tourismModeID, Travel: false, Discovery: true},
			{ModeID: fallbackModeID, Travel: true, Discovery: true},
		},
	}
	batchLoaderCalls.Store(0)
	assertComputeBatchParity(testingContext, "cold mode-filtered batch", batchHarness, singleHarness, mixedRanges, modeFilter)
	if batchLoaderCalls.Load() != 1 {
		testingContext.Fatalf("expected cold filtered ComputeBatch to invoke modeLoader once, got %d", batchLoaderCalls.Load())
	}

	assertComputeBatchParity(testingContext, "warm mode-filtered batch", batchHarness, singleHarness, mixedRanges, modeFilter)
	if batchLoaderCalls.Load() != 1 {
		testingContext.Fatalf("expected warm filtered ComputeBatch to invoke modeLoader zero additional times, got %d", batchLoaderCalls.Load())
	}

	scopedHarness, archivedScope, mainScope, altScope := seedScopedMultiProfileArchive(testingContext)
	scopedSingle := wireTimeRangeStatsHarness(scopedHarness.conn, nil)
	scopedRanges := []stats.Range{
		{After: "2026-02-01T10:00:00Z", Until: "2026-02-01T11:00:00Z"},
		{After: "2026-02-01T11:00:00Z", Until: "2026-02-01T12:00:00Z"},
	}
	for _, scope := range []stats.Filter{{Scope: archivedScope}, {Scope: mainScope}, {Scope: altScope}} {
		scopeFilter := scope
		assertComputeBatchParity(testingContext, "profile-scoped batch", scopedHarness, scopedSingle, scopedRanges, &scopeFilter)
	}
}

func TestTimeRangeStatsComputeBatchPartialWarmCacheSkipsSQLAndGuardsGeneration(testingContext *testing.T) {
	lines := []string{
		`{"timestamp":"2026-04-10T09:00:00Z","event":"LoadGame","Commander":"CmdrCache","FID":"FC1","Ship":"mandalay","Odyssey":true}`,
		`{"timestamp":"2026-04-10T09:15:00Z","event":"FSDJump","StarSystem":"LegOneSys","SystemAddress":4101,"StarPos":[20,0,0],"JumpDist":20.0}`,
		`{"timestamp":"2026-04-10T10:15:00Z","event":"FSDJump","StarSystem":"LegTwoSys","SystemAddress":4102,"StarPos":[55,0,0],"JumpDist":35.0}`,
		`{"timestamp":"2026-04-10T11:15:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"LegThreeSys","SystemAddress":4103,"BodyID":1,"BodyName":"LegThreeSys 1","PlanetClass":"Water world","MassEM":1.0,"WasDiscovered":false,"WasMapped":false}`,
		`{"timestamp":"2026-04-10T12:15:00Z","event":"FSDJump","StarSystem":"LegFourOpen","SystemAddress":4104,"StarPos":[95,0,0],"JumpDist":40.0}`,
	}
	var loaderCalls atomic.Int32
	var fallbackModeID int64
	harness := newTimeRangeStatsHarness(testingContext, lines, func(_ db.Queryer, _ int64) (stats.ModeLookup, error) {
		loaderCalls.Add(1)
		return func(_ string) int64 { return fallbackModeID }, nil
	})
	fallbackModeID = harness.fallbackModeID
	modeFilter := &stats.Filter{
		Enabled:      true,
		ExpeditionID: 3,
		Modes:        []stats.ModeSelection{{ModeID: fallbackModeID, Travel: true, Discovery: true}},
	}

	leg1 := stats.Range{After: "2026-04-10T09:00:00Z", Until: "2026-04-10T10:00:00Z"}
	leg2 := stats.Range{After: "2026-04-10T10:00:00Z", Until: "2026-04-10T11:00:00Z"}
	leg3 := stats.Range{After: "2026-04-10T11:00:00Z", Until: "2026-04-10T12:00:00Z"}
	leg4Open := stats.Range{After: "2026-04-10T12:00:00Z", Until: ""}
	allLegs := []stats.Range{leg1, leg2, leg3, leg4Open}

	// Pre-warm leg1 and leg3 individually.
	if _, err := harness.timeRangeStats.Compute(leg1, modeFilter); err != nil {
		testingContext.Fatalf("warm leg1: %v", err)
	}
	if _, err := harness.timeRangeStats.Compute(leg3, modeFilter); err != nil {
		testingContext.Fatalf("warm leg3: %v", err)
	}
	if harness.timeRangeStats.CachedCount() != 2 {
		testingContext.Fatalf("expected 2 cached legs before partial batch, got %d", harness.timeRangeStats.CachedCount())
	}

	// Insert an unannounced jump inside leg1 without publishing invalidation: partial ComputeBatch
	// must serve leg1 and leg3 from KeyedCache while computing missing leg2 and leg4Open in one pass.
	journaltest.InsertParsedLines(
		testingContext,
		harness.conn,
		`{"timestamp":"2026-04-10T09:30:00Z","event":"FSDJump","StarSystem":"UnannouncedSys","SystemAddress":4199,"StarPos":[25,0,0],"JumpDist":15.0}`,
	)
	loaderCalls.Store(0)
	partialBatch, partialErr := harness.timeRangeStats.ComputeBatch(allLegs, modeFilter)
	if partialErr != nil {
		testingContext.Fatalf("partial warm ComputeBatch: %v", partialErr)
	}
	if loaderCalls.Load() != 1 {
		testingContext.Fatalf("expected partial warm ComputeBatch to call modeLoader once for missing subset, got %d", loaderCalls.Load())
	}
	if partialBatch[0].Metrics.Jumps != 1 || partialBatch[1].Metrics.Jumps != 1 ||
		partialBatch[2].Metrics.BodiesScanned != 1 || partialBatch[3].Metrics.Jumps != 1 {
		testingContext.Fatalf("expected leg1 served from warm cache (Jumps=1) alongside loaded missing legs, got %+v", partialBatch)
	}
	if harness.timeRangeStats.CachedCount() != 4 {
		testingContext.Fatalf("expected all 4 legs cached after partial batch, got %d", harness.timeRangeStats.CachedCount())
	}

	// Selective forward live FSDJump after leg3 evicts only open leg4Open on Travel while keeping leg1..leg3 warm.
	journaltest.InsertParsedLines(
		testingContext,
		harness.conn,
		`{"timestamp":"2026-04-10T12:45:00Z","event":"FSDJump","StarSystem":"LiveTailHop","SystemAddress":4105,"StarPos":[120,0,0],"JumpDist":25.0}`,
	)
	harness.bus.PublishJournalSince(journal.NewEventSet(journal.EventFSDJump), "2026-04-10T12:45:00Z")
	if harness.timeRangeStats.Travel().CachedCount() != 3 || harness.timeRangeStats.Cartographics().CachedCount() != 4 {
		testingContext.Fatalf("expected selective eviction on Travel only (3 vs 4), got travel=%d carto=%d",
			harness.timeRangeStats.Travel().CachedCount(), harness.timeRangeStats.Cartographics().CachedCount())
	}
	refreshedBatch, refreshErr := harness.timeRangeStats.ComputeBatch(allLegs, modeFilter)
	if refreshErr != nil || refreshedBatch[0].Metrics.Jumps != 1 || refreshedBatch[3].Metrics.Jumps != 2 {
		testingContext.Fatalf("expected closed leg1 warm (Jumps=1) and active leg4Open refreshed (Jumps=2), got %+v err=%v",
			refreshedBatch, refreshErr)
	}

	// Verify generation invalidation during in-flight ComputeBatch prevents stale cache writeback.
	var triggerOnce atomic.Bool
	var racingHarness *timeRangeStatsHarness
	racingHarness = wireTimeRangeStatsHarness(harness.conn, func(_ db.Queryer, _ int64) (stats.ModeLookup, error) {
		if triggerOnce.CompareAndSwap(false, true) {
			racingHarness.bus.PublishApp(events.AppExpeditionModesChanged)
		}
		return func(_ string) int64 { return fallbackModeID }, nil
	})
	if _, raceErr := racingHarness.timeRangeStats.ComputeBatch([]stats.Range{leg1, leg2}, modeFilter); raceErr != nil {
		testingContext.Fatalf("in-flight invalidated ComputeBatch: %v", raceErr)
	}
	if racingHarness.timeRangeStats.Travel().CachedCount() != 0 {
		testingContext.Fatalf("expected generation-invalidated Travel GetManyOrLoad not to populate stale entries, got count=%d",
			racingHarness.timeRangeStats.Travel().CachedCount())
	}

	// Once fully warm, dropping journal_events proves ComputeBatch executes zero SQL queries on cache hit.
	if _, warmErr := harness.timeRangeStats.ComputeBatch(allLegs, modeFilter); warmErr != nil {
		testingContext.Fatalf("ensure allLegs warm: %v", warmErr)
	}
	if _, dropErr := harness.conn.Exec(`DROP TABLE journal_events`); dropErr != nil {
		testingContext.Fatalf("drop journal_events: %v", dropErr)
	}
	if warmResults, warmHitErr := harness.timeRangeStats.ComputeBatch(allLegs, modeFilter); warmHitErr != nil || len(warmResults) != 4 {
		testingContext.Fatalf("expected warm ComputeBatch to execute zero SQL after DROP TABLE journal_events, got len=%d err=%v",
			len(warmResults), warmHitErr)
	}
}

type lookupScanCountingQueryer struct {
	*sql.DB
	lookupScanCalls atomic.Int32
}

func (queryer *lookupScanCountingQueryer) QueryRow(query string, args ...any) *sql.Row {
	if strings.Contains(query, "+event = 'Scan'") && strings.Contains(query, "LIMIT 1") {
		queryer.lookupScanCalls.Add(1)
	}
	return queryer.DB.QueryRow(query, args...)
}

func TestTimeRangeStatsComputeBatchMappingBeforeScanOrderingParity(testingContext *testing.T) {
	lines := []string{
		`{"timestamp":"2026-05-10T08:00:00Z","event":"LoadGame","Commander":"CmdrOrder","FID":"FO1","Ship":"mandalay","Odyssey":true}`,
		// Pre-window parent scan for body 10 mapped before a later re-scan in windowC, plus same-second pair in origin window.
		`{"timestamp":"2026-05-10T08:30:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"PriorAndFutureSys","SystemAddress":7701,"BodyID":10,"BodyName":"PriorAndFutureSys 10","PlanetClass":"Earthlike body","MassEM":1.0,"WasDiscovered":false,"WasMapped":false}`,
		`{"timestamp":"2026-05-10T08:45:00Z","event":"SAAScanComplete","BodyName":"OriginSameSec 20","BodyID":20,"SystemAddress":7702,"ProbesUsed":4,"EfficiencyTarget":6}`,
		`{"timestamp":"2026-05-10T08:45:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"OriginSameSec","SystemAddress":7702,"BodyID":20,"BodyName":"OriginSameSec 20","PlanetClass":"Water world","MassEM":1.0,"WasDiscovered":false,"WasMapped":false}`,

		// Window A (09:00..10:00]: Frontier same-second SAAScanComplete followed by Detailed Scan, plus unmapped scans.
		`{"timestamp":"2026-05-10T09:10:00Z","event":"Scan","ScanType":"AutoScan","StarSystem":"SameSecSys","SystemAddress":7703,"BodyID":1,"BodyName":"SameSecSys A","StarType":"G","StellarMass":1.0,"WasDiscovered":false,"WasMapped":false}`,
		`{"timestamp":"2026-05-10T09:20:00Z","event":"SAAScanComplete","BodyName":"SameSecSys 30","BodyID":30,"SystemAddress":7703,"ProbesUsed":4,"EfficiencyTarget":6}`,
		`{"timestamp":"2026-05-10T09:20:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"SameSecSys","SystemAddress":7703,"BodyID":30,"BodyName":"SameSecSys 30","PlanetClass":"Earthlike body","MassEM":1.0,"WasDiscovered":false,"WasMapped":false}`,

		// Window B (10:00..11:00]: strictly later Scan after SAAScanComplete with no prior scan, plus orphan mapping with no scan anywhere.
		`{"timestamp":"2026-05-10T10:15:00Z","event":"SAAScanComplete","BodyName":"FutureOnlySys 40","BodyID":40,"SystemAddress":7704,"ProbesUsed":4,"EfficiencyTarget":6}`,
		`{"timestamp":"2026-05-10T10:25:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"FutureOnlySys","SystemAddress":7704,"BodyID":40,"BodyName":"FutureOnlySys 40","PlanetClass":"Earthlike body","MassEM":1.0,"WasDiscovered":false,"WasMapped":false}`,
		`{"timestamp":"2026-05-10T10:40:00Z","event":"SAAScanComplete","BodyName":"OrphanMapSys 50","BodyID":50,"SystemAddress":7705,"ProbesUsed":5,"EfficiencyTarget":6}`,

		// Window C (11:00..12:00]: SAAScanComplete before strictly later re-scan on body 10 that has a pre-window 08:30 parent scan.
		`{"timestamp":"2026-05-10T11:10:00Z","event":"SAAScanComplete","BodyName":"PriorAndFutureSys 10","BodyID":10,"SystemAddress":7701,"ProbesUsed":4,"EfficiencyTarget":6}`,
		`{"timestamp":"2026-05-10T11:20:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"PriorAndFutureSys","SystemAddress":7701,"BodyID":10,"BodyName":"PriorAndFutureSys 10","PlanetClass":"Earthlike body","MassEM":1.0,"WasDiscovered":true,"WasMapped":true}`,
	}
	batchHarness := newTimeRangeStatsHarness(testingContext, lines, nil)
	singleHarness := wireTimeRangeStatsHarness(batchHarness.conn, nil)

	originWindow := stats.Range{After: "", Until: "2026-05-10T09:00:00Z"}
	windowA := stats.Range{After: "2026-05-10T09:00:00Z", Until: "2026-05-10T10:00:00Z"}
	windowB := stats.Range{After: "2026-05-10T10:00:00Z", Until: "2026-05-10T11:00:00Z"}
	windowC := stats.Range{After: "2026-05-10T11:00:00Z", Until: "2026-05-10T12:00:00Z"}
	spanningWindow := stats.Range{After: "2026-05-10T09:00:00Z", Until: "2026-05-10T12:00:00Z"}

	boundedResults := assertComputeBatchParity(
		testingContext,
		"bounded mapping-before-scan windows",
		batchHarness,
		singleHarness,
		[]stats.Range{windowA, windowB, windowC},
		nil,
	)
	if boundedResults[0].Metrics.FirstMapped != 1 ||
		boundedResults[1].Metrics.FirstMapped != 0 ||
		boundedResults[1].Metrics.BodiesMapped != 2 ||
		boundedResults[2].Metrics.FirstMapped != 1 {
		testingContext.Fatalf("unexpected FirstMapped/BodiesMapped across ordering windows: %+v", boundedResults)
	}

	assertComputeBatchParity(
		testingContext,
		"unordered origin and spanning mapping-before-scan windows",
		wireTimeRangeStatsHarness(batchHarness.conn, nil),
		singleHarness,
		[]stats.Range{windowC, originWindow, spanningWindow, windowA, windowB},
		nil,
	)

	countingDB := &lookupScanCountingQueryer{DB: batchHarness.conn}
	batchEngine := stats.NewEngine(countingDB)
	if _, err := batchEngine.ComputeCartographicsBatch([]stats.Range{windowA, windowB, windowC, spanningWindow}, nil); err != nil {
		testingContext.Fatalf("ComputeCartographicsBatch on countingQueryer: %v", err)
	}
	if gotLookups := countingDB.lookupScanCalls.Load(); gotLookups != 0 {
		testingContext.Fatalf("expected ComputeCartographicsBatch to execute 0 per-body lookupScan queries, got %d", gotLookups)
	}
}

func TestTimeRangeStatsComputeBatchColonizedSystemExobiologyParity(testingContext *testing.T) {
	lines := []string{
		`{"timestamp":"2026-06-10T08:00:00Z","event":"LoadGame","Commander":"CmdrColony","FID":"FC9","Ship":"mandalay","Odyssey":true}`,
		// Earlier leg (09:00..10:00]: unpopulated system arrival and unsold ScanOrganic Analyse eligible for 5x FirstLogged bonus.
		`{"timestamp":"2026-06-10T09:10:00Z","event":"FSDJump","StarSystem":"TrailblazerClaim","SystemAddress":8801,"StarPos":[10,20,30],"JumpDist":37.4,"Population":0}`,
		`{"timestamp":"2026-06-10T09:15:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"TrailblazerClaim","SystemAddress":8801,"BodyID":1,"BodyName":"TrailblazerClaim 1","PlanetClass":"Rocky body","MassEM":0.2,"WasDiscovered":false,"WasMapped":false,"WasFootfalled":false}`,
		`{"timestamp":"2026-06-10T09:25:00Z","event":"ScanOrganic","ScanType":"Analyse","Genus":"Stratum","Species":"$Codex_Ent_Stratum_07_Name;","Species_Localised":"Stratum Tectonicas","WasLogged":false,"SystemAddress":8801,"Body":1}`,
		// Later bounded leg (10:00..11:00]: revisit same SystemAddress after Trailblazers colonization (Population > 0).
		`{"timestamp":"2026-06-10T10:10:00Z","event":"FSDJump","StarSystem":"TrailblazerClaim","SystemAddress":8801,"StarPos":[10,20,30],"JumpDist":12.0,"Population":45000}`,
		`{"timestamp":"2026-06-10T10:15:00Z","event":"Scan","ScanType":"Detailed","StarSystem":"TrailblazerClaim","SystemAddress":8801,"BodyID":2,"BodyName":"TrailblazerClaim 2","PlanetClass":"Rocky body","MassEM":0.25,"WasDiscovered":false,"WasMapped":false,"WasFootfalled":false}`,
		`{"timestamp":"2026-06-10T10:25:00Z","event":"ScanOrganic","ScanType":"Analyse","Genus":"Stratum","Species":"$Codex_Ent_Stratum_07_Name;","Species_Localised":"Stratum Tectonicas","WasLogged":false,"SystemAddress":8801,"Body":2}`,
		// Open tail leg (11:00..""]: additional sample in colonized system without a new arrival in the open leg.
		`{"timestamp":"2026-06-10T11:15:00Z","event":"ScanOrganic","ScanType":"Analyse","Genus":"Bacterial","Species":"$Codex_Ent_Bacterial_01_Name;","Species_Localised":"Bacterium Aurasus","WasLogged":false,"SystemAddress":8801,"Body":1}`,
	}
	batchHarness := newTimeRangeStatsHarness(testingContext, lines, nil)
	singleHarness := wireTimeRangeStatsHarness(batchHarness.conn, nil)

	preColonizationLeg := stats.Range{After: "2026-06-10T09:00:00Z", Until: "2026-06-10T10:00:00Z"}
	colonizedLeg := stats.Range{After: "2026-06-10T10:00:00Z", Until: "2026-06-10T11:00:00Z"}
	openPostColonizationLeg := stats.Range{After: "2026-06-10T11:00:00Z", Until: ""}

	batchResults := assertComputeBatchParity(
		testingContext,
		"colonized system exobiology parity",
		batchHarness,
		singleHarness,
		[]stats.Range{preColonizationLeg, colonizedLeg, openPostColonizationLeg},
		nil,
	)
	earlyMetrics := batchResults[0].Metrics
	if earlyMetrics.OrganicSamples != 1 || earlyMetrics.FirstLogged != 1 ||
		earlyMetrics.OrganicValueBase <= 0 || earlyMetrics.OrganicValueBonus != 4*earlyMetrics.OrganicValueBase ||
		earlyMetrics.OrganicValueTotal != 5*earlyMetrics.OrganicValueBase {
		testingContext.Fatalf("expected pre-colonization leg to retain 5x FirstLogged bonus, got %+v", earlyMetrics)
	}
	for legIndex := 1; legIndex <= 2; legIndex++ {
		laterMetrics := batchResults[legIndex].Metrics
		if laterMetrics.OrganicSamples != 1 || laterMetrics.FirstLogged != 0 ||
			laterMetrics.OrganicValueBase <= 0 || laterMetrics.OrganicValueBonus != 0 ||
			laterMetrics.OrganicValueTotal != laterMetrics.OrganicValueBase {
			testingContext.Fatalf("expected colonized leg[%d] to omit FirstLogged bonus, got %+v", legIndex, laterMetrics)
		}
	}
	warmEarlyResult, warmErr := batchHarness.timeRangeStats.Compute(preColonizationLeg, nil)
	if warmErr != nil || !reflect.DeepEqual(warmEarlyResult, batchResults[0]) {
		testingContext.Fatalf("expected warm single-window KeyedCache entry to match pre-colonization 5x summary, got %+v err=%v", warmEarlyResult, warmErr)
	}
}
