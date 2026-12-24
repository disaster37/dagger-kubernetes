export type Role = 'admin' | 'user'

export interface GroupSummary { id: string; org_id?: string; name: string }

export interface OrgSummary {
  id: string
  name: string
  display_name: string
  role: 'admin' | 'org_admin' | 'member'
}

export interface QuotaThreshold { soft: number; hard: number }

export interface OrgQuotas {
  max_groups: QuotaThreshold
  max_projects: QuotaThreshold
  max_members: QuotaThreshold
  max_concurrent_sessions: QuotaThreshold
  max_engines: QuotaThreshold
  max_cache_bytes: QuotaThreshold
  max_pipeline_retention: number
}

export interface OrgQuotaUsage {
  groups: number
  projects: number
  members: number
  concurrent_sessions: number
  engines: number
  cache_bytes: number
  effective: OrgQuotas
}

export interface AuthUser {
  id: string
  username: string
  role: Role
  groups: GroupSummary[]
  orgs: OrgSummary[]
  oauth_provider?: string
  oauth_groups?: string[]
}

export interface Group extends GroupSummary {
  org_id: string
  description: string
  max_runner_sessions: number
  agent_available: boolean
  auto_assign_pattern: string
  member_count?: number
  active_sessions?: number
  created_at: string
}

export interface TokenMeta {
  id: string
  prefix: string
  created_at: string
  last_used_at: string | null
}

export interface UserRow {
  id: string
  username: string
  role: Role
  oauth_provider?: string
  oauth_groups?: string[]
  groups: GroupSummary[]
  created_at: string
  disabled_at?: string
  deleted_at?: string
  deactivated_at?: string
  token?: TokenMeta | null
}

export interface Project {
  id: string
  org_id?: string
  name: string
  group_id: string
  group_name?: string
  created_at: string
}

export interface TraceRow {
  trace_id: string
  status: string
  version: string
  duration_ms: number
  ci_provider: string
  ci_repo: string
  project_name: string
  group_id: string
  group_name: string
  username: string
  started_at: string
  // Issue #91 D9: execution origin + run kind (absent on legacy rows).
  origin?: string // "user" | "dagger-kubernetes" | "remote-ci"
  run_kind?: string // "checks" | "workflow" | ""
}

export interface TraceFilterParams {
  groupId?: string // group id, or the 'unassigned' sentinel
  ciRepo?: string // substring
  user?: string // substring
  org?: string // org slug, or 'all' for admin cross-org view
  // Issue #91 D8: pipeline visibility filters (server-side defaults apply
  // when absent: origins default to ["user","dagger-kubernetes"]).
  origins?: string[] // repeatable ?origin= — "user" | "dagger-kubernetes" | "remote-ci"
  runKinds?: string[] // repeatable ?run_kind= — "checks" | "workflow"
  mine?: boolean // ?mine=true|false — scope to / exclude the caller's traces
}

export interface ExecEnvVar {
  name: string
  value?: string
  is_secret?: boolean
}

// MountInfo is one cache mount declared by a Container.withMountedCache call.
// The beta engine carries the mount point and sharing mode as dagql literals; the
// cache *name* is an object reference with no literal, so `name` stays empty
// until the engine emits an explicit marker (see ADR-074).
export interface MountInfo {
  path: string
  sharing?: string
  name?: string
}

export interface ExecInfo {
  command: string
  args?: string[]
  // entrypoint is the argv declared by a withEntrypoint call (the container
  // entrypoint as the pipeline set it); absent when the span declares none.
  entrypoint?: string[]
  cwd?: string
  user?: string
  env?: ExecEnvVar[]
  exit_code?: number | null
  kind?: string
  mounts?: MountInfo[]
}

export interface SpanEvent {
  name: string
  time_unix_nano?: number
  attributes?: Record<string, string>
}

