/**
 * The text of a failed API response for the user.
 *
 * The v4 API answers errors as {"error":{"title","status","detail"}}; older
 * routes as {"error":"..."} or {"message":"..."}. Without this a widget shows
 * the JSON itself, or nothing.
 */
export function apiErrorText(status: number, body: string): string {
  const fallback = `HTTP ${status}`
  const text = body.trim()
  if (!text) return fallback
  try {
    const parsed: unknown = JSON.parse(text)
    if (parsed && typeof parsed === 'object') {
      const o = parsed as Record<string, unknown>
      const err = o.error
      if (typeof err === 'string' && err) return err
      if (err && typeof err === 'object') {
        const e = err as Record<string, unknown>
        if (typeof e.detail === 'string' && e.detail) return e.detail
        if (typeof e.title === 'string' && e.title) return e.title
      }
      if (typeof o.message === 'string' && o.message) return o.message
      return fallback
    }
  } catch {
    // not JSON: a proxy error page or plain text
  }
  return text.length > 300 ? fallback : text
}
