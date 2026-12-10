const MAX_DETAIL = 200

/**
 * Text for the toast shown after a failed OAuth2 login. The detail comes from
 * the `oauth_error` query parameter, which anyone can put into a link to this
 * page, so it is shown as the reason of a failed login and never on its own.
 */
export function oauthErrorMessage(detail: string): string {
  const clean = detail
    // eslint-disable-next-line no-control-regex
    .replace(/[\u0000-\u001f\u007f-\u009f\u200b-\u200f\u2028-\u202e\u2066-\u2069]+/g, ' ')
    .replace(/\s+/g, ' ')
    .trim()
  if (!clean) return 'OAuth2 login failed'
  const short = clean.length > MAX_DETAIL ? `${clean.slice(0, MAX_DETAIL)}…` : clean
  return `OAuth2 login failed: ${short}`
}