export interface SpanNode {
  span_id: string
  parent_span_id: string
  trace_id: string
  name: string
  status: string
  start_time: string
  duration_ns: number
  duration_ms: number
  attributes: Record<string, string>
  children: SpanNode[]
  events?: SpanEvent[]
  exec?: ExecInfo | null
}

export interface TraceDetail {
  trace_id: string
  root_span: SpanNode | null
  status: string
  start_time: string
  duration_ns: number
  duration_ms: number
  version: string
  ci_provider?: string
  ci_repo?: string
  user_id?: string
  username?: string
}

export interface TraceLogEntry {
  timestamp: string
  line: string
  span_id?: string
  verbose?: boolean // dagger.io/logs.verbose=true record (hidden unless requested)
  internal?: boolean // engine-internal payload/empty record (hidden unless requested)
}

// --- Subtree-scoped log search (GET /api/v1/traces/:id/search) ---

export type LogSearchMode = 'contains' | 'regex'

export interface LogSearchRequest {
  span_id?: string
  q?: string
  mode?: LogSearchMode
  limit?: number
  cursor?: number
  verbose?: boolean // ?verbose=1 — include verbose and engine-internal records (server default: hidden)
  // Unix-nanos window overrides; omitted = the trace's own window (server-side).
  start?: number
  end?: number
}

// LogSearchScan describes how much of the trace window the server examined.
// A partial scan (`complete: false`) can only prove a lower bound on the
// number of matches; `reason` says why the scan stopped early.
export interface LogSearchScan {
  scanned: number
  complete: boolean
  reason?: 'page_full' | 'scan_budget' | 'timeout' | 'upstream' | string
}

export interface LogSearchPage {
  entries: TraceLogEntry[]
  next?: number
  counts?: Record<string, number> // span_id -> matching log count (first page only)
  scan?: LogSearchScan // omitted by older servers; absent = complete
}

// Frontend-only view model derived from span + logs; not part of any API contract.
export interface ServiceInfo {
  span: SpanNode
  /** true while the up span has no end time (status === 'running') */
  running: boolean
  /** exposed host:port URL from the "tunnel started" log attributes, if present */
  url: string | null
  /** exposed port number, if present */
  port: number | null
  /** protocol string e.g. "tcp", if present */
  protocol: string | null
  /** tunnel description, if present */
  description: string | null
  /** all logs for the service subtree, sorted ascending by timestamp */
  logs: TraceLogEntry[]
}

// --- Trace-scoped engine resource metrics ---

export interface MetricPoint {
  t: number
  v: number
}

export interface MetricSeries {
  name: string
  label: string
  unit: string
  points: MetricPoint[]
}

export interface TraceMetrics {
  trace_id: string
  start_time: string
  end_time: string
  step_seconds: number
  series: MetricSeries[]
}

export interface FleetStorage {
  used_bytes: number
  capacity_bytes: number
  percent: number
}

export interface FleetMetrics {
  version: string
  start_time: string
  end_time: string
  step_seconds: number
  series: MetricSeries[]
  storage?: FleetStorage | null
}

export interface Providers {
  internal: boolean
  oauth_github: boolean
  oauth_oidc: boolean
}

export interface FleetReplica {
  name: string
  ordinal: number
  version: string
  podIP: string
  ready: boolean
  startedAt: string
  pinnedSessions: number
}

export interface FleetInfo {
  version: string
  stsName: string
  org?: string
  org_slug?: string
  org_display_name?: string
  replicas: number
  readyReplicas: number
  ordinals: FleetReplica[]
}

export interface EnginePodPurgeResult {
  pod_name: string
  ordinal: number
  pruned: boolean
  error?: string
}

export interface EnginePVCDeleteResult {
  pvc_name: string
  ordinal: number
  deleted: boolean
  error?: string
}

export interface EngineCachePurgeResult {
  version: string
  state: 'running' | 'completed' | 'failed'
  started_at: string
  finished_at?: string
  replicas: number
  pods: EnginePodPurgeResult[]
  pvcs?: EnginePVCDeleteResult[]
  message?: string
}

