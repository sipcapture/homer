import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import ProfilePanel from './ProfilePanel'
import { DetailsTabProvider } from '@/components/details-tab/details-tab-provider'

const apiPatch = vi.fn()
vi.mock('../api', () => ({
  apiPatch: (...args: unknown[]) => apiPatch(...args),
}))

vi.mock('@/components/locale/locale-provider', () => ({
  useLocale: () => ({
    locale: 'en-001',
    setLocale: vi.fn(),
    resolved: 'en-001',
    auto: 'en-US',
  }),
}))

describe('ProfilePanel locale selector', () => {
  it('keeps an unknown stored locale selectable', () => {
    render(
      <DetailsTabProvider>
        <ProfilePanel me={null} />
      </DetailsTabProvider>,
    )
    expect(screen.getByRole('combobox', { name: 'Locale' })).toHaveTextContent('· en-001')
  })
})

describe('ProfilePanel credentials', () => {
  beforeEach(() => {
    apiPatch.mockReset()
    apiPatch.mockResolvedValue({})
  })

  const renderPanel = () =>
    render(
      <DetailsTabProvider>
        <ProfilePanel me={{ username: 'bob', email: 'bob@example.com' }} />
      </DetailsTabProvider>,
    )

  it('does not send a password change without the current password', async () => {
    renderPanel()
    fireEvent.change(screen.getByLabelText('New password'), { target: { value: 'second password' } })
    fireEvent.click(screen.getByRole('button', { name: /save profile/i }))

    expect(await screen.findByText(/enter your current password/i)).toBeInTheDocument()
    expect(apiPatch).not.toHaveBeenCalled()
  })

  it('sends the current password with the new one, and not the unchanged email', async () => {
    renderPanel()
    fireEvent.change(screen.getByLabelText('New password'), { target: { value: 'second password' } })
    fireEvent.change(screen.getByLabelText('Current password'), { target: { value: 'first password' } })
    fireEvent.click(screen.getByRole('button', { name: /save profile/i }))

    await waitFor(() => expect(apiPatch).toHaveBeenCalledTimes(1))
    expect(apiPatch).toHaveBeenCalledWith('/me', {
      password: 'second password',
      current_password: 'first password',
    })
  })
})
