// @vitest-environment happy-dom
import { act } from 'react'
import { describe, expect, it } from 'vitest'
import { expedition } from '../../../api/models'
import { createDeferred } from '../../../test/async'
import { makeWaypointDetails } from '../../../test/fixtures'
import { renderHook } from '../../../test/render'
import { installWailsAppMock } from '../../../test/wailsMock'
import { useWaypointDetails, type WaypointDetailsState } from './useWaypointDetails'

interface HarnessProps {
  plan: expedition.PlanView
  telemetryRevision?: number
  closedWindowRevision?: number
  databaseKey?: string
}

function mountWaypointDetailsHarness(
  initialProps: HarnessProps,
  deferredCount: number,
  batchDeferredCount = 0,
) {
  const deferredResponses = Array.from({ length: deferredCount }, () =>
    createDeferred<expedition.WaypointDetails>(),
  )
  const batchDeferredResponses = Array.from({ length: batchDeferredCount }, () =>
    createDeferred<expedition.WaypointDetails[]>(),
  )
  const { spies } = installWailsAppMock({
    GetWaypointDetails: async () => makeWaypointDetails(),
    GetWaypointDetailsBatch: async () => [],
  })
  for (const deferred of deferredResponses) {
    spies.GetWaypointDetails.mockReturnValueOnce(deferred.promise)
  }
  for (const batchDeferred of batchDeferredResponses) {
    spies.GetWaypointDetailsBatch.mockReturnValueOnce(batchDeferred.promise)
  }
  const renderEmissions: WaypointDetailsState[] = []
  const mountedHook = renderHook(
    ({
      plan,
      telemetryRevision = 1,
      closedWindowRevision = 1,
      databaseKey,
    }: HarnessProps) => {
      const state = useWaypointDetails(
        plan,
        false,
        telemetryRevision,
        false,
        closedWindowRevision,
        databaseKey,
      )
      renderEmissions.push(state)
      return state
    },
    initialProps,
  )
  const resolveLoad = async (index: number, details: expedition.WaypointDetails) => {
    await act(async () => {
      deferredResponses[index].resolve(details)
      await deferredResponses[index].promise
    })
  }
  const resolveBatchLoad = async (index: number, detailsList: expedition.WaypointDetails[]) => {
    await act(async () => {
      batchDeferredResponses[index].resolve(detailsList)
      await batchDeferredResponses[index].promise
    })
  }
  return { mountedHook, spies, renderEmissions, resolveLoad, resolveBatchLoad }
}

