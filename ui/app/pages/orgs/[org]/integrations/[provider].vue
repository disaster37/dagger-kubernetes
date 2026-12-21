<template>
  <div class="mx-auto max-w-4xl space-y-4">
    <div>
      <h1 class="mb-2 text-2xl font-semibold capitalize">{{ provider }} integration</h1>
      <p class="text-[13px] text-muted">Connect {{ org }} to a {{ provider }} repository.</p>
    </div>
    <UAlert v-if="error" color="error" variant="soft" :description="error" />
    <UAlert v-if="ownersError" color="warning" variant="soft" :description="ownersError" />
    <UAlert v-if="notice" color="success" variant="soft" :description="notice" />

    <template v-if="provider === 'github'">
      <UCard>
        <template #header>
          <div class="flex items-center justify-between gap-2">
            <h2 class="font-semibold">Your GitHub identity</h2>
            <UBadge v-if="connection?.connected" color="success" variant="soft">connected</UBadge>
          </div>
        </template>
        <div v-if="connection?.connected" class="flex flex-wrap items-center justify-between gap-3 text-[13px]">
          <div>
            <p class="font-semibold">@{{ connection.connection?.github_login }}</p>
            <p class="text-muted">{{ connection.connection?.base_url }}</p>
            <div class="mt-1 flex flex-wrap gap-1">
              <UBadge v-for="scope in connection.connection?.scopes ?? []" :key="scope" color="neutral" variant="soft">{{ scope }}</UBadge>
            </div>
          </div>
          <UButton size="xs" color="error" variant="soft" @click="disconnectIdentity">Disconnect</UButton>
        </div>
        <div v-else class="space-y-4">
          <UAlert
            v-if="!connection?.oauth_enabled && !connection?.device_flow_enabled"
            color="warning"
            variant="soft"
            description="No GitHub sign-in is configured on this deployment. Use a personal access token to link repositories. An administrator can enable one-click linking with a GitHub OAuth App client_id."
          />
          <div class="flex flex-wrap gap-2">
            <UButton v-if="connection?.oauth_enabled" :loading="oauthStarting" @click="startOAuth">Connect via GitHub OAuth</UButton>
            <UButton v-if="connection?.device_flow_enabled" variant="soft" :loading="deviceStarting" @click="startDeviceFlow">
              Connect via Device Code
            </UButton>
          </div>
          <form class="flex flex-wrap items-end gap-2" @submit.prevent="connectPAT">
            <UFormField label="Personal access token" class="min-w-64 flex-1">
              <UInput v-model="patToken" type="password" class="w-full" autocomplete="off" />
            </UFormField>
            <UButton type="submit" variant="soft" :loading="patLoading">Link with PAT</UButton>
          </form>
        </div>
      </UCard>

      <UCard>
        <template #header><h2 class="font-semibold">Connected organization accounts</h2></template>
        <div v-for="acct in accounts" :key="acct.id" class="mb-2 flex flex-wrap items-center justify-between gap-2 rounded border border-default p-2">
          <div class="text-[13px]">
            <p class="font-semibold">@{{ acct.owner }}</p>
            <p class="text-muted">{{ acct.owner_type }} · {{ acct.base_url }}</p>
          </div>
          <UButton size="xs" color="error" variant="soft" @click="disconnectAccount(acct)">Disconnect</UButton>
        </div>
        <UEmpty v-if="!accounts.length" icon="i-lucide-users" title="No organization accounts" description="Connect a GitHub owner above." />
        <form class="mt-4 flex flex-wrap items-end gap-2" @submit.prevent="connectAccount">
          <UFormField label="GitHub owner (user or org)" class="min-w-56 flex-1">
            <UInput v-model="accountOwner" class="w-full" placeholder="acme" />
          </UFormField>
          <UFormField label="PAT (optional when linked above)" class="min-w-56 flex-1">
            <UInput v-model="accountToken" type="password" class="w-full" autocomplete="off" />
          </UFormField>
          <UButton type="submit" :loading="accountLoading">Connect owner</UButton>
        </form>
        <div v-if="owners.length" class="mt-2 flex flex-wrap gap-1">
          <UButton v-for="owner in owners" :key="owner.login" size="xs" variant="soft" @click="accountOwner = owner.login">
            @{{ owner.login }}
          </UButton>
        </div>
      </UCard>

      <UCard>
        <template #header><h2 class="font-semibold">Repositories & check triggers</h2></template>
        <div class="mb-3 flex flex-wrap items-end gap-2">
          <UFormField label="Account" class="min-w-48">
            <select v-model="selectedAccountID" class="rounded border border-default bg-default px-2 py-1 text-[13px]" @change="loadRepositories">
              <option value="">Select an account</option>
              <option v-for="acct in accounts" :key="acct.id" :value="acct.id">@{{ acct.owner }}</option>
            </select>
          </UFormField>
          <UFormField label="Filter owner" class="min-w-40"><UInput v-model="ownerFilter" class="w-full" /></UFormField>
          <UFormField label="Search" class="min-w-48"><UInput v-model="search" class="w-full" /></UFormField>
          <UButton variant="soft" :loading="reposLoading" @click="loadRepositories">Search</UButton>
          <UCheckbox v-model="showEnabledOnly" label="Only show enabled checks" />
        </div>
        <div v-for="repo in visibleRepositories" :key="repo.repository" class="mb-2 rounded border border-default p-2 text-[13px]">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div>
              <p class="font-semibold">{{ repo.full_name }}</p>
              <div class="mt-1 flex flex-wrap gap-1">
                <UBadge v-if="repo.private" color="neutral" variant="soft">private</UBadge>
                <UBadge v-if="repo.archived" color="warning" variant="soft">archived</UBadge>
                <UBadge v-if="!repo.admin_perm" color="warning" variant="soft">missing repo admin</UBadge>
                <UBadge v-if="repo.selected" color="success" variant="soft">claimed</UBadge>
                <UBadge v-else-if="repo.claimed_by_org_name" color="error" variant="soft">claimed by {{ repo.claimed_by_org_name }}</UBadge>
              </div>
            </div>
            <div class="flex gap-1">
              <UButton v-if="!repo.selected && repo.eligible" size="xs" :loading="repoAction === repo.repository" @click="enableRepo(repo)">
                Enable
              </UButton>
              <UButton v-if="repo.selected" size="xs" color="error" variant="soft" @click="releaseRepo(repo)">Release</UButton>
            </div>
          </div>
          <div v-if="repo.selected" class="mt-2 flex flex-wrap gap-4">
            <UCheckbox
              :model-value="triggers[repo.repository]?.defaultBranch ?? true"
              label="Default branch"
              @update:model-value="(v: boolean | 'indeterminate') => toggleRepo(repo, 'defaultBranch', v === true)"
            />
            <UCheckbox
              :model-value="triggers[repo.repository]?.pullRequest ?? true"
              label="Pull requests"
              @update:model-value="(v: boolean | 'indeterminate') => toggleRepo(repo, 'pullRequest', v === true)"
            />
            <UCheckbox
              :model-value="triggers[repo.repository]?.branchPush ?? false"
              label="Branch pushes"
              @update:model-value="(v: boolean | 'indeterminate') => toggleRepo(repo, 'branchPush', v === true)"
            />
          </div>
          <!-- Issue #91 D1: per-repo enrollment mode selector. -->
          <div v-if="repo.selected" class="mt-2 flex flex-wrap items-center gap-2">
            <label class="text-sm">Enrollment mode:</label>
            <USelect
              :model-value="enrollmentModes[repo.repository] ?? 'checks'"
              :items="enrollmentModeOptions"
              size="xs"
              @update:model-value="(v: string) => setEnrollmentMode(repo, v)"
            />
          </div>
          <!-- Issue #91 use case 3: telemetry provisioning controls, shown
               only when the repo is in telemetry mode. -->
          <div v-if="repo.selected && (enrollmentModes[repo.repository] ?? 'checks') === 'telemetry'" class="mt-2 rounded border border-default p-2">
            <div class="flex flex-wrap items-center gap-2">
              <UBadge v-if="telemetryStatus[repo.repository]?.provisioned_at" color="success" variant="soft">
                provisioned {{ formatTelemetryDate(telemetryStatus[repo.repository]?.provisioned_at) }}
              </UBadge>
              <UBadge v-else color="warning" variant="soft">not provisioned</UBadge>
              <UButton
                size="xs"
                :loading="repoAction === `telemetry-prov-${repo.repository}`"
                @click="provisionRepoTelemetry(repo)"
              >
                {{ telemetryStatus[repo.repository]?.provisioned_at ? 'Re-provision' : 'Provision GitHub secrets' }}
              </UButton>
              <UButton
                v-if="telemetryStatus[repo.repository]?.provisioned_at"
                size="xs"
                color="error"
                variant="soft"
                :loading="repoAction === `telemetry-deprov-${repo.repository}`"
                @click="deprovisionRepoTelemetry(repo)"
              >
                Deprovision
              </UButton>
              <UButton
                size="xs"
                variant="soft"
                :loading="repoAction === `telemetry-snippet-${repo.repository}`"
                @click="showTelemetrySnippet(repo)"
              >
                Workflow snippet
              </UButton>
            </div>
            <p v-if="telemetryStatus[repo.repository]?.last_error" class="mt-1 text-error">
              Last error: {{ telemetryStatus[repo.repository]?.last_error }}
            </p>
            <p class="mt-1 text-muted">
              Provisions <code>DAGGER_KUBERNETES_TOKEN</code> (secret) and
              <code>DAGGER_KUBERNETES_URL</code> / <code>DAGGER_KUBERNETES_ORG</code> (variables)
              on the GitHub repo so a GitHub Actions runner sends traces here. Requires a forge
              token with Actions secrets/variables write permission.
            </p>
          </div>
          <p v-if="repo.selected && repo.webhook_url" class="mt-2 text-muted">
            Webhook URL: <code class="select-all break-all">{{ repo.webhook_url }}</code>
          </p>
        </div>
        <UEmpty
          v-if="!reposLoading && !visibleRepositories.length"
          icon="i-lucide-git-branch"
          title="No repositories"
          :description="showEnabledOnly && repositories.length ? 'No repository currently has checks enabled.' : 'Select an account and search.'"
        />
      </UCard>

      <UCard>
        <template #header>
          <div class="flex flex-wrap items-center justify-between gap-2">
            <h2 class="font-semibold">Webhook bridge</h2>
            <UBadge v-if="webhook?.secret_exists" color="success" variant="soft">secret configured (hidden)</UBadge>
            <UBadge v-else color="warning" variant="soft">no secret</UBadge>
          </div>
        </template>
        <div class="space-y-3 text-[13px]">
          <UAlert
            v-if="webhook?.bridge_url && !webhook?.secret_exists"
            color="warning"
            variant="soft"
            description="Generate the webhook secret before enabling repositories. Enabling a repository fails until the secret exists."
          />
          <template v-if="webhook?.bridge_url">
            <p>
              Every repository webhook of this org is registered at
              <code class="select-all break-all">{{ webhook.resolved_channel }}</code>
              and signed with this org's webhook secret.
            </p>
            <dl class="grid grid-cols-[max-content_1fr] gap-x-3 gap-y-1">
              <dt class="text-muted">Channel template</dt>
              <dd><code class="select-all break-all">{{ webhook.channel_template }}</code></dd>
              <dt class="text-muted">Resolved channel</dt>
              <dd><code class="select-all break-all">{{ webhook.resolved_channel }}</code></dd>
              <dt class="text-muted">Allowed placeholders</dt>
              <dd class="flex flex-wrap gap-1">
                <code v-for="p in webhook.placeholders ?? []" :key="p" class="rounded bg-elevated px-1">{{ p }}</code>
              </dd>
            </dl>
            <p class="text-muted">
              Point a gohookbridge client at channel
              <code class="select-all break-all">{{ webhook.resolved_channel }}</code> and target
              <code class="select-all break-all">{{ webhookTarget }}</code>.
            </p>
          </template>
          <p v-else class="text-muted">
            Webhook bridge not configured (forge.github.webhook_bridge.url). Per-repository webhooks
            are registered instead.
          </p>
          <div class="flex flex-wrap items-center gap-2">
            <UButton
              size="sm"
              variant="soft"
              :loading="webhookGenerating"
              :disabled="!webhook?.bridge_url"
              @click="rotateWebhookSecret"
            >
              {{ webhook?.secret_exists ? 'Rotate secret' : 'Generate secret' }}
            </UButton>
            <span class="text-muted">Paste the value into the bridge; it is shown once.</span>
          </div>
          <UAlert v-if="webhookSecret" color="warning" variant="soft" title="Copy this secret now">
            <template #description>
              <div class="flex flex-wrap items-center gap-2">
                <code class="select-all break-all">{{ webhookSecret }}</code>
                <UButton size="xs" variant="soft" icon="i-lucide-copy" @click="copyWebhookSecret">Copy</UButton>
              </div>
              <p v-if="webhookCopyState" class="mt-1">{{ webhookCopyState }}</p>
            </template>
          </UAlert>
        </div>
      </UCard>
    </template>

    <UCard>
      <template #header><h2 class="font-semibold">Existing per-repo integrations</h2></template>
      <div v-for="src in sources" :key="src.id" class="mb-2 flex flex-wrap items-center justify-between gap-2 rounded border border-default p-2">
        <div class="text-[13px]">
          <p class="font-semibold">{{ src.repo }}</p>
          <p class="text-muted">webhook: <code>/v1/webhooks/{{ src.provider }}/{{ src.id }}</code></p>
          <p v-if="src.app_id" class="text-muted">app id: {{ src.app_id }} · installation: {{ src.installation_id }}</p>
        </div>
        <UButton size="xs" color="error" variant="soft" @click="remove(src.id)">Delete</UButton>
      </div>
      <UEmpty v-if="!sources.length" icon="i-lucide-plug" title="No integrations" description="Add one below." />
    </UCard>

    <UCard>
      <template #header><h2 class="font-semibold">Add manual integration</h2></template>
      <form class="space-y-4" @submit.prevent="save">
        <UFormField label="Repository (owner/repo)"><UInput v-model="repo" class="w-full" /></UFormField>
        <UFormField label="API base URL (optional)"><UInput v-model="baseUrl" class="w-full" placeholder="https://api.github.com" /></UFormField>
        <UFormField label="Access token"><UInput v-model="token" type="password" class="w-full" autocomplete="off" /></UFormField>
        <UFormField label="Webhook secret" help="Auto-generated if empty."><UInput v-model="secret" type="password" class="w-full" placeholder="auto-generated" /></UFormField>
        <div v-if="provider === 'github'" class="grid gap-3 md:grid-cols-2">
          <UFormField label="GitHub App ID (optional)"><UInput v-model="appID" class="w-full" /></UFormField>
          <UFormField label="Installation ID (optional)"><UInput v-model="installationID" class="w-full" /></UFormField>
        </div>
        <UButton type="submit" :loading="loading">Save integration</UButton>
      </form>
    </UCard>

    <!-- Issue #91 use case 3: generated GHA workflow snippet modal. -->
    <UModal v-model:open="telemetrySnippetOpen" :title="`Telemetry workflow — ${telemetrySnippetRepo}`">
      <template #body>
        <div class="space-y-3 text-[13px]">
          <p class="text-muted">
            Commit this as <code>.github/workflows/dagger-telemetry.yaml</code> in
            {{ telemetrySnippetRepo }}. Replace <code>&lt;pipeline-target&gt;</code> with your
            module's target.
          </p>
          <pre class="max-h-96 overflow-auto rounded border border-default bg-elevated p-3 text-xs"><code>{{ telemetrySnippet }}</code></pre>
        </div>
      </template>
      <template #footer>
        <div class="flex justify-end gap-2">
          <UButton
            size="sm"
            variant="soft"
            icon="i-lucide-copy"
            @click="copyTelemetrySnippet"
          >
            Copy
          </UButton>
          <UButton color="neutral" variant="outline" @click="telemetrySnippetOpen = false">Close</UButton>
        </div>
      </template>
    </UModal>

    <UModal v-model:open="deviceModalOpen" title="Authorize GitHub device" @update:open="onDeviceModalOpen">      <template #body>
        <div v-if="device" class="space-y-4 text-[13px]">
          <p class="text-muted">Enter this code on GitHub to authorize {{ org }}:</p>
          <div class="flex flex-wrap items-center gap-2">
            <code class="select-all rounded border border-default bg-elevated px-4 py-3 font-mono text-2xl font-semibold tracking-[0.3em]">{{ device.user_code }}</code>
            <UButton size="sm" variant="soft" icon="i-lucide-copy" @click="copyCode">Copy</UButton>
          </div>
          <p v-if="copyState" class="text-muted">{{ copyState }}</p>
          <UButton :to="device.verification_uri" target="_blank" rel="noopener noreferrer" variant="soft" icon="i-lucide-external-link">
            Open {{ device.verification_uri }}
          </UButton>
          <p v-if="deviceExpired" class="text-error">Code expired — start again.</p>
          <p v-else class="flex items-center gap-2 text-muted">
            <UIcon name="i-lucide-loader-circle" class="size-4 animate-spin" />
            <span>{{ deviceStatus || 'Waiting for authorization…' }}</span>
            <span class="tabular-nums">({{ countdownLabel }})</span>
          </p>
        </div>
        <div v-else class="space-y-4 text-[13px]">
          <p class="text-muted">Device authorization is unavailable on this deployment.</p>
          <div class="flex justify-end">
            <UButton color="neutral" variant="outline" @click="cancelDeviceFlow">Close</UButton>
          </div>
        </div>
      </template>
      <template #footer>
        <div class="flex justify-end gap-2">
          <UButton v-if="deviceExpired" @click="startDeviceFlow">Start again</UButton>
          <UButton color="neutral" variant="outline" @click="cancelDeviceFlow">Cancel</UButton>
        </div>
      </template>
    </UModal>
  </div>
