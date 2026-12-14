// Pure helpers for the persistent verbose-logs toggle. Kept free of any Nuxt
// import so the Node test harness can transpile and import this module directly.

export const VERBOSE_STORAGE_KEY = 'dagger_kubernetes_logs_verbose'

// parseVerboseQuery reads a ?verbose= value. Only '1'/'true' and '0'/'false'
// are meaningful (case-insensitive); anything else — a repeated param (array),
// an object, a number — is ignored so the storage default applies.
export function parseVerboseQuery(value: unknown): boolean | undefined {
  if (typeof value !== 'string') return undefined
  const normalized = value.toLowerCase()
  if (normalized === '1' || normalized === 'true') return true
  if (normalized === '0' || normalized === 'false') return false
  return undefined
}

// parseStoredVerbose reads the localStorage value. Only the '1'/'0' written by
// verboseQueryValue is understood; a hand-edited value falls back to the default.
export function parseStoredVerbose(value: string | null): boolean | undefined {
  if (value === '1') return true
  if (value === '0') return false
  return undefined
}

// resolveVerbosePreference applies the precedence: URL query > stored > off.
export function resolveVerbosePreference(query: unknown, stored: string | null): boolean {
  const fromQuery = parseVerboseQuery(query)
  if (fromQuery !== undefined) return fromQuery
  return parseStoredVerbose(stored) ?? false
}

export function verboseQueryValue(value: boolean): '1' | '0' {
  return value ? '1' : '0'
}
