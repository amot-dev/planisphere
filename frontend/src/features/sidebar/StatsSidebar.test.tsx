import { type ComponentProps } from 'react'
import { renderToString } from 'react-dom/server'
import { describe, expect, it } from 'vitest'
import { app, stats } from '../../api/models'
import { NavigationTelemetrySection } from './NavigationTelemetrySection'
import { StatsSidebar } from './StatsSidebar'

describe('StatsSidebar', () => {
  it('renders LOG JUMP button only in active Expedition scope and disables it when carrierRouteOpen is true', () => {
    const emptyFilter = stats.Filter.createFrom({ enabled: false, modes: [] })
    const renderStatsSidebar = (overrides: Partial<ComponentProps<typeof StatsSidebar>> = {}) =>
      renderToString(
        <StatsSidebar
          sidebarStats={null}
          modesState={null}
          filter={emptyFilter}
          onFilterChange={() => {}}
          onLogCarrierJump={() => {}}
          {...overrides}
        />,
      )

    expect(renderStatsSidebar()).not.toContain('LOG JUMP')
    expect(renderStatsSidebar()).not.toContain('Flight Mode')
    expect(renderStatsSidebar()).toContain('Telemetry Filter')

    const planningHtml = renderStatsSidebar({
      sidebarStats: app.SidebarStats.createFrom({ expeditionId: 1, status: 'planning' }),
    })
    expect(planningHtml).not.toContain('LOG JUMP')

    const activeSidebarStats = app.SidebarStats.createFrom({ expeditionId: 1, status: 'active' })
    const html = renderStatsSidebar({ sidebarStats: activeSidebarStats })
    expect(html).toContain('LOG JUMP')
    expect(html).not.toContain('CARRIER LOG')
    expect(html).not.toMatch(/disabled=""[^>]*>LOG JUMP/)

    const openRouteHtml = renderStatsSidebar({
      sidebarStats: activeSidebarStats,
      carrierRouteOpen: true,
    })
    expect(openRouteHtml).toContain('Carrier routing panel is already open')
    expect(openRouteHtml).toMatch(/disabled=""[^>]*>LOG JUMP/)

    const completedHtml = renderStatsSidebar({
      sidebarStats: app.SidebarStats.createFrom({
        expeditionId: 1,
        status: 'completed',
        expedition: {
          carrierJumps: 2,
          carrierDistanceLy: 900,
          tritiumUsed: 150,
        },
        carrierCost: {
          carrierType: 'squadron',
          weeklyUpkeep: 14000000,
          tritiumPrice: 50000,
          tritiumCost: 7500000,
          jumpCost: 200000,
          upkeepCost: 14000000,
          totalCost: 21700000,
          totalEstimated: true,
        },
      }),
    })

    expect(completedHtml).not.toContain('LOG JUMP')
    expect(completedHtml).toContain('Flight Operations')
    expect(completedHtml).toContain('Expedition Carrier Operations')
    expect(completedHtml).toContain('Science Operations')
    expect(completedHtml).toContain('Carrier Cost')
    expect(completedHtml).toContain('~21,700,000 Cr')
    expect(completedHtml).toContain('Tritium Cost')
    expect(completedHtml).toContain('~7,500,000 Cr')
    expect(completedHtml).toContain('Jump Maintenance')
    expect(completedHtml).toContain('200,000 Cr')
    expect(completedHtml).not.toContain('~200,000 Cr')
    expect(completedHtml).toContain('Weekly Upkeep')
    expect(completedHtml).toContain('~14,000,000 Cr')
    expect(completedHtml).toContain(
      'Configure expedition Fleet Carrier vessel classification and weekly upkeep',
    )

    const allTimeSectionHtml = renderToString(
      <NavigationTelemetrySection
        viewScope="allTime"
        sidebarStats={app.SidebarStats.createFrom({
          allJournals: {
            carrierDistanceLy: 12500,
            carrierJumps: 28,
            tritiumUsed: 1900,
          },
        })}
        displayedMetrics={stats.Metrics.createFrom({
          carrierDistanceLy: 12500,
          carrierJumps: 28,
          tritiumUsed: 1900,
        })}
        carrierRouteOpen={false}
      />,
    )

    expect(allTimeSectionHtml).toContain('Personal Carrier Operations')
    expect(allTimeSectionHtml).not.toContain('OWNED VESSEL')
    expect(allTimeSectionHtml).toContain('Personal Carrier Dist (Ly)')
    expect(allTimeSectionHtml).toContain('Personal Carrier Jumps')
    expect(allTimeSectionHtml).not.toContain('Personal Carrier Tritium')
    expect(allTimeSectionHtml).not.toContain('Carrier Cost')

    const controlledAllTimeSidebarStats = app.SidebarStats.createFrom({
      expeditionId: 1,
      status: 'active',
      allTimeLoaded: true,
      careerStart: '2024-01-01T00:00:00Z',
      careerStartGalactic: '3310-01-01 00:00 UTC',
      careerDuration: '2y 10d',
      careerInGameDuration: '1,954h 58m',
      allJournals: {
        jumps: 412,
        carrierDistanceLy: 12500,
        carrierJumps: 28,
      },
    })
    const controlledAllTimeHtml = renderStatsSidebar({
      viewScope: 'allTime',
      sidebarStats: controlledAllTimeSidebarStats,
    })
    expect(controlledAllTimeHtml).toContain('Career Duration')
    expect(controlledAllTimeHtml).toContain('>2y 10d</span>')
    expect(controlledAllTimeHtml).toContain('title="In-game time: 1,954h 58m"')
    expect(controlledAllTimeHtml).toContain('Personal Carrier Operations')
    expect(controlledAllTimeHtml).not.toContain('LOG JUMP')

    const controlledAllTimeInGameMarkup = renderStatsSidebar({
      viewScope: 'allTime',
      durationDisplayMode: 'in_game',
      sidebarStats: controlledAllTimeSidebarStats,
    })
    expect(controlledAllTimeInGameMarkup).toContain('title="Calendar elapsed: 2y 10d"')
    expect(controlledAllTimeInGameMarkup).toContain('>1,954h 58m</span>')
  })

  it('renders NOT STARTED, AWAITING DEPARTURE, and active elapsed duration states in Expedition Duration across calendar and in_game modes', () => {
    const emptyMetrics = stats.Metrics.createFrom({})

    const planningHtml = renderToString(
      <NavigationTelemetrySection
        viewScope="expedition"
        sidebarStats={app.SidebarStats.createFrom({
          expeditionId: 1,
          status: 'planning',
          started: false,
          departed: false,
        })}
        displayedMetrics={emptyMetrics}
        carrierRouteOpen={false}
      />,
    )
    expect(planningHtml).toContain('NOT STARTED')
    expect(planningHtml).not.toContain('AWAITING DEPARTURE')
    expect(planningHtml).not.toContain('START:')

    const stagedHtml = renderToString(
      <NavigationTelemetrySection
        viewScope="expedition"
        sidebarStats={app.SidebarStats.createFrom({
          expeditionId: 1,
          status: 'active',
          started: true,
          departed: false,
          endIsNow: false,
        })}
        displayedMetrics={emptyMetrics}
        carrierRouteOpen={false}
      />,
    )
    expect(stagedHtml).toContain('AWAITING DEPARTURE')
    expect(stagedHtml).not.toContain('NOT STARTED')
    expect(stagedHtml).not.toContain('START:')
    expect(stagedHtml).not.toContain('CURRENT:')

    const underwaySidebarStats = app.SidebarStats.createFrom({
      expeditionId: 1,
      status: 'active',
      started: true,
      departed: true,
      startGalactic: '3312-01-18 12:00 UTC',
      endIsNow: true,
      duration: '2h 15m',
      inGameDuration: '32h 15m',
    })
    const underwayHtml = renderToString(
      <NavigationTelemetrySection
        viewScope="expedition"
        sidebarStats={underwaySidebarStats}
        displayedMetrics={emptyMetrics}
        carrierRouteOpen={false}
        durationDisplayMode="calendar"
      />,
    )
    expect(underwayHtml).toContain('>2h 15m</span>')
    expect(underwayHtml).toContain('title="In-game time: 32h 15m"')
    expect(underwayHtml).not.toContain('underline')
    expect(underwayHtml).toContain('START:')
    expect(underwayHtml).toContain('3312-01-18 12:00 UTC')
    expect(underwayHtml).toContain('CURRENT:')
    expect(underwayHtml).not.toContain('AWAITING DEPARTURE')

    const expeditionInGameMarkup = renderToString(
      <NavigationTelemetrySection
        viewScope="expedition"
        sidebarStats={underwaySidebarStats}
        displayedMetrics={emptyMetrics}
        carrierRouteOpen={false}
        durationDisplayMode="in_game"
      />,
    )
    expect(expeditionInGameMarkup).toContain('title="Calendar elapsed: 2h 15m"')
    expect(expeditionInGameMarkup).toContain('>32h 15m</span>')
  })
})