export interface HistoryGCRunSummary {
  started_at: string
  finished_at: string
  purged_traces: number
  skipped_running: number
  logs_deleted: number
  metrics_deleted: number
  telemetry_errors: number
  errors: number
  message?: string
}

export interface HistoryGCRules {
  enabled: boolean
  max_age: string
  schedule: string
  last_run_at?: string
  last_run_summary?: HistoryGCRunSummary
  next_run_at?: string
}

export interface HistoryInfo {
  trace_count: number
  oldest_updated_at?: string
  collected_at: string
  gc: HistoryGCRules
}

export interface HistoryPurgeRequest {
  trace_id?: string
}

export interface HistoryPurgeResult {
  purged_traces: number
  logs_deleted: number
  metrics_deleted: number
  trace_ids: string[]
  already_purged: number
  message?: string
}

export type ServiceState = 'ok' | 'degraded' | 'down' | 'unknown'

export interface ServiceStatus {
  name: string
  category: string
  state: ServiceState
  message?: string
  configured: boolean
  checked_at: string
}

export interface PlatformStatus {
  state: ServiceState
  services: ServiceStatus[]
  checked_at: string
}

export interface ConnectEnvVar {
  name: string
  value: string
  required: boolean
  secret: boolean
  description: string
}

export interface ConnectTokenMeta {
  exists: boolean
  prefix: string
  recoverable: boolean
}

export interface ConnectEnvSnapshot {
  server_url: string
  data_hostname: string
  version_floor: string
  allowed_versions: string[]
  selected_version?: string
  token: ConnectTokenMeta
  env_vars: ConnectEnvVar[]
}

// --- Image cache (local Zot mirrors, admin) ---

export interface ImageCacheTag {
  tag: string
  digest: string
  size_bytes: number
  layer_count: number
}

// ImageCacheRepositoryDetail is the lazy per-repository payload: tags and sizes
// are only resolved when a repository is expanded in the UI.
export interface ImageCacheRepositoryDetail {
  mirror_id: string
  repository: string
  tags: ImageCacheTag[]
  error?: string
}

export interface ImageCacheMirrorInfo {
  id: string
  host: string
  upstream: string
  backend: string
  reachable: boolean
  repository_count: number
  repositories: string[]
  error?: string
}

export interface ImageCacheInfo {
  mirrors: ImageCacheMirrorInfo[]
  collected_at: string
}

export interface ImageCachePruneRef {
  repository: string
  tag?: string
  digest?: string
}

export interface ImageCachePruneItem {
  repository: string
  tag?: string
  digest?: string
  pruned: boolean
  error?: string
}

export interface ImageCachePruneResult {
  mirror_id: string
  items: ImageCachePruneItem[]
  pruned: number
  errors: number
  message?: string
}

export interface ImageCachePruneAllItem {
  repository: string
  tag?: string
  digest?: string
  pruned: boolean
  error?: string
}

export interface ImageCachePruneAllMirror {
  mirror_id: string
  manifests_pruned: number
  repositories_processed: number
  errors: number
  failed?: ImageCachePruneAllItem[]
  message?: string
  error?: string
}

export interface ImageCachePruneAllResult {
  mirrors: ImageCachePruneAllMirror[]
  message?: string
}

// --- Image-cache TTL garbage collector (issue #84, ADR-079) ---

export interface ImageCacheGCRules {
  enabled: boolean
  max_age: string
  schedule: string
  dry_run: boolean
  last_run_at?: string
  last_run_summary?: ImageCacheGCRunSummary
  next_run_at?: string
}

export interface ImageCacheGCMirrorResult {
  mirror_id: string
  repositories: number
  tags_scanned: number
  candidates: number
  pruned: number
  errors: number
  skipped_unknown: number
  failed?: ImageCachePruneAllItem[]
  error?: string
  message?: string
}

