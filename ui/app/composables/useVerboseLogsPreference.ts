import { ref, watch, type Ref } from 'vue'
import { VERBOSE_STORAGE_KEY, resolveVerbosePreference, verboseQueryValue } from '~/utils/logVerbosePreference'

// readStoredVerbose tolerates storage being unavailable (private mode, disabled
// cookies): a missing preference just means "not set".
function readStoredVerbose(): string | null {
  if (typeof window === 'undefined') return null
  try {
    return window.localStorage.getItem(VERBOSE_STORAGE_KEY)
  } catch {
    return null
  }
}

function persistVerbose(value: string): void {
  if (typeof window === 'undefined') return
  try {
    window.localStorage.setItem(VERBOSE_STORAGE_KEY, value)
  } catch {
    // Write failed (quota, private mode): the toggle still works for this session.
  }
}

// VerbosePreferenceDeps is the browser surface the preference touches, injected
// so the behaviour can be exercised without Nuxt or a DOM.
export interface VerbosePreferenceDeps {
  getQuery: () => Record<string, unknown>
  replace: (location: { query: Record<string, unknown> }) => unknown
  readStorage: () => string | null
  writeStorage: (value: string) => void
}

export interface VerbosePreference {
  verbose: Ref<boolean>
  setVerbose: (value: boolean) => void
  syncFromQuery: (value: unknown) => boolean
}

// createVerboseLogsPreference is the Nuxt-free core of the verbose toggle.
// Precedence is ?verbose= in the URL, then the stored preference, then off.
// Only an explicit toggle writes storage, so following a deep link never
// rewrites the default.
export function createVerboseLogsPreference(deps: VerbosePreferenceDeps): VerbosePreference {
  const verbose = ref(resolveVerbosePreference(deps.getQuery().verbose, deps.readStorage()))

  function setVerbose(value: boolean) {
    verbose.value = value
    deps.writeStorage(verboseQueryValue(value))
    void deps.replace({ query: { ...deps.getQuery(), verbose: verboseQueryValue(value) } })
  }

  // syncFromQuery applies a URL-driven change (back/forward, an in-app link).
  // Returns whether the value actually changed so the caller can refetch only
  // on a real change; the echo of our own replace resolves to the current value
  // and reports false.
  function syncFromQuery(value: unknown): boolean {
    const next = resolveVerbosePreference(value, deps.readStorage())
    if (next === verbose.value) return false
    verbose.value = next
    return true
  }

  return { verbose, setVerbose, syncFromQuery }
}

// useVerboseLogsPreference binds the preference to Nuxt's route and storage.
export function useVerboseLogsPreference(): Pick<VerbosePreference, 'verbose' | 'setVerbose'> {
  const route = useRoute()
  const router = useRouter()
  const { verbose, setVerbose, syncFromQuery } = createVerboseLogsPreference({
    getQuery: () => route.query,
    // route.query values are strings (or string arrays); the router accepts both.
    replace: (location) => router.replace({ query: location.query as Record<string, string | null | undefined> }),
    readStorage: readStoredVerbose,
    writeStorage: persistVerbose,
  })

  watch(
    () => route.query.verbose,
    (value) => {
      syncFromQuery(value)
    },
  )

  return { verbose, setVerbose }
}
