// @vitest-environment happy-dom
import { act, createElement } from 'react'
import { describe, expect, it, vi } from 'vitest'
import { makeSettings } from '../../test/fixtures'
import { mountTestRoot } from '../../test/render'
import { installWailsAppMock } from '../../test/wailsMock'
import { DisplayPreferencesSection } from './DisplayPreferencesSection'

describe('DisplayPreferencesSection', () => {
  it('defaults to Calendar, persists In-Game selection via SetDurationDisplayMode, and reverts on error', async () => {
    const setDurationDisplayModeSpy = vi
      .fn<(mode: string) => Promise<void>>()
      .mockResolvedValueOnce(undefined)
      .mockRejectedValueOnce(new Error('save failed'))
    installWailsAppMock({
      SetDurationDisplayMode: setDurationDisplayModeSpy,
    })

    const onSetError = vi.fn()
    const mounted = mountTestRoot(
      createElement(DisplayPreferencesSection, {
        settings: makeSettings({ durationDisplayMode: 'calendar' }),
        onSetError,
      }),
    )

    expect(mounted.container.textContent).toContain('Display Preferences')
    expect(mounted.container.textContent).toContain(
      'Choose whether durations default to calendar time or in-game time. Hover any duration to inspect the other.',
    )

    const calendarButton = mounted.findButtonByText('Calendar')
    const inGameButton = mounted.findButtonByText('In-Game')
    expect(calendarButton.getAttribute('aria-pressed')).toBe('true')
    expect(inGameButton.getAttribute('aria-pressed')).toBe('false')

    await act(async () => {
      inGameButton.click()
      await Promise.resolve()
    })
    expect(setDurationDisplayModeSpy).toHaveBeenCalledWith('in_game')
    expect(inGameButton.getAttribute('aria-pressed')).toBe('true')
    expect(onSetError).toHaveBeenLastCalledWith('')

    // Failed toggle back to Calendar reverts selection to the last committed mode and reports the error.
    await act(async () => {
      calendarButton.click()
      await Promise.resolve()
    })
    expect(setDurationDisplayModeSpy).toHaveBeenCalledWith('calendar')
    expect(inGameButton.getAttribute('aria-pressed')).toBe('true')
    expect(calendarButton.getAttribute('aria-pressed')).toBe('false')
    expect(onSetError).toHaveBeenLastCalledWith(expect.stringContaining('save failed'))
  })
})