</template>

<script setup lang="ts">
import {
  connectGitHubPAT,
  createForgeSource,
  createOrgGitHubAccount,
  deprovisionTelemetry,
  deleteForgeSource,
  deleteOrgGitHubAccount,
  deleteOrgGitHubRepoClaim,
  disconnectGitHub,
  enableOrgGitHubSources,
  fetchGitHubDefaults,
  fetchOrgRepoSettings,
  generateOrgGitHubWebhookSecret,
  getGitHubConnection,
  getOrgGitHubWebhook,
  getTelemetryStatus,
  getTelemetryWorkflowSnippet,
  listForgeSources,
  listGitHubOwners,
  listOrgGitHubAccounts,
  listOrgGitHubRepositories,
  pollGitHubDeviceFlow,
  provisionTelemetry,
  startGitHubDeviceFlow,
  startOrgGitHubOAuth,
  updateOrgGitHubRepoSettings,
} from '~/api/client'
import type {
  ForgeSource,
  GitHubAccountSource,
  GitHubConnectionState,
  GitHubDeviceFlowStart,
  GitHubOwner,
  GitHubRepoDefaults,
  GitHubWebhookState,
  SourceRepositoryItem,
  TelemetryProvisioningStatus,
} from '~/api/types'

const route = useRoute()
const org = computed(() => String(route.params.org))
const provider = computed(() => String(route.params.provider))
const sources = ref<ForgeSource[]>([])
const connection = ref<GitHubConnectionState | null>(null)
const accounts = ref<GitHubAccountSource[]>([])
const owners = ref<GitHubOwner[]>([])
const repositories = ref<SourceRepositoryItem[]>([])
const triggers = reactive<Record<string, { defaultBranch: boolean; pullRequest: boolean; branchPush: boolean }>>({})
// Issue #91 D1: per-repo enrollment mode + telemetry provisioning status.
const enrollmentModes = reactive<Record<string, string>>({})
const telemetryStatus = reactive<Record<string, TelemetryProvisioningStatus>>({})
const telemetrySnippet = ref('')
const telemetrySnippetRepo = ref('')
const telemetrySnippetOpen = ref(false)

