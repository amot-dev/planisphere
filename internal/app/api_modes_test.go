package app

import (
	"slices"
	"strings"
	"testing"

	stats "planisphere/internal/replay/stats"
)

func TestAppModesCRUDUsageDomainsAndUndo(testingContext *testing.T) {
	testApp := setupTestApp(testingContext)

	modesState, stateError := testApp.GetModesState()
	if stateError != nil || len(modesState.Modes) < 3 || modesState.DefaultModeID <= 0 {
		testingContext.Fatalf("GetModesState() = %+v, err=%v", modesState, stateError)
	}

	eventsRecorder := captureAppEvents(testingContext, testApp)

	createdMode, createError := testApp.CreateMode("Deep Survey", "High value targets", "#12AB34")
	if createError != nil || createdMode.ID <= 0 || createdMode.Name != "Deep Survey" {
		testingContext.Fatalf("CreateMode() = %+v, err=%v", createdMode, createError)
	}
	createChanges := eventsRecorder.TakeDataChanges()
	if len(createChanges) != 1 || !slices.Contains(createChanges[0].Domains, "modes") || !slices.Contains(createChanges[0].Domains, "plan") {
		testingContext.Fatalf("expected CreateMode to emit modes and plan domains, got %+v", createChanges)
	}

	if updateError := testApp.UpdateMode(createdMode.ID, "Deep Survey V2", "Updated targets", "#34CD56"); updateError != nil {
		testingContext.Fatalf("UpdateMode: %v", updateError)
	}
	updateChanges := eventsRecorder.TakeDataChanges()
	if len(updateChanges) != 1 || !slices.Contains(updateChanges[0].Domains, "modes") || !slices.Contains(updateChanges[0].Domains, "plan") || slices.Contains(updateChanges[0].Domains, "stats") {
		testingContext.Fatalf("expected UpdateMode to emit modes and plan without stats, got %+v", updateChanges)
	}

	initialUsage, emptyUsageError := testApp.GetModeUsage(createdMode.ID)
	if emptyUsageError != nil || initialUsage == nil || len(initialUsage) != 0 {
		testingContext.Fatalf("expected empty non-nil GetModeUsage slice, got %+v err=%v", initialUsage, emptyUsageError)
	}

	expeditionList, listError := testApp.ListExpeditions()
	if listError != nil || len(expeditionList) == 0 {
		testingContext.Fatalf("ListExpeditions: %+v err=%v", expeditionList, listError)
	}
	targetExpeditionID := expeditionList[0].ID

	if setModeError := testApp.SetExpeditionFlightMode(targetExpeditionID, createdMode.ID); setModeError != nil {
		testingContext.Fatalf("SetExpeditionFlightMode: %v", setModeError)
	}
	flightModeChanges := eventsRecorder.TakeDataChanges()
	if len(flightModeChanges) != 1 || !slices.Contains(flightModeChanges[0].Domains, "stats") || !slices.Contains(flightModeChanges[0].Domains, "plan") {
		testingContext.Fatalf("expected SetExpeditionFlightMode to emit stats and plan, got %+v", flightModeChanges)
	}

	activeUsage, usageError := testApp.GetModeUsage(createdMode.ID)
	if usageError != nil || len(activeUsage) != 1 || activeUsage[0].ExpeditionID != targetExpeditionID || !activeUsage[0].IsActiveMode {
		testingContext.Fatalf("unexpected GetModeUsage for active mode: %+v err=%v", activeUsage, usageError)
	}

	if deleteError := testApp.DeleteMode(createdMode.ID); deleteError != nil {
		testingContext.Fatalf("DeleteMode(custom): %v", deleteError)
	}
	deleteChanges := eventsRecorder.TakeDataChanges()
	if len(deleteChanges) != 1 || !slices.Contains(deleteChanges[0].Domains, "modes") ||
		!slices.Contains(deleteChanges[0].Domains, "plan") || !slices.Contains(deleteChanges[0].Domains, "stats") {
		testingContext.Fatalf("expected DeleteMode to emit modes, plan, and stats domains, got %+v", deleteChanges)
	}

	postDeleteUsage, postUsageErr := testApp.GetModeUsage(createdMode.ID)
	if postUsageErr != nil || len(postDeleteUsage) != 0 {
		testingContext.Fatalf("expected 0 usages after DeleteMode, got %+v err=%v", postDeleteUsage, postUsageErr)
	}
	if plan := mustGetPlan(testingContext, testApp, targetExpeditionID); plan.Expedition.ActiveModeID != modesState.DefaultModeID {
		testingContext.Fatalf("expected expedition active mode reassigned to %d, got %d", modesState.DefaultModeID, plan.Expedition.ActiveModeID)
	}

	// Delete down to a single mode, confirm last-mode deletion fails silently without DataChanged, then restore defaults.
	survivingModeID := modesState.Modes[0].ID
	for _, seededMode := range modesState.Modes[1:] {
		if deleteSeededErr := testApp.DeleteMode(seededMode.ID); deleteSeededErr != nil {
			testingContext.Fatalf("DeleteMode(%q): %v", seededMode.Name, deleteSeededErr)
		}
	}
	_ = eventsRecorder.TakeDataChanges()

	lastDeleteErr := testApp.DeleteMode(survivingModeID)
	if lastDeleteErr == nil || !strings.Contains(lastDeleteErr.Error(), "at least one flight mode must remain") {
		testingContext.Fatalf("expected last-mode deletion rejection, got %v", lastDeleteErr)
	}
	if rejectedChanges := eventsRecorder.TakeDataChanges(); len(rejectedChanges) != 0 {
		testingContext.Fatalf("expected failed DeleteMode not to emit DataChanged, got %+v", rejectedChanges)
	}

	startExpeditionAtOrigin(testingContext, testApp, targetExpeditionID, "Sol")
	insertTestJournalEvent(testingContext, testApp, "2026-01-01T00:05:00Z", "FSDJump", "restore-mode-jump",
		`{"timestamp":"2026-01-01T00:05:00Z","event":"FSDJump","StarSystem":"Transit","SystemAddress":1002,"StarPos":[1,1,1],"JumpDist":10.0}`)
	if _, clearModeError := testApp.db.Exec(`UPDATE expeditions SET active_mode_id = 0 WHERE id = ?`, targetExpeditionID); clearModeError != nil {
		testingContext.Fatalf("clear expedition active_mode_id: %v", clearModeError)
	}
	testApp.backgroundWg.Wait()
	_ = eventsRecorder.TakeDataChanges()

	modeFilterFor := func(modeID int64) stats.Filter {
		return stats.Filter{Enabled: true, Modes: []stats.ModeSelection{{ModeID: modeID, Travel: true, Discovery: true}}}
	}
	if preRestoreStats, preRestoreError := testApp.GetSidebarStats(targetExpeditionID, modeFilterFor(survivingModeID), false); preRestoreError != nil || preRestoreStats.Live.Jumps != 1 {
		testingContext.Fatalf("expected 1 jump under surviving fallback mode before restore, got %+v err=%v", preRestoreStats.Live, preRestoreError)
	}

	if restoreError := testApp.RestoreDefaultModes(); restoreError != nil {
		testingContext.Fatalf("RestoreDefaultModes: %v", restoreError)
	}
	restoreChanges := eventsRecorder.TakeDataChanges()
	if len(restoreChanges) != 1 || !slices.Contains(restoreChanges[0].Domains, "modes") ||
		!slices.Contains(restoreChanges[0].Domains, "plan") || !slices.Contains(restoreChanges[0].Domains, "stats") {
		testingContext.Fatalf("expected RestoreDefaultModes to emit modes, plan, and stats domains, got %+v", restoreChanges)
	}
	restoredState, restoredStateErr := testApp.GetModesState()
	if restoredStateErr != nil || len(restoredState.Modes) != 4 || restoredState.DefaultModeID == survivingModeID {
		testingContext.Fatalf("expected 4 modes and restored Travel default after RestoreDefaultModes, got %+v err=%v", restoredState, restoredStateErr)
	}
	if postSurvivingStats, postSurvivingError := testApp.GetSidebarStats(targetExpeditionID, modeFilterFor(survivingModeID), false); postSurvivingError != nil || postSurvivingStats.Live.Jumps != 0 {
		testingContext.Fatalf("expected 0 jumps under surviving mode after Travel fallback restore, got %+v err=%v", postSurvivingStats.Live, postSurvivingError)
	}
	if postTravelStats, postTravelError := testApp.GetSidebarStats(targetExpeditionID, modeFilterFor(restoredState.DefaultModeID), false); postTravelError != nil || postTravelStats.Live.Jumps != 1 {
		testingContext.Fatalf("expected 1 jump under restored Travel fallback mode, got %+v err=%v", postTravelStats.Live, postTravelError)
	}
}