export interface ImageCacheGCRunSummary {
  started_at: string
  finished_at: string
  dry_run: boolean
  mirrors: ImageCacheGCMirrorResult[]
  candidates: number
  pruned: number
  errors: number
  skipped_unknown: number
  message?: string
}

export interface ImageCacheGCStatus {
  gc: ImageCacheGCRules
  tracked_tags: number
  oldest_activity?: string
  collected_at: string
}

export interface ImageCacheGCRunRequest {
  mirror_id?: string
  dry_run?: boolean
}

// --- Cloud parity (orgs, environments, checks, workflows, artifacts, cache) ---
export interface Org {
  id: string
  name: string
  display_name: string
  features: string[]
  quotas?: OrgQuotas
  created_at: string
}

export interface OrgMemberRow {
  org_id: string
  user_id: string
  username?: string
  role: 'org_admin' | 'member'
  groups?: GroupSummary[]
  created_at?: string
}

export interface OrgMember {
  org_id: string
  user_id: string
  role: 'org_admin' | 'member'
}

export interface OrgTokenMeta extends TokenMeta {
  exists?: boolean
}

export interface SecretMeta {
  id: string
  scope: 'org' | 'project' | 'environment'
  scope_id: string
  name: string
  created_at: string
  updated_at: string
}

export interface ProtectedEnvironment {
  id: string
  org_id: string
  name: string
  approver_group_ids: string[]
  prevent_self_approval: boolean
  approval_timeout: number
  created_at: string
  updated_at: string
}

export interface ForgeSource {
  id: string
  org_id: string
  project_id?: string
  provider: 'github' | 'gitlab' | 'gitea'
  base_url: string
  repo: string
  account_source_id?: string
  app_id?: string
  installation_id?: string
  created_at: string
  updated_at: string
}

export interface GitHubConnection {
  user_id: string
  github_user_id: number
  github_login: string
  avatar_url?: string
  base_url: string
  scopes?: string[]
  status: 'active' | 'revoked'
  connected_at: string
  updated_at: string
}

export interface GitHubConnectionState {
  connected: boolean
  oauth_enabled: boolean
  device_flow_enabled: boolean
  connection?: GitHubConnection
}

export interface GitHubAccountSource {
  id: string
  org_id: string
  owner: string
  owner_type: 'User' | 'Organization' | 'PAT'
  base_url: string
  connected_by_user_id?: string
  scopes?: string[]
  app_id?: string
  installation_id?: string
  status: 'active' | 'revoked'
  created_at: string
  updated_at: string
}

export interface GitHubOwner {
  login: string
  type: 'User' | 'Organization'
  avatar_url?: string
}

export interface SourceRepositoryItem {
  repository: string
  full_name: string
  private: boolean
  archived: boolean
  admin_perm: boolean
  selected: boolean
  eligible: boolean
  claimed_by_org_name?: string
  // Exact callback dagger registers for a claimed repository.
  webhook_url?: string
}

export interface RepoSetting {
  org_id: string
  repo: string
  provider: string
  source_id: string
  forge_source_id: string
  is_public: boolean
  run_checks_on_default_branch: boolean
  run_checks_on_pull_request: boolean
  run_checks_on_branch_push: boolean
  claimed_by_user_id?: string
  // Issue #91 D1: enrollment mode — "" (legacy) means "checks".
  enrollment_mode?: string // "checks" | "workflows" | "telemetry"
  telemetry_provisioning?: TelemetryProvisioningStatus
  created_at: string
  updated_at: string
}

// TelemetryProvisioningStatus is the persisted provisioning record for
// telemetry-mode repos (issue #91 use case 3, D4/D5).
export interface TelemetryProvisioningStatus {
  provisioned_at?: string
  provisioned_by?: string
  secrets_provisioned?: string[]
  variables_provisioned?: string[]
  last_error?: string
}