const enrollmentModeOptions = [
  { label: 'Checks', value: 'checks' },
  { label: 'Workflows', value: 'workflows' },
  { label: 'Telemetry only', value: 'telemetry' },
]

const patToken = ref('')
const patLoading = ref(false)
const oauthStarting = ref(false)
const device = ref<GitHubDeviceFlowStart | null>(null)
const deviceStarting = ref(false)
const deviceModalOpen = ref(false)
const deviceExpired = ref(false)
const deviceStatus = ref('')
const deviceRemaining = ref(0)
const copyState = ref('')
const accountOwner = ref('')
const accountToken = ref('')
const accountLoading = ref(false)
const selectedAccountID = ref('')
const ownerFilter = ref('')
const search = ref('')
const reposLoading = ref(false)
const repoAction = ref('')
const showEnabledOnly = ref(false)

// Deployment-global trigger defaults (forge.github.default_events): what a
// repository gets when it is first enabled. Optimistic fallback keeps the UI
// usable if the defaults endpoint is unavailable.
const defaults = ref<GitHubRepoDefaults>({
  run_checks_on_default_branch: true,
  run_checks_on_pull_request: true,
  run_checks_on_branch_push: false,
})
const webhook = ref<GitHubWebhookState | null>(null)
const webhookSecret = ref('')
const webhookGenerating = ref(false)
const webhookCopyState = ref('')

