import { useEffect, useRef, useState } from 'react'
import {
  CreateMode,
  DeleteMode,
  GetModeUsage,
  RestoreDefaultModes,
  UpdateMode,
} from '../../api/backend'
import { app, modes } from '../../api/models'
import { ModalShell } from '../../components/ui/ModalShell'
import { SettingsCard } from '../../components/ui/SettingsCard'
import { ED_AMBER_HEX } from '../../domain/theme'

const BUILTIN_MODE_NAMES = new Set(['exploration', 'tourism', 'travel', 'operations'])

function resolveFallbackModeName(modesList: modes.Mode[], excludeModeId: number): string {
  const remainingModes = modesList.filter((modeItem) => modeItem.id !== excludeModeId)
  const travelMode = remainingModes.find((modeItem) => modeItem.name.toLowerCase() === 'travel')
  if (travelMode) {
    return travelMode.name
  }
  const orderedRemaining = [...remainingModes].sort((firstMode, secondMode) => {
    if (firstMode.isDefault !== secondMode.isDefault) {
      return firstMode.isDefault ? -1 : 1
    }
    if (firstMode.sortOrder !== secondMode.sortOrder) {
      return firstMode.sortOrder - secondMode.sortOrder
    }
    return firstMode.id - secondMode.id
  })
  return orderedRemaining[0]?.name ?? 'the remaining mode'
}

/**
 * FlightModesSectionProps defines the current flight modes state and callbacks
 * for creating, recoloring, deleting, and restoring default flight modes.
 */
export interface FlightModesSectionProps {
  modesState: app.ModesState | null
  onSetError: (errorMessage: string) => void
  onBusyChange?: (busy: boolean) => void
}

interface PendingModeDeletion {
  mode: modes.Mode
  usage: modes.ExpeditionUsage[]
}

/**
 * FlightModesSection renders the list of configured flight modes with color
 * pickers, a form to create custom flight modes, a usage-aware confirmation
 * dialog before deleting any flight mode (built-in or custom) while at least
 * one mode remains, and a confirmation dialog for restoring built-in defaults
 * (Restore Defaults).
 */
