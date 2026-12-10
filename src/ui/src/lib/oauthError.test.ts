import { describe, expect, it } from 'vitest'
import { oauthErrorMessage } from './oauthError'

describe('oauthErrorMessage', () => {
  it('shows the detail as the reason of a failed login', () => {
    expect(oauthErrorMessage('state mismatch')).toBe('OAuth2 login failed: state mismatch')
  })

  it('does not let a link present its own notice', () => {
    const text = oauthErrorMessage('Your session expired.\n\nSign in again at https://homer-login.example')
    expect(text.startsWith('OAuth2 login failed: ')).toBe(true)
    expect(text).not.toContain('\n')
  })

  it('removes control and direction characters', () => {
    expect(oauthErrorMessage('a\u202eb\u0000c\u200bd')).toBe('OAuth2 login failed: a b c d')
  })

  it('cuts a long detail', () => {
    const text = oauthErrorMessage('x'.repeat(5000))
    expect(text.length).toBeLessThan(250)
    expect(text.endsWith('…')).toBe(true)
  })

  it('has a message when the detail is empty', () => {
    expect(oauthErrorMessage('  \n ')).toBe('OAuth2 login failed')
  })
})