describe('useWaypointDetails', () => {
  it('shows loading on first expand, skips closed-drawer fetches across forward archive updates, and refreshes on departure or closedWindowRevision', async () => {
    const activePlanInSystem = expedition.PlanView.createFrom({
      expedition: {
        id: 7,
        name: 'Selective Refresh Test',
        status: 'active',
        startTimestamp: '2026-01-01T10:00:00Z',
      },
      rows: [
        {
          row: { id: 101, expeditionId: 7, rowType: 'waypoint', systemName: 'Sol', visitedAt: '2026-01-01T10:00:00Z', departedAt: '2026-01-01T10:15:00Z' },
          number: 1,
          visitState: 'visited',
          drawerTo: '2026-01-01T10:15:00Z',
        },
        {
          row: { id: 102, expeditionId: 7, rowType: 'waypoint', systemName: 'Alpha Centauri', visitedAt: '2026-01-01T11:00:00Z', departedAt: '' },
          number: 2,
          visitState: 'visited',
          drawerFrom: '2026-01-01T10:15:00Z',
        },
      ],
    })

    const activePlanDeparted = expedition.PlanView.createFrom({
      ...activePlanInSystem,
      rows: activePlanInSystem.rows.map((rowView) =>
        rowView.row.id === 102
          ? {
              ...rowView,
              drawerTo: '2026-01-01T11:30:00Z',
              row: { ...rowView.row, departedAt: '2026-01-01T11:30:00Z' },
            }
          : rowView,
      ),
    })

    const { mountedHook, spies, renderEmissions, resolveLoad } = mountWaypointDetailsHarness(
      { plan: activePlanInSystem, telemetryRevision: 1, closedWindowRevision: 1 },
      4,
    )

    // First expand has no cached details yet, so loading must activate.
    await act(async () => {
      mountedHook.getResult().toggleExpand(102)
    })
    expect(mountedHook.getResult().expandedRowIds[102]).toBe(true)
    expect(mountedHook.getResult().loadingDetails[102]).toBe(true)

    const rendersBeforeFirstResolve = renderEmissions.length
    await resolveLoad(
      0,
      makeWaypointDetails({
        rowId: 102,
        kind: 'leg',
        number: 2,
        from: '2026-01-01T10:15:00Z',
        to: '',
        arrivedAt: '2026-01-01T11:00:00Z',
        inSystem: true,
        shipsUsed: ['Mandalay'],
        metrics: { jumps: 4 },
      }),
    )
    expect(renderEmissions.length - rendersBeforeFirstResolve).toBe(1)
    expect(mountedHook.getResult().loadingDetails[102]).toBe(false)
    expect(mountedHook.getResult().detailsById[102]?.metrics.jumps).toBe(4)

    // Re-rendering with unchanged telemetryRevision and bounds must not re-fetch open active-leg details.
    await act(async () => {
      mountedHook.rerender({ plan: activePlanInSystem, telemetryRevision: 1, closedWindowRevision: 1 })
    })
    expect(spies.GetWaypointDetails).toHaveBeenCalledTimes(1)

    // Subsequent telemetryRevision refresh must keep existing details visible without toggling loading true.
    await act(async () => {
      mountedHook.rerender({ plan: activePlanInSystem, telemetryRevision: 2, closedWindowRevision: 1 })
    })
    expect(spies.GetWaypointDetails).toHaveBeenCalledTimes(2)
    expect(mountedHook.getResult().loadingDetails[102]).toBe(false)
    expect(mountedHook.getResult().detailsById[102]?.metrics.jumps).toBe(4)

    await resolveLoad(
      1,
      makeWaypointDetails({
        rowId: 102,
        kind: 'leg',
        number: 2,
        from: '2026-01-01T10:15:00Z',
        to: '',
        arrivedAt: '2026-01-01T11:00:00Z',
        inSystem: true,
        shipsUsed: ['Mandalay'],
        metrics: { jumps: 4 },
        realization: { totalRealized: 5000000 },
      }),
    )
    expect(mountedHook.getResult().loadingDetails[102]).toBe(false)
    expect(mountedHook.getResult().detailsById[102]?.realization.totalRealized).toBe(5000000)

    // Departure transition on the open drawer must trigger a flicker-free refresh even on the same telemetryRevision.
    await act(async () => {
      mountedHook.rerender({ plan: activePlanDeparted, telemetryRevision: 2, closedWindowRevision: 1 })
    })
    expect(spies.GetWaypointDetails).toHaveBeenCalledTimes(3)
    expect(mountedHook.getResult().loadingDetails[102]).toBe(false)

    const departedDetails = makeWaypointDetails({
      rowId: 102,
      kind: 'leg',
      number: 2,
      from: '2026-01-01T10:15:00Z',
      to: '2026-01-01T11:30:00Z',
      arrivedAt: '2026-01-01T11:00:00Z',
      departedAt: '2026-01-01T11:30:00Z',
      shipsUsed: ['Mandalay'],
      metrics: { jumps: 4, bodiesScanned: 7 },
    })
    await resolveLoad(2, departedDetails)
    expect(mountedHook.getResult().loadingDetails[102]).toBe(false)
    expect(mountedHook.getResult().detailsById[102]?.to).toBe('2026-01-01T11:30:00Z')
    expect(mountedHook.getResult().detailsById[102]?.metrics.bodiesScanned).toBe(7)

    // Closed drawers ignore forward telemetryRevision updates while closedWindowRevision stays constant.
    await act(async () => {
      mountedHook.rerender({ plan: activePlanDeparted, telemetryRevision: 3, closedWindowRevision: 1 })
    })
    expect(spies.GetWaypointDetails).toHaveBeenCalledTimes(3)

    // Incrementing closedWindowRevision refreshes the closed drawer without loading flash.
    await act(async () => {
      mountedHook.rerender({ plan: activePlanDeparted, telemetryRevision: 4, closedWindowRevision: 2 })
    })
    expect(spies.GetWaypointDetails).toHaveBeenCalledTimes(4)
    expect(mountedHook.getResult().loadingDetails[102]).toBe(false)

    await resolveLoad(
      3,
      expedition.WaypointDetails.createFrom({
        ...departedDetails,
        realization: { totalRealized: 19010800 },
      }),
    )
    expect(mountedHook.getResult().detailsById[102]?.realization.totalRealized).toBe(19010800)
  })

  it('prunes expanded state, cached details, and pending responses when a current row is demoted to future', async () => {
    const originRow = {
      row: { id: 201, expeditionId: 9, rowType: 'waypoint', systemName: 'Sol', visitedAt: '2026-01-01T10:00:00Z', departedAt: '2026-01-01T10:15:00Z' },
      number: 1,
      visitState: 'visited',
      drawerTo: '2026-01-01T10:15:00Z',
    }
    const planWithCurrentRow = expedition.PlanView.createFrom({
      expedition: { id: 9, name: 'Future Prune Test', status: 'active', startTimestamp: '2026-01-01T10:00:00Z' },
      rows: [
        originRow,
        { row: { id: 203, expeditionId: 9, rowType: 'waypoint', systemName: 'Colonia' }, number: 2, visitState: 'current', drawerFrom: '2026-01-01T10:15:00Z' },
      ],
    })
    const planAfterInsertDemotingToFuture = expedition.PlanView.createFrom({
      ...planWithCurrentRow,
      rows: [
        originRow,
        { row: { id: 202, expeditionId: 9, rowType: 'waypoint', systemName: 'Rohini' }, number: 2, visitState: 'current', drawerFrom: '2026-01-01T10:15:00Z' },
        { row: { id: 203, expeditionId: 9, rowType: 'waypoint', systemName: 'Colonia' }, number: 3, visitState: 'future' },
      ],
    })

    const { mountedHook, spies, resolveLoad } = mountWaypointDetailsHarness(
      { plan: planWithCurrentRow, telemetryRevision: 1 },
      3,
    )

    await act(async () => {
      mountedHook.getResult().toggleExpand(203)
    })
    await resolveLoad(
      0,
      makeWaypointDetails({ rowId: 203, kind: 'leg', number: 2, from: '2026-01-01T10:15:00Z', to: '', metrics: { jumps: 2 } }),
    )
    expect(mountedHook.getResult().expandedRowIds[203]).toBe(true)
    expect(mountedHook.getResult().detailsById[203]?.metrics.jumps).toBe(2)

    // Start an open-leg refresh, then demote row 203 to future before the response resolves.
    await act(async () => {
      mountedHook.rerender({ plan: planWithCurrentRow, telemetryRevision: 2 })
    })
    expect(spies.GetWaypointDetails).toHaveBeenCalledTimes(2)

    await act(async () => {
      mountedHook.rerender({ plan: planAfterInsertDemotingToFuture, telemetryRevision: 2 })
    })
    expect(mountedHook.getResult().expandedRowIds[203]).toBeUndefined()
    expect(mountedHook.getResult().detailsById[203]).toBeUndefined()
    expect(mountedHook.getResult().loadingDetails[203]).toBeUndefined()

    // Late resolution of the superseded in-flight request must be discarded.
    await resolveLoad(
      1,
      makeWaypointDetails({ rowId: 203, kind: 'leg', number: 2, from: '2026-01-01T10:15:00Z', to: '', metrics: { jumps: 9 } }),
    )
    expect(mountedHook.getResult().detailsById[203]).toBeUndefined()

    // Promoting row 203 back to current must not auto-reopen or flash stale details.
    await act(async () => {
      mountedHook.rerender({ plan: planWithCurrentRow, telemetryRevision: 2 })
    })
    expect(mountedHook.getResult().expandedRowIds[203]).toBeUndefined()
    expect(mountedHook.getResult().detailsById[203]).toBeUndefined()
    expect(spies.GetWaypointDetails).toHaveBeenCalledTimes(2)

    // Zero-valued payloads with empty kind must never be stored into detailsById.
    await act(async () => {
      mountedHook.getResult().toggleExpand(203)
    })
    await resolveLoad(2, makeWaypointDetails({ rowId: 0, kind: '', number: 0 }))
    expect(mountedHook.getResult().detailsById[203]).toBeUndefined()
    expect(mountedHook.getResult().loadingDetails[203]).toBe(false)
  })

  it('clears open drawers and discards stale in-flight responses across hot database switches with matching expedition IDs', async () => {
    const buildPlan = (secondSystem: string) =>
      expedition.PlanView.createFrom({
        expedition: { id: 1, name: 'Expedition One', status: 'active' },
        rows: [
          { row: { id: 101, expeditionId: 1, rowType: 'waypoint', systemName: 'Sol', visitedAt: '2026-01-01T10:00:00Z' }, number: 1, visitState: 'visited' },
          { row: { id: 102, expeditionId: 1, rowType: 'waypoint', systemName: secondSystem, visitedAt: '2026-01-01T11:00:00Z' }, number: 2, visitState: 'visited' },
        ],
      })

    const { mountedHook, resolveLoad } = mountWaypointDetailsHarness(
      { plan: buildPlan('Colonia'), databaseKey: '/data/a.db' },
      3,
    )

    await act(async () => {
      mountedHook.getResult().toggleExpand(101)
      mountedHook.getResult().toggleExpand(102)
    })
    await resolveLoad(0, makeWaypointDetails({ rowId: 101, kind: 'origin', number: 1, metrics: { jumps: 5 } }))
    expect(mountedHook.getResult().expandedRowIds[101]).toBe(true)
    expect(mountedHook.getResult().loadingDetails[102]).toBe(true)

    await act(async () => {
      mountedHook.rerender({ plan: buildPlan('Beagle Point'), databaseKey: '/data/b.db' })
    })
    expect(mountedHook.getResult().expandedRowIds).toEqual({})
    expect(mountedHook.getResult().detailsById).toEqual({})
    expect(mountedHook.getResult().loadingDetails).toEqual({})

    await act(async () => {
      mountedHook.getResult().toggleExpand(102)
    })
    await resolveLoad(1, makeWaypointDetails({ rowId: 102, kind: 'leg', number: 2, metrics: { jumps: 99 } }))
    expect(mountedHook.getResult().detailsById[102]).toBeUndefined()
    expect(mountedHook.getResult().loadingDetails[102]).toBe(true)

    await resolveLoad(2, makeWaypointDetails({ rowId: 102, kind: 'leg', number: 2, metrics: { jumps: 12 } }))
    expect(mountedHook.getResult().detailsById[102]?.metrics.jumps).toBe(12)
    expect(mountedHook.getResult().loadingDetails[102]).toBe(false)
  })

  it('refreshes open closed-leg drawers in place without loading flash when expedition commander profile changes', async () => {
    const buildScopedPlan = (commanderProfileId: number) =>
      expedition.PlanView.createFrom({
        expedition: { id: 12, name: 'Scope Change Refresh', status: 'completed', commanderProfileId },
        rows: [
          {
            row: { id: 301, expeditionId: 12, rowType: 'waypoint', systemName: 'Sol', visitedAt: '2026-01-01T10:00:00Z', departedAt: '2026-01-01T10:15:00Z' },
            number: 1,
            visitState: 'visited',
            drawerTo: '2026-01-01T10:15:00Z',
          },
        ],
      })

    const { mountedHook, spies, resolveLoad } = mountWaypointDetailsHarness(
      { plan: buildScopedPlan(1), databaseKey: '/data/main.db' },
      2,
    )

    await act(async () => {
      mountedHook.getResult().toggleExpand(301)
    })
    await resolveLoad(
      0,
      makeWaypointDetails({
        rowId: 301,
        kind: 'origin',
        number: 1,
        from: '2024-01-01T00:00:00Z',
        to: '2026-01-01T10:15:00Z',
        arrivedAt: '2026-01-01T10:00:00Z',
        metrics: { jumps: 50 },
      }),
    )
    expect(mountedHook.getResult().detailsById[301]?.metrics.jumps).toBe(50)

    await act(async () => {
      mountedHook.rerender({ plan: buildScopedPlan(2), databaseKey: '/data/main.db' })
    })
    expect(spies.GetWaypointDetails).toHaveBeenCalledTimes(2)
    expect(mountedHook.getResult().loadingDetails[301]).toBe(false)

    await resolveLoad(
      1,
      makeWaypointDetails({
        rowId: 301,
        kind: 'origin',
        number: 1,
        from: '2025-06-01T00:00:00Z',
        to: '2026-01-01T10:15:00Z',
        arrivedAt: '2026-01-01T10:00:00Z',
        metrics: { jumps: 14 },
      }),
    )
    expect(mountedHook.getResult().detailsById[301]?.metrics.jumps).toBe(14)
  })

  it('batches multi-drawer refreshes into one GetWaypointDetailsBatch call, respects per-row sequence cancellation, and commits in one render', async () => {
    const buildMultiPlan = (commanderProfileId: number, demoteCurrent = false) =>
      expedition.PlanView.createFrom({
        expedition: { id: 15, name: 'Batch Refresh', status: 'active', commanderProfileId, startTimestamp: '2026-01-01T10:00:00Z' },
        rows: [
          { row: { id: 401, expeditionId: 15, rowType: 'waypoint', systemName: 'Sol', visitedAt: '2026-01-01T10:00:00Z', departedAt: '2026-01-01T10:15:00Z' }, number: 1, visitState: 'visited', drawerTo: '2026-01-01T10:15:00Z' },
          { row: { id: 402, expeditionId: 15, rowType: 'waypoint', systemName: 'Rohini', visitedAt: '2026-01-01T11:00:00Z', departedAt: '2026-01-01T11:20:00Z' }, number: 2, visitState: 'visited', drawerFrom: '2026-01-01T10:15:00Z', drawerTo: '2026-01-01T11:20:00Z' },
          ...(demoteCurrent
            ? [
                { row: { id: 404, expeditionId: 15, rowType: 'waypoint', systemName: 'Gandharvi' }, number: 3, visitState: 'current', drawerFrom: '2026-01-01T11:20:00Z' },
                { row: { id: 403, expeditionId: 15, rowType: 'waypoint', systemName: 'Colonia' }, number: 4, visitState: 'future' },
              ]
            : [
                { row: { id: 403, expeditionId: 15, rowType: 'waypoint', systemName: 'Colonia' }, number: 3, visitState: 'current', drawerFrom: '2026-01-01T11:20:00Z' },
              ]),
        ],
      })

    const { mountedHook, spies, renderEmissions, resolveLoad, resolveBatchLoad } =
      mountWaypointDetailsHarness({ plan: buildMultiPlan(1), telemetryRevision: 1, closedWindowRevision: 1 }, 4, 3)

    await act(async () => {
      mountedHook.getResult().toggleExpand(401)
      mountedHook.getResult().toggleExpand(402)
      mountedHook.getResult().toggleExpand(403)
    })
    await resolveLoad(0, makeWaypointDetails({ rowId: 401, kind: 'origin', number: 1, from: '2024-01-01T00:00:00Z', to: '2026-01-01T10:15:00Z', arrivedAt: '2026-01-01T10:00:00Z', metrics: { jumps: 20 } }))
    await resolveLoad(1, makeWaypointDetails({ rowId: 402, kind: 'leg', number: 2, from: '2026-01-01T10:15:00Z', to: '2026-01-01T11:20:00Z', arrivedAt: '2026-01-01T11:00:00Z', metrics: { jumps: 5 } }))
    await resolveLoad(2, makeWaypointDetails({ rowId: 403, kind: 'leg', number: 3, from: '2026-01-01T11:20:00Z', to: '', metrics: { jumps: 2 } }))

    // Changing commanderProfileId across 3 open drawers fires one batch RPC without loading flash and commits in one render.
    await act(async () => {
      mountedHook.rerender({ plan: buildMultiPlan(2), telemetryRevision: 1, closedWindowRevision: 1 })
    })
    expect(spies.GetWaypointDetails).toHaveBeenCalledTimes(3)
    expect(spies.GetWaypointDetailsBatch).toHaveBeenCalledTimes(1)
    expect(spies.GetWaypointDetailsBatch).toHaveBeenLastCalledWith(15, [401, 402, 403])
    expect(mountedHook.getResult().loadingDetails[401]).toBe(false)

    const rendersBeforeBatchResolve = renderEmissions.length
    await resolveBatchLoad(0, [
      makeWaypointDetails({ rowId: 401, kind: 'origin', number: 1, from: '2025-01-01T00:00:00Z', to: '2026-01-01T10:15:00Z', arrivedAt: '2026-01-01T10:00:00Z', metrics: { jumps: 11 } }),
      makeWaypointDetails({ rowId: 402, kind: 'leg', number: 2, from: '2026-01-01T10:15:00Z', to: '2026-01-01T11:20:00Z', arrivedAt: '2026-01-01T11:00:00Z', metrics: { jumps: 6 } }),
      makeWaypointDetails({ rowId: 403, kind: 'leg', number: 3, from: '2026-01-01T11:20:00Z', to: '', metrics: { jumps: 3 } }),
    ])
    expect(renderEmissions.length - rendersBeforeBatchResolve).toBe(1)
    expect(mountedHook.getResult().detailsById[401]?.metrics.jumps).toBe(11)
    expect(mountedHook.getResult().detailsById[402]?.metrics.jumps).toBe(6)
    expect(mountedHook.getResult().detailsById[403]?.metrics.jumps).toBe(3)

    // Start a closedWindowRevision batch refresh, toggle row 402 mid-flight (advancing its sequence), and prune row 403.
    await act(async () => {
      mountedHook.rerender({ plan: buildMultiPlan(2), telemetryRevision: 2, closedWindowRevision: 2 })
    })
    expect(spies.GetWaypointDetailsBatch).toHaveBeenCalledTimes(2)
    await act(async () => {
      mountedHook.getResult().toggleExpand(402)
      mountedHook.getResult().toggleExpand(402)
    })
    expect(spies.GetWaypointDetails).toHaveBeenCalledTimes(4)

    // Resolving batch #2 updates still-current rows 401 and 403 in one commit while skipping re-toggled row 402.
    const rendersBeforePartialBatch = renderEmissions.length
    await resolveBatchLoad(1, [
      makeWaypointDetails({ rowId: 401, kind: 'origin', number: 1, from: '2025-01-01T00:00:00Z', to: '2026-01-01T10:15:00Z', arrivedAt: '2026-01-01T10:00:00Z', metrics: { jumps: 15 } }),
      makeWaypointDetails({ rowId: 402, kind: 'leg', number: 2, from: '2026-01-01T10:15:00Z', to: '2026-01-01T11:20:00Z', arrivedAt: '2026-01-01T11:00:00Z', metrics: { jumps: 99 } }),
      makeWaypointDetails({ rowId: 403, kind: 'leg', number: 3, from: '2026-01-01T11:20:00Z', to: '', metrics: { jumps: 7 } }),
    ])
    expect(renderEmissions.length - rendersBeforePartialBatch).toBe(1)
    expect(mountedHook.getResult().detailsById[401]?.metrics.jumps).toBe(15)
    expect(mountedHook.getResult().detailsById[402]?.metrics.jumps).toBe(6)
    expect(mountedHook.getResult().detailsById[403]?.metrics.jumps).toBe(7)

    await resolveLoad(3, makeWaypointDetails({ rowId: 402, kind: 'leg', number: 2, from: '2026-01-01T10:15:00Z', to: '2026-01-01T11:20:00Z', arrivedAt: '2026-01-01T11:00:00Z', metrics: { jumps: 8 } }))
    expect(mountedHook.getResult().detailsById[402]?.metrics.jumps).toBe(8)

    // Start a closedWindowRevision=3 batch, then demote row 403 to future mid-flight so pruned row 403 stays discarded.
    await act(async () => {
      mountedHook.rerender({ plan: buildMultiPlan(2), telemetryRevision: 3, closedWindowRevision: 3 })
    })
    await act(async () => {
      mountedHook.rerender({ plan: buildMultiPlan(2, true), telemetryRevision: 3, closedWindowRevision: 3 })
    })
    await resolveBatchLoad(2, [
      makeWaypointDetails({ rowId: 401, kind: 'origin', number: 1, from: '2025-01-01T00:00:00Z', to: '2026-01-01T10:15:00Z', arrivedAt: '2026-01-01T10:00:00Z', metrics: { jumps: 77 } }),
      makeWaypointDetails({ rowId: 403, kind: 'leg', number: 3, from: '2026-01-01T11:20:00Z', to: '', metrics: { jumps: 88 } }),
    ])
    expect(mountedHook.getResult().detailsById[403]).toBeUndefined()
  })
})