const repo = ref('')
const baseUrl = ref('')
const token = ref('')
const secret = ref('')
const appID = ref('')
const installationID = ref('')
const loading = ref(false)
const error = ref('')
const ownersError = ref('')
const notice = ref('')

let pollTimer: ReturnType<typeof setTimeout> | null = null
let expiryTimer: ReturnType<typeof setInterval> | null = null

const visibleRepositories = computed(() =>
  showEnabledOnly.value ? repositories.value.filter(r => r.selected) : repositories.value,
)

const webhookTarget = computed(() => {
  const origin = typeof window === 'undefined' ? '' : window.location.origin
  return `${origin}/v1/webhooks/github/org/${org.value}`
})

const countdownLabel = computed(() => {
  const total = Math.max(0, deviceRemaining.value)
  const minutes = Math.floor(total / 60)
  const seconds = total % 60
  return `${minutes}:${String(seconds).padStart(2, '0')}`
})

function repoTail(repo: string): string {
  const parts = repo.toLowerCase().split('/')
  return parts.slice(-2).join('/')
}

function stopPolling() {
  if (pollTimer) {
    clearTimeout(pollTimer)
    pollTimer = null
  }
}

function stopExpiryCountdown() {
  if (expiryTimer) {
    clearInterval(expiryTimer)
    expiryTimer = null
  }
}

