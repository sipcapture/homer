import { afterEach, describe, expect, it, vi } from 'vitest'

vi.mock('../api', () => ({ apiGet: vi.fn() }))

import { apiGet } from '../api'
import { AUTH_CHANGED_EVENT } from './authTokenStorage'
import { fetchRawSqlAllowed, forgetRawSqlAccess, rawSqlAllowedFromProfile } from './rawSqlAccess'

const mockedGet = vi.mocked(apiGet)

afterEach(() => {
  forgetRawSqlAccess()
  mockedGet.mockReset()
})

describe('rawSqlAllowedFromProfile', () => {
  it('reads the answer of the server', () => {
    expect(rawSqlAllowedFromProfile({ username: 'u', raw_sql: false })).toBe(false)
    expect(rawSqlAllowedFromProfile({ username: 'a', raw_sql: true })).toBe(true)
  })

  it('takes a server without the field for one that allows SQL', () => {
    expect(rawSqlAllowedFromProfile({ username: 'u' })).toBe(true)
    expect(rawSqlAllowedFromProfile({ raw_sql: 'false' })).toBe(true)
    expect(rawSqlAllowedFromProfile(null)).toBe(true)
  })
})

describe('fetchRawSqlAllowed', () => {
  it('forgets the answer when another account signs in', async () => {
    mockedGet.mockResolvedValue({ data: { raw_sql: false } })
    expect(await fetchRawSqlAllowed()).toBe(false)
    mockedGet.mockResolvedValue({ data: { raw_sql: true } })
    window.dispatchEvent(new Event(AUTH_CHANGED_EVENT))
    expect(await fetchRawSqlAllowed()).toBe(true)
  })

  it('asks the profile once for callers that ask together', async () => {
    mockedGet.mockResolvedValue({ data: { raw_sql: false } })
    const answers = await Promise.all([fetchRawSqlAllowed(), fetchRawSqlAllowed(), fetchRawSqlAllowed()])
    expect(answers).toEqual([false, false, false])
    expect(mockedGet).toHaveBeenCalledTimes(1)
    expect(mockedGet).toHaveBeenCalledWith('/me')
  })

  it('keeps the answer for a minute', async () => {
    mockedGet.mockResolvedValue({ data: { raw_sql: false } })
    await fetchRawSqlAllowed()
    await fetchRawSqlAllowed()
    expect(mockedGet).toHaveBeenCalledTimes(1)
    mockedGet.mockResolvedValue({ data: { raw_sql: true } })
    expect(await fetchRawSqlAllowed(Date.now() + 61_000)).toBe(true)
    expect(mockedGet).toHaveBeenCalledTimes(2)
  })

  it('offers the controls when the profile cannot be read, and asks again', async () => {
    mockedGet.mockRejectedValueOnce(new Error('offline'))
    expect(await fetchRawSqlAllowed()).toBe(true)
    mockedGet.mockResolvedValue({ data: { raw_sql: false } })
    expect(await fetchRawSqlAllowed()).toBe(false)
  })
})
