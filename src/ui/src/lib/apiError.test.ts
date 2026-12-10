import { describe, expect, it } from 'vitest'
import { apiErrorText } from './apiError'

describe('apiErrorText', () => {
  it('reads the detail of a v4 error', () => {
    const body =
      '{"error":{"type":"https://api.homer/errors/forbidden","title":"Forbidden","status":403,"detail":"Raw SQL is available to administrators only (coordinator.raw_sql)"}}'
    expect(apiErrorText(403, body)).toBe('Raw SQL is available to administrators only (coordinator.raw_sql)')
  })

  it('reads the older shapes', () => {
    expect(apiErrorText(400, '{"success":false,"error":"bad"}')).toBe('bad')
    expect(apiErrorText(400, '{"message":"worse"}')).toBe('worse')
    expect(apiErrorText(400, '{"error":{"title":"Bad Request"}}')).toBe('Bad Request')
  })

  it('falls back to the status', () => {
    expect(apiErrorText(502, '')).toBe('HTTP 502')
    expect(apiErrorText(500, '{}')).toBe('HTTP 500')
    expect(apiErrorText(502, '<html>' + 'x'.repeat(400) + '</html>')).toBe('HTTP 502')
    expect(apiErrorText(500, 'plain text')).toBe('plain text')
  })
})