function updateRemaining() {
  const expiresAt = device.value ? Date.parse(device.value.expires_at) : Number.NaN
  deviceRemaining.value = Number.isFinite(expiresAt) ? Math.max(0, Math.ceil((expiresAt - Date.now()) / 1000)) : 0
  if (deviceRemaining.value <= 0) {
    deviceExpired.value = true
    deviceStatus.value = ''
    stopPolling()
    stopExpiryCountdown()
  }
}

function startExpiryCountdown() {
  stopExpiryCountdown()
  updateRemaining()
  if (!deviceExpired.value) expiryTimer = setInterval(updateRemaining, 1000)
}

async function load() {
  error.value = ''
  ownersError.value = ''
  try {
    sources.value = (await listForgeSources(org.value)).filter(s => s.provider === provider.value)
    if (provider.value !== 'github') return
    connection.value = await getGitHubConnection()
    try {
      defaults.value = await fetchGitHubDefaults()
    } catch {
      // Keep the optimistic defaults: enabling a repo still works.
    }
    try {
      webhook.value = await getOrgGitHubWebhook(org.value)
    } catch {
      webhook.value = null
    }
    accounts.value = await listOrgGitHubAccounts(org.value)
    owners.value = []
    try {
      owners.value = await listGitHubOwners()
    } catch {
      ownersError.value = 'Link a GitHub account to browse repositories.'
    }
    if (selectedAccountID.value && !accounts.value.some(a => a.id === selectedAccountID.value)) selectedAccountID.value = ''
    if (!selectedAccountID.value && accounts.value.length) selectedAccountID.value = accounts.value[0]!.id
    if (selectedAccountID.value) await loadRepositories()
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to load integrations'
  }
}

