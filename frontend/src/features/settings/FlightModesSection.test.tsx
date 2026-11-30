// @vitest-environment happy-dom
import { act, createElement } from 'react'
import { describe, expect, it, vi } from 'vitest'
import { app, modes } from '../../api/models'
import { mountTestRoot, setFormControlValue } from '../../test/render'
import { installWailsAppMock } from '../../test/wailsMock'
import { FlightModesSection } from './FlightModesSection'

describe('FlightModesSection delete confirmation', () => {
  it('loads expedition usage breakdown before confirming custom mode deletion', async () => {
    const { spies } = installWailsAppMock({
      GetModeUsage: async () => [
        modes.ExpeditionUsage.createFrom({
          expeditionId: 11,
          expeditionName: 'Colonia Express',
          status: 'active',
          legCount: 4,
          isActiveMode: true,
        }),
        modes.ExpeditionUsage.createFrom({
          expeditionId: 12,
          expeditionName: 'Beagle Survey',
          status: 'completed',
          legCount: 1,
          isActiveMode: false,
        }),
      ],
      DeleteMode: async () => {},
    })

    const modesState = app.ModesState.createFrom({
      modes: [
        { id: 1, name: 'Travel', description: '', color: '#FF7100', isDefault: true, sortOrder: 0 },
        { id: 9, name: 'Buckyball', description: 'Sprint', color: '#00E5A3', isDefault: false, sortOrder: 3 },
      ],
    })

    const mounted = mountTestRoot(
      createElement(FlightModesSection, {
        modesState,
        onSetError: () => {},
      }),
    )

    const deleteButton = mounted.container.querySelector(
      'button[title="Delete Buckyball"]',
    ) as HTMLButtonElement
    await act(async () => {
      deleteButton.click()
      await Promise.resolve()
    })

    expect(spies.GetModeUsage).toHaveBeenCalledWith(9)
    expect(spies.DeleteMode).not.toHaveBeenCalled()
    expect(mounted.container.textContent).toContain('Delete Flight Mode')
    expect(mounted.container.textContent).toContain('Colonia Express')
    expect(mounted.container.textContent).toContain('4 legs')
    expect(mounted.container.textContent).toContain('ACTIVE MODE')
    expect(mounted.container.textContent).toContain('Beagle Survey')
    expect(mounted.container.textContent).toContain('1 leg')
    expect(mounted.container.textContent).toContain(
      'reassign all affected legs and expedition active modes back to Travel',
    )

    const confirmButton = mounted.findButtonByText('DELETE FLIGHT MODE', { exact: true })
    await act(async () => {
      confirmButton.click()
      await Promise.resolve()
    })

    expect(spies.DeleteMode).toHaveBeenCalledWith(9)
  })

  it('resolves dynamic fallback name when deleting Travel, disables deleting the last mode, and restores defaults after confirmation', async () => {
    const { spies } = installWailsAppMock({
      GetModeUsage: async () => [
        modes.ExpeditionUsage.createFrom({
          expeditionId: 21,
          expeditionName: 'Bubble Sprint',
          status: 'active',
          legCount: 2,
          isActiveMode: true,
        }),
      ],
      DeleteMode: async () => {},
      RestoreDefaultModes: async () => {},
      UpdateMode: async () => {},
    })

    const multiModeState = app.ModesState.createFrom({
      modes: [
        { id: 1, name: 'Exploration', description: '', color: '#00E5A3', isDefault: true, sortOrder: 0 },
        { id: 3, name: 'Travel', description: '', color: '#FF7100', isDefault: true, sortOrder: 2 },
      ],
    })

    const mounted = mountTestRoot(
      createElement(FlightModesSection, {
        modesState: multiModeState,
        onSetError: () => {},
      }),
    )

    const deleteTravelButton = mounted.container.querySelector(
      'button[title="Delete Travel"]',
    ) as HTMLButtonElement
    await act(async () => {
      deleteTravelButton.click()
      await Promise.resolve()
    })

    expect(spies.GetModeUsage).toHaveBeenCalledWith(3)
    expect(mounted.container.textContent).toContain(
      'reassign all affected legs and expedition active modes back to Exploration',
    )

    const cancelDeleteButton = mounted.findButtonByText('CANCEL', { exact: true })
    act(() => {
      cancelDeleteButton.click()
    })

    // Stage a pending built-in colour change, then confirm Restore Defaults and verify the pending update is cancelled.
    const explorationColorInput = mounted.container.querySelector(
      'input[title="Change colour for Exploration"]',
    ) as HTMLInputElement
    act(() => {
      setFormControlValue(explorationColorInput, '#112233')
    })

    const restoreTrigger = mounted.findButtonByText('RESTORE DEFAULTS', { exact: true })
    act(() => {
      restoreTrigger.click()
    })
    expect(mounted.container.textContent).toContain('Restore Default Flight Modes')

    const confirmRestoreButtons = Array.from(mounted.container.querySelectorAll('button')).filter(
      (button) => button.textContent?.trim() === 'RESTORE DEFAULTS',
    )
    const confirmRestoreButton = confirmRestoreButtons[confirmRestoreButtons.length - 1]
    await act(async () => {
      confirmRestoreButton.click()
      await Promise.resolve()
    })

    expect(spies.RestoreDefaultModes).toHaveBeenCalledTimes(1)
    expect(spies.UpdateMode).not.toHaveBeenCalled()

    // Re-render with a single surviving mode and verify its Delete button is disabled.
    const singleModeState = app.ModesState.createFrom({
      modes: [
        { id: 1, name: 'Exploration', description: '', color: '#00E5A3', isDefault: true, sortOrder: 0 },
      ],
    })
    mounted.rerender(
      createElement(FlightModesSection, {
        modesState: singleModeState,
        onSetError: () => {},
      }),
    )
    const disabledDeleteButton = mounted.container.querySelector(
      'button[title="At least one flight mode must remain"]',
    ) as HTMLButtonElement
    expect(disabledDeleteButton).not.toBeNull()
    expect(disabledDeleteButton.disabled).toBe(true)
  })

  it('flushes pending debounced color updates on unmount without invoking onSetError after unmount', async () => {
    let rejectColorUpdate!: (reason: Error) => void
    const { spies } = installWailsAppMock({
      UpdateMode: () =>
        new Promise<void>((_, reject) => {
          rejectColorUpdate = reject
        }),
    })

    const onSetError = vi.fn()
    const modesState = app.ModesState.createFrom({
      modes: [
        { id: 1, name: 'Travel', description: 'Fast transit', color: '#FF7100', isDefault: true, sortOrder: 0 },
      ],
    })

    const mounted = mountTestRoot(
      createElement(FlightModesSection, { modesState, onSetError }),
    )

    const colorInput = mounted.container.querySelector('input[type="color"]') as HTMLInputElement
    act(() => {
      setFormControlValue(colorInput, '#00e5a3')
    })

    expect(spies.UpdateMode).not.toHaveBeenCalled()

    mounted.unmount()

    expect(spies.UpdateMode).toHaveBeenCalledWith(1, 'Travel', 'Fast transit', '#00e5a3')
    expect(onSetError).not.toHaveBeenCalled()

    await act(async () => {
      rejectColorUpdate(new Error('database closed'))
      await Promise.resolve()
    })

    expect(onSetError).not.toHaveBeenCalled()
  })
})