export interface OrgRepoSettings {
  repo: string
  isPublic: boolean
  effectiveRunChecksOnDefaultBranch: boolean
  effectiveRunChecksOnPullRequest: boolean
  effectiveRunChecksOnBranchPush: boolean
  // Issue #91 D1: enrollment mode ("" = legacy = "checks").
  enrollmentMode?: string
}

export interface GitHubAdminOrg {
  id: string
  name: string
}

// Deployment-global check-trigger defaults (forge.github.default_events) applied
// to a repository when it is first enabled for Cloud Checks.
export interface GitHubRepoDefaults {
  run_checks_on_default_branch: boolean
  run_checks_on_pull_request: boolean
  run_checks_on_branch_push: boolean
}

// Org-level webhook bridge state (forge.github.webhook_bridge.url, ADR-062).
export interface GitHubWebhookState {
  bridge_url: string
  secret_exists: boolean
  channel_template: string
  resolved_channel: string
  placeholders: string[]
}

export interface GitHubOAuthCompleteResult {
  connection: GitHubConnection
  auto_connected_org?: GitHubAccountSource
  target_org_slug?: string
  available_owners: GitHubOwner[]
  admin_orgs: GitHubAdminOrg[]
}

export interface GitHubDeviceFlowStart {
  session_id: string
  user_code: string
  verification_uri: string
  expires_at: string
  interval: number
}

export interface TestResult {
  name: string
  suite?: string
  file?: string
  status: 'passed' | 'failed' | 'skipped' | 'running'
  duration_ms?: number
  span_id?: string
}

export interface CheckItem {
  name: string
  state: 'pending' | 'success' | 'failure' | 'error'
  trace_id?: string
  summary?: string
  updated_at: string
  // Per-test results derived at read time from the check's trace.
  tests?: TestResult[]
  // Typed artifact columns discovered by `dagger check -l --all`.
  filters?: Record<string, string>
}

export interface CheckRunRecord {
  id: string
  org_id: string
  project_id: string
  source_id: string
  provider: string
  repo: string
  event: string
  sha: string
  ref: string
  default_branch?: string
  target_branch?: string
  tag?: string
  pr_number?: number
  is_fork: boolean
  is_release: boolean
  status: 'waiting_approval' | 'running' | 'success' | 'failed' | 'canceled'
  include_secrets: boolean
  approved_by?: string
  approved_at?: string
  checks?: CheckItem[]
  // Canonical "--key=value" typed filters applied to a rerun.
  filters?: string[]
  error?: string
  created_at: string
  updated_at: string
}

export interface WorkflowInput {
  type: 'string' | 'boolean' | 'number' | 'choice' | 'artifact'
  description?: string
  required?: boolean
  default?: unknown
  options?: string[]
}

export interface WorkflowDef {
  id: string
  org_id: string
  project_id: string
  repo: string
  default_ref: string
  default_sha: string
  workflow: {
    name: string
    on: Record<string, unknown>
    after_checks: boolean
    jobs: Record<string, unknown>
    inputs?: Record<string, WorkflowInput>
  }
  updated_at: string
}

export interface WorkflowJobRun {
  name: string
  status: string
  trace_id?: string
  outputs?: Record<string, string>
  artifacts?: string[]
  environment?: string
  waiting_since?: string
  approval_deadline?: string
  approved_by?: string
  approved_at?: string
  rejected_by?: string
  triggered_run_id?: string
  error?: string
}

export interface WorkflowRun {
  id: string
  workflow: string
  org_id: string
  project_id: string
  sha: string
  ref: string
  status: string
  number: number
  jobs: Record<string, WorkflowJobRun>
  git: Record<string, unknown>
  inputs?: Record<string, unknown>
  triggered_by?: string
  created_at: string
  updated_at: string
}

export interface RemoteCacheStats {
  enabled: boolean
  namespace?: string
  entries?: number
  bytes?: number
  soft_limit_bytes?: number
  hard_limit_bytes?: number
}