async function loadRepositories() {
  if (!selectedAccountID.value) {
    repositories.value = []
    return
  }
  reposLoading.value = true
  try {
    const [repos, settings] = await Promise.all([
      listOrgGitHubRepositories(org.value, {
        account_id: selectedAccountID.value,
        owner: ownerFilter.value,
        q: search.value,
      }),
      fetchOrgRepoSettings(org.value).catch(() => []),
    ])
    repositories.value = repos
    for (const item of repositories.value) {
      const match = settings.find(s => repoTail(s.repo) === item.full_name.toLowerCase())
      if (item.selected) {
        triggers[item.repository] = {
          defaultBranch: match?.effectiveRunChecksOnDefaultBranch ?? defaults.value.run_checks_on_default_branch,
          pullRequest: match?.effectiveRunChecksOnPullRequest ?? defaults.value.run_checks_on_pull_request,
          branchPush: match?.effectiveRunChecksOnBranchPush ?? defaults.value.run_checks_on_branch_push,
        }
        // Issue #91 D1: enrollment mode ("" legacy = "checks").
        enrollmentModes[item.repository] = match?.enrollmentMode || 'checks'
        // Fetch telemetry provisioning status for telemetry-mode repos.
        if ((match?.enrollmentMode || 'checks') === 'telemetry') {
          void refreshTelemetryStatus(item)
        }
      }
    }
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to list repositories'
  } finally {
    reposLoading.value = false
  }
}

async function connectPAT() {
  if (!patToken.value) return
  patLoading.value = true
  error.value = ''
  try {
    await connectGitHubPAT(patToken.value)
    patToken.value = ''
    notice.value = 'GitHub account linked.'
    await load()
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to link GitHub token'
  } finally {
    patLoading.value = false
  }
}

async function startOAuth() {
  oauthStarting.value = true
  error.value = ''
  try {
    const redirect = `${window.location.origin}/github/callback`
    const url = await startOrgGitHubOAuth(org.value, redirect)
    window.location.href = url
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to start GitHub OAuth'
    oauthStarting.value = false
  }
}

async function startDeviceFlow() {
  deviceStarting.value = true
  error.value = ''
  copyState.value = ''
  deviceStatus.value = ''
  deviceExpired.value = false
  device.value = null
  deviceModalOpen.value = false
  try {
    const started = await startGitHubDeviceFlow(org.value)
    if (!started?.user_code || !started?.verification_uri) {
      error.value = 'GitHub returned an incomplete device authorization response'
      return
    }
    device.value = started
    deviceStatus.value = 'Waiting for authorization…'
    deviceModalOpen.value = true
    startExpiryCountdown()
    schedulePoll(started.interval)
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to start device flow'
    device.value = null
    deviceModalOpen.value = false
  } finally {
    deviceStarting.value = false
  }
}

function schedulePoll(seconds: number) {
  stopPolling()
  pollTimer = setTimeout(pollDevice, Math.max(seconds, 5) * 1000)
}

async function pollDevice() {
  if (!device.value || deviceExpired.value) return
  try {
    const resp = await pollGitHubDeviceFlow(device.value.session_id)
    if (resp.status === 'complete') {
      stopPolling()
      stopExpiryCountdown()
      device.value = null
      deviceModalOpen.value = false
      deviceStatus.value = ''
      if (resp.result?.target_org_slug) {
        await navigateTo(`/orgs/${resp.result.target_org_slug}/integrations/github?connected=1`)
        return
      }
      notice.value = `Connected to GitHub as @${resp.result?.connection.github_login ?? ''}.`
      await load()
      return
    }
    deviceStatus.value = resp.status === 'slow_down' ? 'GitHub asked us to slow down; retrying…' : 'Waiting for authorization…'
    schedulePoll(resp.interval ?? device.value.interval)
  } catch (e: any) {
    stopPolling()
    stopExpiryCountdown()
    device.value = null
    deviceModalOpen.value = false
    deviceStatus.value = ''
    error.value = e?.response?.data?.message ?? 'GitHub device authorization failed'
  }
}

