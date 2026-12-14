import { ref, watch } from 'vue'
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

function persistVerbose(value: boolean): void {
  if (typeof window === 'undefined') return
  try {
    window.localStorage.setItem(VERBOSE_STORAGE_KEY, verboseQueryValue(value))
  } catch {
    // Write failed (quota, private mode): the toggle still works for this session.
  }
}

// useVerboseLogsPreference persists the verbose-logs toggle. Precedence is
// ?verbose= in the URL, then the stored preference, then off. Only an explicit
// toggle writes storage, so following a deep link never rewrites the default.
export function useVerboseLogsPreference() {
  const route = useRoute()
  const router = useRouter()
  const verbose = ref(resolveVerbosePreference(route.query.verbose, readStoredVerbose()))

  function setVerbose(value: boolean) {
    verbose.value = value
    persistVerbose(value)
    void router.replace({ query: { ...route.query, verbose: verboseQueryValue(value) } })
  }

  // Back/forward keeps the toggle in sync with the URL. The equality guard skips
  // the echo of our own router.replace, so a toggle fetches logs only once.
  watch(
    () => route.query.verbose,
    (value) => {
      const next = resolveVerbosePreference(value, readStoredVerbose())
      if (next === verbose.value) return
      verbose.value = next
    },
  )

  return { verbose, setVerbose }
}