export function FlightModesSection({
  modesState,
  onSetError,
  onBusyChange,
}: FlightModesSectionProps) {
  const [newModeName, setNewModeName] = useState('')
  const [newModeDescription, setNewModeDescription] = useState('')
  const [newModeColor, setNewModeColor] = useState(ED_AMBER_HEX)
  const [colorDraftsById, setColorDraftsById] = useState<Record<number, string>>({})
  const [pendingDelete, setPendingDelete] = useState<PendingModeDeletion | null>(null)
  const [loadingDeleteUsageId, setLoadingDeleteUsageId] = useState<number | null>(null)
  const [deleting, setDeleting] = useState(false)
  const [confirmingRestore, setConfirmingRestore] = useState(false)
  const [restoringDefaults, setRestoringDefaults] = useState(false)
  const mountedRef = useRef(true)
  const pendingColorUpdatesRef = useRef<
    Record<number, { timer: ReturnType<typeof setTimeout>; commit: () => void }>
  >({})

  const modesList = modesState?.modes ?? []
  const canDeleteModes = modesList.length > 1
  const isSectionBusy = loadingDeleteUsageId !== null || deleting || restoringDefaults
  useEffect(() => {
    onBusyChange?.(isSectionBusy)
  }, [isSectionBusy, onBusyChange])

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      for (const pendingUpdate of Object.values(pendingColorUpdatesRef.current)) {
        clearTimeout(pendingUpdate.timer)
        pendingUpdate.commit()
      }
      pendingColorUpdatesRef.current = {}
    }
  }, [])

  function handleColorChange(modeItem: modes.Mode, nextColor: string) {
    setColorDraftsById((previous) => ({ ...previous, [modeItem.id]: nextColor }))
    const existingPending = pendingColorUpdatesRef.current[modeItem.id]
    if (existingPending) {
      clearTimeout(existingPending.timer)
    }
    const commit = () => {
      delete pendingColorUpdatesRef.current[modeItem.id]
      if (mountedRef.current) onSetError('')
      UpdateMode(modeItem.id, modeItem.name, modeItem.description, nextColor).catch(
        (updateError) => {
          if (mountedRef.current) onSetError(String(updateError))
        },
      )
    }
    pendingColorUpdatesRef.current[modeItem.id] = {
      timer: setTimeout(commit, 200),
      commit,
    }
  }

  async function handleCreateMode() {
    onSetError('')
    try {
      await CreateMode(newModeName, newModeDescription, newModeColor)
      setNewModeName('')
      setNewModeDescription('')
    } catch (createError) {
      onSetError(String(createError))
    }
  }

  async function handleRequestDeleteMode(modeItem: modes.Mode) {
    onSetError('')
    setLoadingDeleteUsageId(modeItem.id)
    try {
      const usageList = (await GetModeUsage(modeItem.id)) ?? []
      setPendingDelete({ mode: modeItem, usage: usageList })
    } catch (usageError) {
      onSetError(String(usageError))
    } finally {
      setLoadingDeleteUsageId(null)
    }
  }

  async function handleConfirmDeleteMode() {
    if (!pendingDelete) return
    const targetModeId = pendingDelete.mode.id
    const existingPending = pendingColorUpdatesRef.current[targetModeId]
    if (existingPending) {
      clearTimeout(existingPending.timer)
      delete pendingColorUpdatesRef.current[targetModeId]
    }
    onSetError('')
    setDeleting(true)
    try {
      await DeleteMode(targetModeId)
      if (mountedRef.current) setPendingDelete(null)
    } catch (deleteError) {
      if (mountedRef.current) onSetError(String(deleteError))
    } finally {
      if (mountedRef.current) setDeleting(false)
    }
  }

  async function handleConfirmRestoreDefaults() {
    const builtinIdsToClear: number[] = []
    for (const modeItem of modesList) {
      if (BUILTIN_MODE_NAMES.has(modeItem.name.toLowerCase())) {
        builtinIdsToClear.push(modeItem.id)
        const existingPending = pendingColorUpdatesRef.current[modeItem.id]
        if (existingPending) {
          clearTimeout(existingPending.timer)
          delete pendingColorUpdatesRef.current[modeItem.id]
        }
      }
    }
    if (builtinIdsToClear.length > 0) {
      setColorDraftsById((previousDrafts) => {
        const nextDrafts = { ...previousDrafts }
        for (const modeId of builtinIdsToClear) {
          delete nextDrafts[modeId]
        }
        return nextDrafts
      })
    }
    onSetError('')
    setRestoringDefaults(true)
    try {
      await RestoreDefaultModes()
      if (mountedRef.current) setConfirmingRestore(false)
    } catch (restoreError) {
      if (mountedRef.current) onSetError(String(restoreError))
    } finally {
      if (mountedRef.current) setRestoringDefaults(false)
    }
  }

  const deleteFallbackModeName = pendingDelete
    ? resolveFallbackModeName(modesList, pendingDelete.mode.id)
    : 'Travel'

  return (
    <SettingsCard
      title="Flight Modes"
      spacingClassName="space-y-2.5"
      headerRight={
        <button
          type="button"
          disabled={isSectionBusy}
          onClick={() => {
            onSetError('')
            setConfirmingRestore(true)
          }}
          className="ed-btn text-[10px] px-2 py-0.5"
        >
          RESTORE DEFAULTS
        </button>
      }
    >
      <div className="divide-y divide-ed-border-subtle border border-ed-border bg-ed-void">
        {modesList.map((modeItem) => (
          <div key={modeItem.id} className="p-2 flex items-center justify-between gap-3">
            <div className="flex items-center gap-2.5 min-w-0">
              <input
                type="color"
                value={colorDraftsById[modeItem.id] ?? modeItem.color}
                onChange={(event) => handleColorChange(modeItem, event.target.value)}
                title={`Change colour for ${modeItem.name}`}
                className="w-5 h-5 ed-color-picker shrink-0 transition-colors"
              />
              <div className="min-w-0">
                <div className="flex items-center gap-2">
                  <span className="font-bold uppercase tracking-wider text-ed-text-main">
                    {modeItem.name}
                  </span>
                  {modeItem.isDefault && (
                    <span className="text-[9px] font-mono-tabular uppercase px-1.5 py-0.2 bg-ed-control border border-ed-border text-ed-text-muted">
                      DEFAULT
                    </span>
                  )}
                </div>
                {modeItem.description && (
                  <div className="text-[10px] text-ed-text-muted truncate">{modeItem.description}</div>
                )}
              </div>
            </div>
            <button
              type="button"
              disabled={!canDeleteModes || loadingDeleteUsageId === modeItem.id || restoringDefaults}
              title={!canDeleteModes ? 'At least one flight mode must remain' : `Delete ${modeItem.name}`}
              onClick={() => void handleRequestDeleteMode(modeItem)}
              className={`ed-btn-danger ${!canDeleteModes ? 'opacity-40 cursor-not-allowed' : ''}`}
            >
              {loadingDeleteUsageId === modeItem.id ? 'CHECKING...' : 'DELETE'}
            </button>
          </div>
        ))}
      </div>

      {/* Add Custom Mode */}
      <div className="grid grid-cols-1 sm:grid-cols-3 gap-2 pt-1">
        <input
          type="text"
          value={newModeName}
          onChange={(event) => setNewModeName(event.target.value)}
          placeholder="New flight mode name..."
          className="bg-ed-void border border-ed-border px-2.5 py-1 text-ed-text-main"
        />
        <input
          type="text"
          value={newModeDescription}
          onChange={(event) => setNewModeDescription(event.target.value)}
          placeholder="Optional description..."
          className="bg-ed-void border border-ed-border px-2.5 py-1 text-ed-text-main"
        />
        <div className="flex items-center gap-2">
          <input
            type="color"
            value={newModeColor}
            onChange={(event) => setNewModeColor(event.target.value)}
            title="Select flight mode colour"
            className="w-7 h-7 ed-color-picker shrink-0 transition-colors"
          />
          <button
            type="button"
            onClick={handleCreateMode}
            className="flex-1 ed-btn-primary"
          >
            ADD FLIGHT MODE
          </button>
        </div>
      </div>

      {pendingDelete && (
        <ModalShell
          title="Delete Flight Mode"
          closeDisabled={deleting}
          onClose={() => {
            if (!deleting) setPendingDelete(null)
          }}
          maxWidth="max-w-md"
        >
          <div className="space-y-3 text-xs text-ed-text-body">
            <div className="flex items-center gap-2 p-2.5 border border-ed-border bg-ed-card">
              <span
                className="w-2.5 h-4 shrink-0"
                style={{ backgroundColor: pendingDelete.mode.color || ED_AMBER_HEX }}
              />
              <span className="font-mono-tabular font-bold uppercase tracking-wider text-ed-text-main">
                {pendingDelete.mode.name}
              </span>
            </div>

            {pendingDelete.usage.length > 0 ? (
              <div className="space-y-2">
                <p>
                  This flight mode is currently used by the following{' '}
                  {pendingDelete.usage.length === 1 ? 'expedition' : 'expeditions'}:
                </p>
                <div className="divide-y divide-ed-border-subtle border border-ed-border bg-ed-void max-h-48 overflow-y-auto">
                  {pendingDelete.usage.map((entry) => (
                    <div
                      key={entry.expeditionId}
                      className="px-2.5 py-2 flex items-center justify-between gap-2"
                    >
                      <span className="font-bold text-ed-text-main truncate">
                        {entry.expeditionName}
                      </span>
                      <div className="flex items-center gap-2 shrink-0 font-mono-tabular text-[11px] text-ed-text-muted">
                        {entry.legCount > 0 && (
                          <span>
                            {entry.legCount} {entry.legCount === 1 ? 'leg' : 'legs'}
                          </span>
                        )}
                        {entry.isActiveMode && (
                          <span className="px-1.5 py-0.5 text-[9px] font-bold uppercase bg-ed-amber-tint border border-ed-amber text-ed-amber">
                            ACTIVE MODE
                          </span>
                        )}
                      </div>
                    </div>
                  ))}
                </div>
                <p className="text-[11px] text-ed-text-muted">
                  Deleting this flight mode will reassign all affected legs and expedition active modes back to{' '}
                  {deleteFallbackModeName}.
                </p>
              </div>
            ) : (
              <p className="text-ed-text-muted">
                No expeditions or visited legs currently use this flight mode.
              </p>
            )}
          </div>

          <div className="flex items-center justify-end gap-2 pt-2 border-t border-ed-border">
            <button
              type="button"
              disabled={deleting}
              onClick={() => setPendingDelete(null)}
              className="ed-btn"
            >
              CANCEL
            </button>
            <button
              type="button"
              disabled={deleting}
              onClick={() => void handleConfirmDeleteMode()}
              className="ed-btn-danger"
            >
              {deleting ? 'DELETING...' : 'DELETE FLIGHT MODE'}
            </button>
          </div>
        </ModalShell>
      )}

      {confirmingRestore && (
        <ModalShell
          title="Restore Default Flight Modes"
          closeDisabled={restoringDefaults}
          onClose={() => {
            if (!restoringDefaults) setConfirmingRestore(false)
          }}
          maxWidth="max-w-md"
        >
          <div className="space-y-2 text-xs text-ed-text-body">
            <p>
              Restore any deleted built-in flight modes (Exploration, Tourism, Travel, and Operations)
              and reset their descriptions, colours, and order back to factory defaults.
            </p>
            <p className="text-[11px] text-ed-text-muted">
              Your custom flight modes and existing leg assignments will not be modified.
            </p>
          </div>

          <div className="flex items-center justify-end gap-2 pt-2 border-t border-ed-border">
            <button
              type="button"
              disabled={restoringDefaults}
              onClick={() => setConfirmingRestore(false)}
              className="ed-btn"
            >
              CANCEL
            </button>
            <button
              type="button"
              disabled={restoringDefaults}
              onClick={() => void handleConfirmRestoreDefaults()}
              className="ed-btn-primary"
            >
              {restoringDefaults ? 'RESTORING...' : 'RESTORE DEFAULTS'}
            </button>
          </div>
        </ModalShell>
      )}
    </SettingsCard>
  )
}