async function copyCode() {
  const code = device.value?.user_code ?? ''
  if (!code) return
  copyState.value = ''
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(code)
    } else {
      fallbackCopy(code)
    }
    copyState.value = 'Copied.'
  } catch {
    try {
      fallbackCopy(code)
      copyState.value = 'Copied.'
    } catch {
      copyState.value = 'Copy failed — select the code and copy it manually.'
    }
  }
}

function fallbackCopy(text: string) {
  const el = document.createElement('textarea')
  el.value = text
  el.setAttribute('readonly', '')
  el.style.position = 'fixed'
  el.style.opacity = '0'
  document.body.appendChild(el)
  el.select()
  try {
    if (!document.execCommand('copy')) throw new Error('copy failed')
  } finally {
    document.body.removeChild(el)
  }
}

function cancelDeviceFlow() {
  stopPolling()
  stopExpiryCountdown()
  device.value = null
  deviceModalOpen.value = false
  deviceStatus.value = ''
  copyState.value = ''
}

function onDeviceModalOpen(open: boolean) {
  if (!open) cancelDeviceFlow()
}

async function disconnectIdentity() {
  try {
    await disconnectGitHub()
    notice.value = 'GitHub identity disconnected.'
    await load()
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to disconnect GitHub identity'
  }
}

async function connectAccount() {
  if (!accountOwner.value) return
  accountLoading.value = true
  error.value = ''
  try {
    await createOrgGitHubAccount(org.value, {
      owner: accountOwner.value,
      token: accountToken.value || undefined,
    })
    accountOwner.value = ''
    accountToken.value = ''
    notice.value = 'GitHub owner connected to the organization.'
    await load()
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to connect GitHub owner'
  } finally {
    accountLoading.value = false
  }
}

async function disconnectAccount(acct: GitHubAccountSource) {
  if (!window.confirm(`Disconnect @${acct.owner} and release its repository claims?`)) return
  try {
    await deleteOrgGitHubAccount(org.value, acct.id, true)
    await load()
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to disconnect GitHub owner'
  }
}

async function enableRepo(item: SourceRepositoryItem) {
  repoAction.value = item.repository
  error.value = ''
  try {
    await enableOrgGitHubSources(org.value, selectedAccountID.value, [{
      repo: item.repository,
      run_checks_on_default_branch: defaults.value.run_checks_on_default_branch,
      run_checks_on_pull_request: defaults.value.run_checks_on_pull_request,
      run_checks_on_branch_push: defaults.value.run_checks_on_branch_push,
      is_public: !item.private,
    }])
    triggers[item.repository] = {
      defaultBranch: defaults.value.run_checks_on_default_branch,
      pullRequest: defaults.value.run_checks_on_pull_request,
      branchPush: defaults.value.run_checks_on_branch_push,
    }
    notice.value = `Checks enabled for ${item.full_name}.`
    await loadRepositories()
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to enable checks'
  } finally {
    repoAction.value = ''
  }
}

async function releaseRepo(item: SourceRepositoryItem) {
  const [owner, name] = item.full_name.split('/')
  if (!owner || !name) return
  repoAction.value = item.repository
  try {
    await deleteOrgGitHubRepoClaim(org.value, owner, name)
    delete triggers[item.repository]
    await loadRepositories()
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to release repository'
  } finally {
    repoAction.value = ''
  }
}

async function toggleRepo(item: SourceRepositoryItem, key: 'defaultBranch' | 'pullRequest' | 'branchPush', value: boolean) {
  const [owner, name] = item.full_name.split('/')
  if (!owner || !name) return
  const next = triggers[item.repository] ?? { defaultBranch: true, pullRequest: true, branchPush: false }
  next[key] = value
  triggers[item.repository] = next
  try {
    await updateOrgGitHubRepoSettings(org.value, owner, name, {
      run_checks_on_default_branch: next.defaultBranch,
      run_checks_on_pull_request: next.pullRequest,
      run_checks_on_branch_push: next.branchPush,
    })
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to update check triggers'
  }
}

// --- Issue #91: enrollment mode + telemetry provisioning ---

