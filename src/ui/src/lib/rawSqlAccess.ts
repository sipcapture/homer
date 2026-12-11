import { useEffect, useState } from 'react'
import { apiGet } from '../api'
import { AUTH_CHANGED_EVENT } from './authTokenStorage'

/**
 * Whether the signed-in account may send SQL of its own.
 *
 * The coordinator answers this in GET /me as `raw_sql` (coordinator.raw_sql).
 * The UI uses it to leave out what the server would refuse: the SQL tab of
 * the search, and the widgets that work only by sending SQL. The server
 * decides; this only keeps a user from being offered a control that answers
 * with a refusal.
 */

const TTL_MS = 60_000

let cached: { value: boolean; at: number } | null = null
let pending: Promise<boolean> | null = null

/** A server that does not send the field is older than the setting: allowed. */
export function rawSqlAllowedFromProfile(profile: unknown): boolean {
  if (!profile || typeof profile !== 'object') return true
  const value = (profile as Record<string, unknown>).raw_sql
  return typeof value === 'boolean' ? value : true
}

export function fetchRawSqlAllowed(now: number = Date.now()): Promise<boolean> {
  if (cached && now - cached.at < TTL_MS) return Promise.resolve(cached.value)
  if (!pending) {
    pending = apiGet<{ data?: unknown }>('/me')
      .then((body) => {
        const value = rawSqlAllowedFromProfile(body?.data)
        cached = { value, at: Date.now() }
        return value
      })
      // The profile could not be read: offer the controls, the server refuses
      // what is not allowed.
      .catch(() => true)
      .finally(() => {
        pending = null
      })
  }
  return pending
}

/** For tests, and for a change of the signed-in account. */
export function forgetRawSqlAccess(): void {
  cached = null
  pending = null
}

// The answer belongs to an account. Without this, an administrator who signs
// in after a user in the same tab would get the user's answer for a minute.
if (typeof window !== 'undefined') {
  window.addEventListener(AUTH_CHANGED_EVENT, forgetRawSqlAccess)
}

/**
 * `true` until the profile says otherwise, so an administrator sees no
 * flicker; a user sees the SQL controls go away once the profile is read.
 */
export function useRawSqlAllowed(): boolean {
  const [allowed, setAllowed] = useState<boolean>(() => cached?.value ?? true)
  useEffect(() => {
    let live = true
    const read = () => {
      fetchRawSqlAllowed().then((value) => {
        if (live) setAllowed(value)
      })
    }
    read()
    // A new session is asked about. The end of one is not: the profile would
    // answer 401, and the 401 handler ends the session again.
    const onAuthChange = (e: Event) => {
      if ((e as CustomEvent).detail === 'in') read()
      else setAllowed(true)
    }
    window.addEventListener(AUTH_CHANGED_EVENT, onAuthChange)
    return () => {
      live = false
      window.removeEventListener(AUTH_CHANGED_EVENT, onAuthChange)
    }
  }, [])
  return allowed
}
