import { ExpeditionExportData } from '../../features/export/exportTypes'
import { buildSampleExportData, SampleExportDataOverrides } from './exportFixtures'

/** Builds an ExpeditionExportData fixture populated with representative in-game playtime fields. */
export function buildSamplePlaytimeExportData(
  overrides: SampleExportDataOverrides = {},
): ExpeditionExportData {
  const baseData = buildSampleExportData()
  const playtimeRowDetails = baseData.rowDetails.map((detail) => {
    if (detail.rowId === 2) {
      return {
        ...detail,
        inGameSeconds: 11_700,
        inGameDuration: '3h 15m',
        transitInGameSeconds: 3_600,
        transitInGameDuration: '1h 00m',
      }
    }
    if (detail.rowId === 3) {
      return {
        ...detail,
        inGameSeconds: 14_400,
        inGameDuration: '4h 00m',
        transitInGameSeconds: 7_200,
        transitInGameDuration: '2h 00m',
      }
    }
    return detail
  }) as typeof baseData.rowDetails

  const playtimeDefaults: SampleExportDataOverrides = {
    inGameSeconds: 45_000,
    inGameDuration: '12h 30m',
    transitInGameSeconds: 36_000,
    transitInGameDuration: '10h 00m',
    inSystemInGameSeconds: 9_000,
    inSystemInGameDuration: '2h 30m',
    originBaseline: {
      ...baseData.originBaseline!,
      inGameSeconds: 360_000,
      inGameDuration: '100h 00m',
    } as typeof baseData.originBaseline,
    rowDetails: playtimeRowDetails,
  }

  return buildSampleExportData({ ...playtimeDefaults, ...overrides })
}