async function setEnrollmentMode(item: SourceRepositoryItem, mode: string) {
  const [owner, name] = item.full_name.split('/')
  if (!owner || !name) return
  repoAction.value = item.repository
  error.value = ''
  try {
    await updateOrgGitHubRepoSettings(org.value, owner, name, { enrollment_mode: mode })
    enrollmentModes[item.repository] = mode
    notice.value = `Enrollment mode for ${item.full_name} set to ${mode}.`
    if (mode === 'telemetry') {
      await refreshTelemetryStatus(item)
    } else {
      delete telemetryStatus[item.repository]
    }
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to update enrollment mode'
  } finally {
    repoAction.value = ''
  }
}

async function refreshTelemetryStatus(item: SourceRepositoryItem) {
  const [owner, name] = item.full_name.split('/')
  if (!owner || !name) return
  try {
    telemetryStatus[item.repository] = await getTelemetryStatus(org.value, owner, name)
  } catch {
    // Status endpoint may 404 for never-provisioned repos; leave empty.
  }
}

async function provisionRepoTelemetry(item: SourceRepositoryItem) {
  const [owner, name] = item.full_name.split('/')
  if (!owner || !name) return
  repoAction.value = `telemetry-prov-${item.repository}`
  error.value = ''
  try {
    telemetryStatus[item.repository] = await provisionTelemetry(org.value, owner, name)
    notice.value = `Telemetry secrets provisioned on ${item.full_name}.`
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to provision telemetry secrets'
    await refreshTelemetryStatus(item)
  } finally {
    repoAction.value = ''
  }
}

async function deprovisionRepoTelemetry(item: SourceRepositoryItem) {
  const [owner, name] = item.full_name.split('/')
  if (!owner || !name) return
  repoAction.value = `telemetry-deprov-${item.repository}`
  error.value = ''
  try {
    await deprovisionTelemetry(org.value, owner, name)
    delete telemetryStatus[item.repository]
    notice.value = `Telemetry secrets removed from ${item.full_name}.`
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to deprovision telemetry secrets'
  } finally {
    repoAction.value = ''
  }
}

async function showTelemetrySnippet(item: SourceRepositoryItem) {
  const [owner, name] = item.full_name.split('/')
  if (!owner || !name) return
  repoAction.value = `telemetry-snippet-${item.repository}`
  error.value = ''
  try {
    telemetrySnippet.value = await getTelemetryWorkflowSnippet(org.value, owner, name)
    telemetrySnippetRepo.value = item.full_name
    telemetrySnippetOpen.value = true
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to load workflow snippet'
  } finally {
    repoAction.value = ''
  }
}

function formatTelemetryDate(iso?: string): string {
  if (!iso) return ''
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  return d.toLocaleDateString()
}

async function copyTelemetrySnippet() {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(telemetrySnippet.value)
    } else {
      fallbackCopy(telemetrySnippet.value)
    }
  } catch {
    try {
      fallbackCopy(telemetrySnippet.value)
    } catch {
      // Ignore — the snippet is selectable in the modal.
    }
  }
}

async function rotateWebhookSecret() {
  webhookGenerating.value = true
  webhookCopyState.value = ''
  webhookSecret.value = ''
  error.value = ''
  try {
    const generated = await generateOrgGitHubWebhookSecret(org.value)
    webhookSecret.value = generated.secret
    webhook.value = {
      bridge_url: webhook.value?.bridge_url ?? '',
      secret_exists: true,
      channel_template: webhook.value?.channel_template ?? '',
      resolved_channel: webhook.value?.resolved_channel ?? '',
      placeholders: webhook.value?.placeholders ?? [],
    }
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to rotate the webhook secret'
  } finally {
    webhookGenerating.value = false
  }
}

async function copyWebhookSecret() {
  if (!webhookSecret.value) return
  webhookCopyState.value = ''
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(webhookSecret.value)
    } else {
      fallbackCopy(webhookSecret.value)
    }
    webhookCopyState.value = 'Copied.'
  } catch {
    webhookCopyState.value = 'Copy failed — select the secret and copy it manually.'
  }
}

async function save() {
  loading.value = true
  error.value = ''
  try {
    await createForgeSource(org.value, {
      provider: provider.value,
      repo: repo.value,
      base_url: baseUrl.value,
      token: token.value,
      webhook_secret: secret.value,
      app_id: appID.value || undefined,
      installation_id: installationID.value || undefined,
    })
    notice.value = 'Integration saved and webhook registered.'
    repo.value = ''
    token.value = ''
    secret.value = ''
    await load()
  } catch (e: any) {
    error.value = e?.response?.data?.message ?? 'Failed to save integration'
  } finally {
    loading.value = false
  }
}

async function remove(id: string) {
  await deleteForgeSource(org.value, id)
  await load()
}

onMounted(load)
onBeforeUnmount(() => {
  // Null device so an in-flight poll that resolves after unmount cannot
  // reschedule itself and keep polling the device endpoint post-navigation.
  cancelDeviceFlow()
})
</script>
