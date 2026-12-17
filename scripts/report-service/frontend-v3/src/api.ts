import { withBase } from './basePath'

export type LogRow = {
  hour: string
  user_id: number
  username: string
  token_id: number
  token_name: string
  channel_id: number
  channel_name: string
  group: string
  model: string
  request_count: number
  input_tokens: number
  output_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  total_tokens: number
  input_cost: number
  output_cost: number
  cache_read_cost: number
  cache_write_cost: number
  total_cost: number
}

// One (studio, UTC hour) usage aggregate for the 供应商账单 tab. Studio is the
// channel tag (fallback: channel-name prefix). Re-bucketed to local day in the
// browser, same as LogRow.
export type SupplierBillRow = {
  studio: string
  hour: string
  request_count: number
  input_tokens: number
  output_tokens: number
  total_tokens: number
  total_cost: number
}

// A named supplier group mapping to a set of studios, e.g. { name: 'alice',
// studios: ['alice', 'alice3'] }. Shared across admins (report_config).
export type SupplierBillGroup = {
  name: string
  studios: string[]
}

export type ChannelRow = {
  id: number
  name: string
  key: string
  // Unmasked key. Populated by /api/allkeys/data ONLY when status === 3
  // (auto-disabled) so the CSV export can surface dead keys for rotation.
  // Never populated for enabled or manually-disabled channels.
  full_key?: string
  status: number
  type: number
  tag: string
  // Raw channels."group" value — comma-separated when the channel serves
  // several groups.
  group: string
  priority: number
  used_usd: number
  last_hour_usd: number
  // Real-time RPM: count of type=2 log rows in the last 60s. Populated by
  // /api/allkeys/data; other endpoints leave it as 0.
  rpm: number
  quota_usd: number | null
  unit_price_cny: number | null
  note: string
}

export type DownstreamPricing = {
  group: string
  discount: number
  note: string
  updated_at: number
}

export type DownstreamDaily = {
  group: string
  date: string
  discount: number
  note: string
  updated_at: number
}

export type FXRate = {
  date: string
  rate: number
  updated_at: number
}

export type FXRateResponse = {
  rates: FXRate[]
  default_rate: number
}

export type ProfitDailyRow = {
  date: string
  fx_rate: number
  used_usd: number
  revenue_usd: number
  cost_usd: number
  profit_usd: number
  profit_rate: number
}

export type ProfitByKey = {
  channel_id: number
  channel_name: string
  tag: string
  source: 'main' | 'pipi'
  used_usd: number
  unit_price_cny: number
  cost_usd: number
}

export type ProfitByGroup = {
  group: string
  used_usd: number
  discount: number
  revenue_usd: number
}

export type ProfitByTag = {
  tag: string
  source: 'main' | 'pipi' | 'remote'
  used_usd: number
  cost_usd: number
  revenue_usd: number
  profit_usd: number
  profit_rate: number
  key_count: number
}

export type ProfitByRemoteChannel = {
  profile_id: number
  profile_name: string
  channel_id: number
  channel_name: string
  used_usd: number
  cost_usd: number
  revenue_usd: number
  profit_usd: number
  profit_rate: number
  unit_price_cny?: number | null
  downstream_discount?: number | null   // USD → USD multiplier used for revenue
}

export type ProfitSummary = {
  start: string
  end: string
  used_usd: number
  revenue_usd: number
  cost_usd: number
  profit_usd: number
  profit_rate: number
  daily: ProfitDailyRow[]
  by_key: ProfitByKey[]
  by_tag: ProfitByTag[]
  by_group: ProfitByGroup[]
  by_remote_channel?: ProfitByRemoteChannel[]
  remote_used_usd?: number
  remote_cost_usd?: number
  remote_revenue_usd?: number
  remote_profit_usd?: number
  missing_pricing: { channel_ids: number[] | null; groups: string[] | null }
}

export type KeySummary = {
  channels: ChannelRow[]
  total_last_hour: number
}

export type KeyTestResult = {
  key: string
  ok: boolean
  status: number
  latency_ms: number
  error?: string
  message?: string
}

// ---- Error Center ----

export type ErrorRow = {
  id: number
  created_at: number
  channel_id: number
  channel_name: string
  group: string
  model_name: string
  token_name: string
  status_code: string
  error_code: string
  error_type: string
  request_path: string
  content: string
}

export type ErrorFacet = { value: string; count: number }

export type ErrorFacets = {
  total: number
  groups: ErrorFacet[]
  status_codes: ErrorFacet[]
  error_codes: ErrorFacet[]
  window_sec: number
}

export type ErrorListResponse = {
  rows: ErrorRow[]
  total: number
  page: number
  page_size: number
}

export type ErrorQuery = {
  window_sec?: number
  group?: string
  model?: string
  channel_id?: number
  status_code?: string
  error_code?: string
  q?: string
  page?: number
  page_size?: number
}

export function errorQueryString(params: ErrorQuery): string {
  const qs = new URLSearchParams()
  Object.entries(params).forEach(([k, v]) => {
    if (v !== undefined && v !== null && v !== '') qs.set(k, String(v))
  })
  return qs.toString()
}

// ---- Lark balance alerts, per channel group ----

// One row of /api/notify/status: the group's live balance plus the effective
// thresholds it would be judged against. `configured` is false when the group
// has no override row and is inheriting the server defaults.
export type NotifyGroupState = {
  group: string
  channels: number
  channels_with_quota: number
  total_quota_usd: number
  total_used_usd: number
  total_remaining_usd: number
  last_hour_usd: number
  eta_hours: number | null
  configured: boolean
  muted: boolean
  usd_threshold: number
  hours_threshold: number
  would_alert: { hours?: boolean; usd?: boolean }
}

export type NotifyStatus = {
  lark_configured: boolean
  default_thresholds: { hours: number; usd: number }
  groups: NotifyGroupState[]
  last_notified: Record<string, string>
}

// A stored override. null usd/hours means "inherit the server default".
export type NotifyThreshold = {
  group: string
  usd_threshold: number | null
  hours_threshold: number | null
  enabled: boolean
  note: string
  updated_at: number
}

export type NotifyThresholdsResponse = {
  thresholds: NotifyThreshold[]
  defaults: { hours: number; usd: number }
}

export type DetectProbe = {
  label: string
  intent: string
  status: number
  headers: Record<string, string>
  body: string
  elapsed_ms: number
  retries?: number
  retry_history?: number[]
  stream_event_count?: number
  stream_max_gap_ms?: number
}

export type DetectSignal = {
  code: string
  tier: number
  label: string
  detail: string
  layer: string
  implies: string
}

export type DetectClassification = {
  router_label: string
  router_confidence: string
  backend_label: string
  backend_confidence: string
  signals: DetectSignal[]
  notes?: string[]
}

export type DetectResult = {
  url: string
  model: string
  started_at: string
  probes: DetectProbe[]
  classification: DetectClassification
  llm_report?: string
  llm_error?: string
  grader_model?: string
  grader_ms?: number
}

export type DetectModelsResponse = {
  status: number
  headers: Record<string, string>
  body: string
  elapsed_ms: number
}

// ---- Provider Testing (unified Detect + Eval) ----

export type TestProject = {
  id: string
  name: string
  url: string
  api_key: string          // masked on list/get
  grader_url: string       // empty when grader not configured
  grader_api_key: string   // masked on list/get; empty means no grader
  grader_model: string     // fallback default applied server-side when empty
  created_at: number
  updated_at: number
  run_count?: number
}

export type TestRunStatus = 'running' | 'grading' | 'done' | 'error' | 'cancelled'
export type TestRunKind = 'detect' | 'eval' | 'combined'
export type TestFileKind =
  | 'detect-trace'
  | 'detect-report'
  | 'detect-result'
  | 'eval-trace'
  | 'eval-report'
  | 'stderr'

export type TestRun = {
  id: string
  project_id: string
  model: string
  kind: TestRunKind
  status: TestRunStatus
  pass_at: number
  run_grader: boolean
  detect_trace_bytes: number
  detect_report_bytes: number
  detect_result_bytes: number
  eval_trace_bytes: number
  eval_report_bytes: number
  stderr_bytes: number
  error_msg?: string
  llm_error?: string
  grader_ms: number
  started_at: number
  ended_at?: number
  elapsed_ms?: number
}

export type TestRunDetail = TestRun & {
  files: Partial<Record<TestFileKind, string>>
}

export type TestRunLiveStatus = {
  id: string
  status: TestRunStatus
  started_at: number
  ended_at?: number
  elapsed_ms?: number
  error_msg?: string
  stderr?: string
  stderr_trimmed?: boolean
}

// Storage key for the API key used by the /profit gate.
const PROFIT_KEY_STORAGE = 'report_api_key'

export function getProfitApiKey(): string {
  try {
    return localStorage.getItem(PROFIT_KEY_STORAGE) ?? ''
  } catch {
    return ''
  }
}

export function setProfitApiKey(key: string) {
  try {
    if (key) localStorage.setItem(PROFIT_KEY_STORAGE, key)
    else localStorage.removeItem(PROFIT_KEY_STORAGE)
  } catch { /* ignore */ }
}

async function request<T>(url: string, opts?: RequestInit): Promise<T> {
  // Auto-inject X-API-Key from localStorage so the /profit gate can
  // authenticate without relying on cookies. Restricted to /api/profit/*
  // because the same header on other endpoints would short-circuit the
  // server's auth middleware to super_admin and bypass role gates.
  const headers = new Headers(opts?.headers ?? {})
  const apiKey = getProfitApiKey()
  if (apiKey && !headers.has('X-API-Key') && url.startsWith('/api/profit/')) {
    headers.set('X-API-Key', apiKey)
  }
  const res = await fetch(withBase(url), { ...(opts ?? {}), headers })
  if (res.status === 401) {
    // /profit handles its own auth via the gate; other pages bounce to /login.
    if (typeof window !== 'undefined' && !window.location.pathname.startsWith(withBase('/profit'))) {
      window.location.href = withBase('/login')
    }
    throw new Error('Unauthorized')
  }
  if (!res.ok) {
    const text = await res.text()
    throw new Error(text || res.statusText)
  }
  return res.json()
}

export type CacheStatsBucket = {
  bucket: string
  requests: number
  prompt_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  completion_tokens: number
  hit_pct: number
  reuse_x: number
}

export type CacheStatsResponse = {
  buckets: CacheStatsBucket[]
  summary: {
    requests: number
    prompt_tokens: number
    completion_tokens: number
    cache_read_tokens: number
    cache_write_tokens: number
    hit_pct: number
    reuse_x: number
  }
  range: {
    start: string
    end: string
    bucket: 'hour' | 'day'
    model: string
  }
}

// ---- Model auto-cleanup types ----
export type ModelCleanupConfig = {
  enabled: boolean
  models: string[]
  groups: string[]
  window_sec: number
  tick_sec: number
  max_actions: number
  dry_run: boolean
  error_substrs: string[]
  token_configured: boolean
}

export type ModelCleanupEvent = {
  id: number
  channel_id: number
  channel_name: string
  model: string
  group: string
  err_count: number
  window_sec: number
  kind: string
  detail: string
  dry_run: boolean
  created_at: number
}

export type ModelCleanupSummary = {
  scanned: number
  removed: number
  would_remove: number
  skipped: number
  errors: number
}

export type ModelCleanupStat = {
  model: string
  enabled_channels: number
}

// ---- Channel priority auto-tuning ----
export type ChanPrioConfig = {
  enabled: boolean
  groups: string[]
  down_window_sec: number
  up_window_sec: number
  tick_sec: number
  step: number
  max_drop: number
  min_throttle: number
  throttle_substr: string
  max_actions: number
  dry_run: boolean
}

export type ChanPrioEvent = {
  id: number
  channel_id: number
  channel_name: string
  group: string
  action: string
  from_priority: number
  to_priority: number
  base_priority: number
  throttle_count: number
  detail: string
  dry_run: boolean
  created_at: number
}

export type ChanPrioDemoted = {
  channel_id: number
  channel_name: string
  group: string
  priority: number
  base_priority: number
  updated_at: number
}

export type ChanPrioSummary = {
  demoted: number
  promoted: number
  restored: number
  errors: number
}

// Mirrors the role tiers enforced on the backend. ROLE_TESTER,
// ROLE_STUDIO_OPERATOR and ROLE_PROJECT_ADMIN are horizontal
// specializations (Key Tester + Provider Testing / batch-create scoped to
// bound studio / Key Capacity + Key Tester) and do NOT inherit admin
// permissions via numeric compare.
export const ROLE_USER = 1
export const ROLE_STUDIO_OPERATOR = 2
export const ROLE_REMOTE_STUDIO_OPERATOR = 3
export const ROLE_SUPPLIER_01 = 4
export const ROLE_TESTER = 5
// KHub (pd-maas) key upload + usage. Horizontal specialization; does NOT
// inherit admin via numeric compare (gated with an explicit === check).
export const ROLE_SUPPLIER_02 = 6
export const ROLE_PROJECT_ADMIN = 7
// supplier_ccmax: CC Max (Claude OAuth) 上号 + own usage only (v3 /ccmax).
export const ROLE_SUPPLIER_CCMAX = 8
// ccmax_manager: read-only view of assigned supplier_ccmax users' CC Max accounts (v3 /ccmax).
export const ROLE_CCMAX_MANAGER = 9
// supplier_gynh: 供给台 (GYNH) key upload + own accounts only (v3 /gynh).
export const ROLE_SUPPLIER_GYNH = 11
// tencent_viewer (腾讯用量查看): reads the 腾讯用量 report (v3 /tencent-usage)
// and nothing else; the server answers 403 to every other API.
export const ROLE_TENCENT_VIEWER = 12
// supplier_mmasl: mm-asl 供应商工作台 key upload + own usage only (v3 /mmasl);
// the server answers 403 to every API outside /api/mmasl/*.
export const ROLE_SUPPLIER_MMASL = 13
// Admin is 50 (the main service uses 10); 11-49 are horizontal roles.
export const ROLE_ADMIN = 50
export const ROLE_SUPER_ADMIN = 100

export type AuthMe = {
  role: number
  user_id?: number
  username?: string
  studio?: string
}

export type AuthUser = {
  id: number
  username: string
  role: number
  studio: string
  status: number       // 1 = enabled, 0 = disabled
  disabled_at: number  // last time disabled; 0 = never
  created_at: number
  updated_at: number
}

// Supplier Account portal shapes. Providers/models mirror the third-party
// portal payloads; accounts/metrics are the report-service scoped views.
export type SupplierProvider = {
  name: string
  shape: string
  need_region: boolean
  exclusive_model: boolean
  auto_select_all: boolean
  key_min_len: number
}

// Account register region option (label/value) returned alongside the provider
// list; required by aws-shape providers (need_region).
export type SupplierRegion = {
  label: string
  value: string
}

export type SupplierModel = {
  id: number
  label: string
  value: string
  model_name: string
  provider: string
  bill_name: string
  tip: string
}

export type SupplierAccount = {
  id: number
  remote_account_id: number
  provider: string
  models: string
  alias: string
  account_type: number
  remark: string
  key_last8: string
  studio: string
  uploaded_by: number
  username?: string
  created_at: number
  // Per-account USD cost cap (0 = no limit).
  quota_usd: number
}

export type SupplierProviderDefault = {
  models: string[]
  account_type: number
}

export type SupplierSettings = {
  openapi_token_set: boolean
  openapi_token_last4: string
  visible_providers: string[]
  provider_defaults: Record<string, SupplierProviderDefault>
  // Dedicated per-account quota alert webhook (separate from group balance).
  quota_webhook_set: boolean
  quota_webhook_last4: string
  // RMB->USD divisor used to display cost and evaluate quotas.
  fx_rate: number
  // How often the quota alert loop checks usage (seconds).
  quota_tick_sec: number
  // Default settlement discount (percentage) applied to 普通号 uploads.
  default_discount: string
  // Default TPM/RPM prefilled in the 账号上号 form (non-negative integers).
  default_tpm: string
  default_rpm: string
}

export type SupplierMetric = {
  aid: number
  account_alias: string
  status: string
  requests: number | null
  // Shown to studios as well as admins; null when the upstream omits it.
  cost?: number | null
  success_rate: number | null
  prompt_tokens: number | null
  completion_tokens: number | null
}

export type RemoteProfile = {
  id: number
  name: string
  // host / user_id / has_token / pool tuning knobs are only returned to
  // super_admin; studio_operator gets a slimmed profile (name + defaults
  // only) so the upstream URL and credentials never leak into their UI.
  // Treat these as optional at the type level to reflect the wire shape.
  host?: string
  user_id?: number
  has_token?: boolean
  proxy?: string           // outbound proxy for reaching this remote; super_admin only, empty = direct
  default_models: string   // preloaded into the batch-upload models field (anthropic)
  default_group: string    // preloaded into the batch-upload group field (anthropic uploads)
  // Preloaded into the batch-upload group + models fields when the Gemini
  // preset is active. Empty ⇒ frontend falls back to built-in defaults.
  default_gemini_group?: string
  default_gemini_models?: string
  // Same story for Vertex AI (channel_type=41). Vertex model naming
  // conventions differ from AI Studio (publisher prefix, @publisher
  // suffix), so a separate default list is cleaner than reusing the
  // Gemini one. Empty ⇒ frontend falls back to a hard-coded default.
  default_vertex_models?: string
  // Preloaded into the batch-upload group + models fields when the OpenAI
  // preset (channel_type=1) is active. Empty ⇒ frontend falls back to the
  // built-in 'openai' group / DEFAULT_OPENAI_MODELS.
  default_openai_group?: string
  default_openai_models?: string
  pool_interval_sec?: number  // pool refill cadence (seconds)
  pool_batch_size?: number    // ceiling for how many keys the pool refill uploads per tick
  auto_mode?: boolean         // when true scheduler sizes batch against live RPM
  rpm_base?: number           // 1 key handles this many RPM (n = ceil(rpm / rpm_base))
  rpm_min?: number            // below this RPM the pool tick uploads 0
  created_at: number
  updated_at: number
}

export type StudioPolicy = {
  studio: string
  accepting_keys: boolean
  has_row: boolean       // false = implicit default (no policy row), true = explicit
  updated_at: number
}

export type RemoteChannel = {
  id: number
  name: string
  type: number
  status: number
  group: string
  tag: string
  priority: number
  weight: number
  models: string
  used_quota: number
  created_time: number
  // Merged in from the local remote_channel_meta table:
  quota_usd?: number | null
  unit_price_cny?: number | null       // 本地维护的成本；null = 未录入
  downstream_cny?: number | null       // 最新配置的下游单价；null = 未配置
  downstream_cny_date?: string         // 上一次配置的日期 YYYY-MM-DD
  note?: string
  auto_disable?: boolean               // 到额自动禁用开关
  auto_disable_reserve_usd?: number    // 到额前保留的缓冲额度（$）
}

export type RemoteChannelListResponse = {
  channels: RemoteChannel[]
  total: number
  host: string
  user_id: number
  truncated: boolean
}

export type RemoteChannelCreateItem = {
  key: string
  quota_usd?: number | null
  note?: string
}

export type RemoteChannelCreateRequest = {
  profile_id: number
  name_prefix: string
  type?: number
  models: string
  group?: string
  tag?: string
  priority?: number
  base_url?: string
  // Optional channel.other — Azure uses it for api-version; Vertex goes
  // through /vertex/create so region isn't set here.
  other?: string
  items: RemoteChannelCreateItem[]
}

export type RemoteChannelCreateResult = {
  key: string
  ok: boolean
  channel_id?: number
  name?: string
  error?: string
}

export type RemoteChannelCreateResponse = {
  results: RemoteChannelCreateResult[]
  ok: number
  total: number
}

export type RemoteChannelUpdateRequest = {
  profile_id: number
  channel_id: number
  name?: string
  tag?: string
  status?: number
  priority?: number
  group?: string
  models?: string
  quota_usd?: number | null
  unit_price_cny?: number | null
  note?: string
  auto_disable?: boolean
  auto_disable_reserve_usd?: number
}

export type RemoteChannelLastHourResponse = {
  data: Record<string, number>    // channel_id -> quota (raw units), 1h window
  rpm?: Record<string, number>    // channel_id -> requests / min (60s window)
  tpm?: Record<string, number>    // channel_id -> tokens / min (60s window)
  err_rpm?: Record<string, number> // channel_id -> ERROR requests / min (60s window, LogTypeError=5)
}

// Per-channel usage over an arbitrary [start, end] window. `data` is
// channel_id -> quota (raw units, 500000 = $1). `total_used_usd` is the
// sum already converted to USD so the UI doesn't have to.
export type RemoteChannelUsageRangeResponse = {
  data: Record<string, number>
  // Channels whose remote query failed: absent from `data` and from
  // `total_used_usd`. Missing on older servers.
  failed_channel_ids?: number[]
  total_used_usd: number
  start_timestamp: number
  end_timestamp: number
}

// Row in the scheduled-upload queue. `key_masked` is "…" + last 8 chars;
// the plaintext key never leaves the server.
export type PendingKey = {
  id: number
  profile_id: number
  key_masked: string
  quota_usd: number
  note: string
  name_prefix: string
  group: string
  tag: string
  models: string
  priority: number
  pool_size: number            // 0 = upload immediately, >0 = drip pool of this size
  status: 'pending' | 'active' | 'used' | 'failed'
  remote_channel_id: number    // filled once uploaded
  attempts: number
  failed_reason?: string
  // Cumulative usage joined from remote_channel_current. Zero for
  // rows that haven't yet mapped to a remote channel.
  used_quota_raw: number
  used_usd: number
  // rs_auth_user.id of the operator who enqueued this row. 0 for
  // pre-migration rows (shown to everyone in the studio). Studio
  // operators only see their own new rows via backend filtering.
  uploaded_by: number
  created_at: number
  updated_at: number
}

// ---- KHub (pd-maas) proxy shapes ----
//
// report-service proxies the pd-maas API verbatim, so every response carries
// the upstream envelope { code, data, message }. `code === 'ok'` on success.
export type KeyhubEnvelope<T> = {
  code: string
  data: T
  message?: string
}

// One field in a category's import profile. Multi-field categories (serialize
// 'pipe', e.g. aws_bedrock: AccessKey|SecretKey|Region) join fields with '|'.
export type KeyhubCategoryField = {
  name: string
  placeholder?: string
  required?: boolean
}

export type KeyhubImportProfile = {
  serialize: 'single' | 'pipe'
  fields: KeyhubCategoryField[]
  // Upstream-provided, category-specific hints. formatHint is a one-line
  // human description ("每行格式：Endpoint|ApiKey|ApiVersion（ApiVersion 可选）");
  // exampleLines are ready-to-show placeholder rows. Prefer these over
  // reconstructing from `fields` so per-category quirks (optional cols,
  // ordering) stay correct.
  formatHint?: string
  exampleLines?: string[]
}

export type KeyhubCategory = {
  code: string
  label: string
  newapi_type: number
  import_profile_json: KeyhubImportProfile
}

// Body for POST /keyhub/keys/import. raw_text = credentials, one per line
// (fields joined by '|' for pipe categories). Only category_code + raw_text
// are required; the rest mirror pd-maas' import form defaults.
export type KeyhubImportPayload = {
  category_code: string
  raw_text: string
  endpoint_url?: string
  models?: string[]
  group_name?: string
  tag?: string
  note?: string
  channel_name_prefix?: string
  channel_name_suffix?: string
  model_mapping?: string
  system_prompt?: string
  system_prompt_override?: boolean
  channel_relay?: string
}

export type KeyhubUsageOverview = {
  summary: {
    request_count: number
    tokens: number
    raw_cost_usd: number
    [k: string]: unknown
  }
  series: Array<Record<string, unknown>>
}

// Filter options for the usage-logs view. Shapes vary upstream, so each list
// is a permissive label/value option and the page reads defensively.
export type KeyhubFilterOption = {
  label?: string
  value?: string | number
  [k: string]: unknown
}

export type KeyhubFilterOptions = {
  categories?: KeyhubFilterOption[]
  models?: KeyhubFilterOption[]
  keys?: KeyhubFilterOption[]
  groups?: KeyhubFilterOption[]
  batches?: KeyhubFilterOption[]
  [k: string]: unknown
}

// A usage-log row. pd-maas returns a wide, evolving row; keep it permissive and
// surface known columns where present.
export type KeyhubLogRow = Record<string, unknown>

export type KeyhubLogsData = {
  items?: KeyhubLogRow[]
  total?: number
  page?: number
  page_size?: number
  [k: string]: unknown
}

// Filters shared by the logs list + stat endpoints. import_batch_id is
// required by the upstream (400 otherwise) and may repeat.
export type KeyhubLogQuery = {
  start_timestamp?: number | string
  end_timestamp?: number | string
  page?: number
  page_size?: number
  import_batch_id?: Array<string | number>
  category_code?: string
  model_name?: string
  api_key_id?: string | number
  group?: string
  log_type?: string
  is_stream?: string
  request_id?: string
  upstream_request_id?: string
}

export type KeyhubSettings = {
  base_url: string
  username: string
  password_set: boolean
  configured: boolean
  // category_code → comma-separated models pre-filled on the upload page.
  default_models: Record<string, string>
}

// ---- 供给台 (GYNH) ----

// Provider metadata from the portal's /me. shape decides which credential
// fields the portal expects; only 'keyonly' providers fit the batch form.
export type GynhProvider = {
  shape: 'keyonly' | 'adc' | 'aws' | 'azure' | string
  need_region: boolean
  key_min_len: number
  auto_select_all: boolean
}

export type GynhOptions = {
  catalog: Record<string, string[]>
  providers: Record<string, GynhProvider>
  account_regions: { value: string; label: string }[]
  mode: string
  default_tpm: string
  default_rpm: string
}

export type GynhAccountPayload = {
  provider: string
  account_type: number
  models: string[]
  api_key: string
  tpm: string
  rpm: string
  remark?: string
  region?: string
  group_id?: string
  url?: string
}

// A portal account row. uploader is only present for admins.
export type GynhAccount = {
  id: number
  alias?: string
  upstream_id?: number | null
  provider: string
  account_type?: number
  model: string
  remark?: string
  key_prefix?: string
  state: string
  upstream_status?: { label?: string; tone?: string; raw?: string; offline_limited?: boolean } | null
  last_error?: string
  created_at?: string
  uploader?: string
}

// One key's cumulative spend since upload (portal /key-spend) and its last-60s
// rates. cny/usd are decimal strings; platforms is keyed by log platform.
export type GynhUsageRow = {
  id: number
  alias?: string
  upstream_id?: number | null
  provider: string
  created_at?: string
  status?: { label?: string; tone?: string; offline_limited?: boolean } | null
  platforms?: Record<string, { cny: string; usd: string }>
  cny: string
  usd: string
  complete?: boolean
  days_done?: number
  days_expected?: number
  error?: string
  rpm?: number | null
  tpm?: number | null
  uploader?: string
}

export type GynhUsage = {
  accounts: GynhUsageRow[]
  rate: string
  generated_at: number
  realtime_at: number
  totals: { cny: string; usd: string; keys: number }
}

// The gynh handlers answer errors as {"error": "..."}; request() throws the
// raw body text, so unwrap it for display.
export function apiErrorMessage(e: unknown): string {
  const raw = e instanceof Error ? e.message : String(e)
  try {
    const parsed = JSON.parse(raw) as { error?: string }
    if (parsed.error) return parsed.error
  } catch {
    // not JSON — show as-is
  }
  return raw
}

// ---- mm-asl 供应商工作台 ----

export type MmaslProvider = {
  value: string
  label: string
  // single: one api_key; adc: Google ADC JSON; batch: 智谱, 1-20 api_keys.
  key_mode: 'single' | 'adc' | 'batch'
  needs_endpoint: boolean
  regions?: string[]
  // The proxy region is picked from /proxy-options instead of free text.
  proxy_options: boolean
  proxy_types: string[]
  default_rpm: number
}

export type MmaslDailyQuota = { limit: number; used: number; remaining: number }

export type MmaslOptions = {
  providers: MmaslProvider[]
  mode: string
  daily_quota: MmaslDailyQuota | null
  default_tpm_w: string
  default_discount: string
  default_proxy_region: string
  models?: string[]
  models_source?: string
}

export type MmaslSubmission = {
  id: string
  created_at?: string | number
  provider?: string
  model?: string
  models?: string
  api_key_preview?: string
  status: string
  platform_id?: string | number
  resources?: { id: string | number }[]
  message?: string
  receipt_pending?: boolean
  can_retry?: boolean
  upstream_error?: string
  details?: Record<string, unknown>
  remark?: string
  uploader?: string
  // Recorded locally but not (yet) listed by the portal: result unknown.
  local_only?: boolean
}

export type MmaslSubmissionPayload = {
  id: string
  provider: string
  models: string[]
  api_key?: string
  api_keys?: string[]
  adc_config?: string
  endpoint?: string
  region?: string
  proxy_type?: string
  proxy_region?: string
  proxy_url?: string
  tpm: string
  rpm: string
  discount: string
  remark?: string
}

export type MmaslResource = { id: string; alias?: string; uploader?: string }

export type MmaslBillRow = {
  internal_account_id: string | number
  ds_text?: string
  model_name?: string
  cost: number | string
  uploader?: string
}

export type MmaslBills = { by_account?: MmaslBillRow[]; list?: MmaslBillRow[]; total?: number }

export type MmaslRealtimeRow = {
  label?: string
  key?: string
  internal_account_id?: string
  rpm?: number | null
  tpm?: number | null
  requests?: number
  tokens?: number
  cost_yuan?: number
  today_cost_yuan?: number
  uploader?: string
}

// Suppliers get `totals` summed over their own accounts; admins get the
// portal's answer as-is (today / range / realtime_rate).
export type MmaslRealtime = {
  realtime_supported?: boolean
  by_account?: MmaslRealtimeRow[]
  totals?: { range_cost_yuan: number; today_cost_yuan: number; rpm: number; tpm: number; requests: number; tokens: number }
  today?: { cost_yuan?: number }
  range?: { cost_yuan?: number; requests?: number; tokens?: number }
  realtime_rate?: { rpm?: number | null; tpm?: number | null }
}

export type MmaslRequestRow = {
  internal_account_id?: string | number
  platform_account_id?: string | number
  create_time: string
  provider_name?: string
  model_name?: string
  status_code?: number
  err_code?: string
  prompt_tokens?: number
  completion_tokens?: number
  // 微元 (1e-6 元).
  cost: number
  duration_ms?: number
}

export type MmaslRequests = { list: MmaslRequestRow[]; next_cursor?: unknown; total?: number; page_size?: number }

export type MmaslSettings = {
  base_url: string
  username: string
  password_set: boolean
  configured: boolean
}

// MmaslError is a failed mmasl call: the portal's message plus its code
// (daily_limit_exceeded, submission_conflict, forward_result_pending) and
// today's quota when the portal sent them. status 502 means the result is
// unknown.
export type MmaslError = { message: string; code?: string; daily_quota?: MmaslDailyQuota; status?: number }

export function mmaslError(e: unknown): MmaslError {
  const raw = e instanceof Error ? e.message : String(e)
  try {
    const parsed = JSON.parse(raw) as { error?: string; code?: string; daily_quota?: MmaslDailyQuota; portal_status?: number }
    if (parsed.error) return { message: parsed.error, code: parsed.code, daily_quota: parsed.daily_quota, status: parsed.portal_status }
  } catch {
    // not JSON — show as-is
  }
  return { message: raw }
}

function mmaslQuery(q: Record<string, string | number | undefined>): string {
  const qs = new URLSearchParams()
  Object.entries(q).forEach(([k, v]) => {
    if (v !== undefined && v !== '') qs.set(k, String(v))
  })
  const s = qs.toString()
  return s ? `?${s}` : ''
}

export type GynhSettings = {
  base_url: string
  username: string
  password_set: boolean
  configured: boolean
}

function keyhubLogQueryString(q: KeyhubLogQuery): string {
  const qs = new URLSearchParams()
  Object.entries(q).forEach(([k, v]) => {
    if (v === undefined || v === null || v === '') return
    if (Array.isArray(v)) {
      v.forEach((item) => {
        if (item !== undefined && item !== null && item !== '') qs.append(k, String(item))
      })
    } else {
      qs.set(k, String(v))
    }
  })
  return qs.toString()
}

export const api = {
  login: (username: string, password: string) =>
    fetch(withBase('/api/login'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ username, password }),
    }),

  logout: () => fetch(withBase('/api/logout'), { method: 'POST' }),

  getAuthMe: () => request<AuthMe>('/api/auth/me'),

  // Per-role sidebar visibility overrides (super admin only). `overrides`
  // maps a role value (as string) to the list of hidden nav item keys.
  getSidebarConfig: () => request<{ overrides: Record<string, string[]> }>('/api/sidebar-config'),
  setSidebarConfig: (overrides: Record<string, string[]>) =>
    request<{ ok: boolean; overrides: Record<string, string[]> }>('/api/sidebar-config', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ overrides }),
    }),

  // Deployment statistics timezone. Read from /api/auth/config; set here
  // (super admin only).
  setReportTimezone: (timezone: string) =>
    request<{ ok: boolean; timezone: string }>('/api/report-settings', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ timezone }),
    }),

  // AWS Bedrock config (super admin). default_regions = the list pre-selected in
  // the batch-create picker; region_prefix_map = region→inference-prefix
  // overrides. Read from /api/auth/config; set here.
  setAwsConfig: (payload: { default_regions?: string[]; region_prefix_map?: Record<string, string>; default_group?: string; default_models?: string }) =>
    request<{ ok: boolean; default_regions: string[]; region_prefix_map: Record<string, string>; default_group: string; default_models: string }>('/api/aws-config', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  listUsers: () => request<{ users: AuthUser[] }>('/api/users'),

  createUser: (payload: { username: string; password: string; role: number; studio?: string }) =>
    request<AuthUser>('/api/users', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  updateUser: (id: number, payload: { password?: string; role?: number; studio?: string }) =>
    request<AuthUser>(`/api/users/${id}`, {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // Admin+ endpoint: reset password only (no role / studio changes). The
  // server enforces an anti-escalation check so admin can't reset a peer
  // or higher-privileged account.
  resetUserPassword: (id: number, password: string) =>
    request<{ ok: boolean }>(`/api/users/${id}/reset-password`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ password }),
    }),

  // Admin+ endpoints. status=0 also revokes any JWT issued before the
  // disable moment; the user is forced back to login on their next
  // request. Anti-escalation enforced on both server-side.
  disableUser: (id: number) =>
    request<{ ok: boolean; status: number }>(`/api/users/${id}/disable`, { method: 'POST' }),

  enableUser: (id: number) =>
    request<{ ok: boolean; status: number }>(`/api/users/${id}/enable`, { method: 'POST' }),

  deleteUser: (id: number) =>
    request<{ ok: boolean }>(`/api/users/${id}`, { method: 'DELETE' }),

  listStudios: () => request<{ studios: string[] }>('/api/studios'),

  getReport: (start: string, end: string) =>
    request<LogRow[]>(`/api/report?start=${start}&end=${end}`),

  getSupplierBill: (start: string, end: string) =>
    request<SupplierBillRow[]>(`/api/supplier-bill?start=${start}&end=${end}`),

  getSupplierBillGroups: () =>
    request<{ groups: SupplierBillGroup[] }>('/api/supplier-bill/groups'),

  saveSupplierBillGroups: (groups: SupplierBillGroup[]) =>
    request<{ ok: boolean; groups: SupplierBillGroup[] }>('/api/supplier-bill/groups', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ groups }),
    }),

  getKeysData: () => request<KeySummary>('/api/keys/data'),

  saveQuotas: (payload: { key: string; quota_usd: number }[]) =>
    request<{ saved: number }>('/api/keys/quota', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  batchCreateChannels: (
    studio: string,
    suffix: string,
    channels: { key: string; quota_usd: number; priority?: number; unit_price_cny?: number }[],
    defaults?: {
      priority?: number
      unit_price_cny?: number
      // Preset extensions (rc.150+). Older calls omit them and the
      // backend falls back to Anthropic (type=14, group='default').
      type?: number           // 1=OpenAI, 3=Azure, 14=Anthropic (default), 24=Gemini, 33=AWS, 41=Vertex
      group?: string          // e.g. 'default' | 'gemini'
      models?: string         // comma-separated; empty → server default
      other?: string          // Vertex region / Azure api-version
      settings?: string       // pre-serialised JSON string, e.g. '{"vertex_key_type":"json"}'
      base_url?: string       // Azure resource endpoint (https://<res>.openai.azure.com)
      // AWS Bedrock (type=33): one key fans out to one channel per region.
      // `regions` is the multi-region list; `region` stays for back-compat.
      // The per-region model_mapping prefix is derived server-side from the
      // admin-configured region→prefix map (aws-config), so model_prefix is no
      // longer sent from the multi-region path.
      region?: string
      regions?: string[]
      key_type?: 'ak_sk' | 'api_key'
      model_prefix?: string
      // AWS Bedrock: optional outbound proxy URL → channel.settings.proxy.
      proxy?: string
    },
  ) =>
    request<{ created: { id: number; name: string }[]; count: number }>('/api/channels/batch-create', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ studio, suffix, channels, ...(defaults ?? {}) }),
    }),

  batchUpdateChannelPriority: (channel_ids: number[], priority: number) =>
    request<{ updated: number; priority: number }>('/api/channels/batch-priority', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ channel_ids, priority }),
    }),

  getNotifyStatus: () => request<NotifyStatus>('/api/notify/status'),

  getNotifyThresholds: () => request<NotifyThresholdsResponse>('/api/notify/thresholds'),

  saveNotifyThresholds: (
    payload: {
      group: string
      usd_threshold: number | null
      hours_threshold: number | null
      enabled: boolean
      note?: string
    }[],
  ) =>
    request<{ saved: number }>('/api/notify/thresholds', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  deleteNotifyThreshold: (group: string) =>
    request<{ ok: boolean }>(`/api/notify/thresholds?group=${encodeURIComponent(group)}`, {
      method: 'DELETE',
    }),

  pushNotifyDigest: () =>
    request<{ ok: boolean; groups: number }>('/api/notify/digest', { method: 'POST' }),

  testNotify: () => request<{ ok: boolean }>('/api/notify/test', { method: 'POST' }),

  getCacheStats: (params: { start?: string; end?: string; bucket?: 'hour' | 'day'; model?: string }) => {
    const qs = new URLSearchParams()
    if (params.start) qs.set('start', params.start)
    if (params.end) qs.set('end', params.end)
    if (params.bucket) qs.set('bucket', params.bucket)
    if (params.model) qs.set('model', params.model)
    const suffix = qs.toString()
    return request<CacheStatsResponse>(`/api/cache-stats${suffix ? '?' + suffix : ''}`)
  },

  // rc.154+: per channel-type saved defaults. Omitting `type` reads the
  // legacy Anthropic (14) list, so old callers keep working.
  getBatchCreateModels: (type?: number) =>
    request<{ models: string; type: number }>(
      `/api/config/batch-models${type ? `?type=${type}` : ''}`,
    ),

  saveBatchCreateModels: (models: string, type?: number) =>
    request<{ models: string; type: number }>('/api/config/batch-models', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(type ? { models, type } : { models }),
    }),

  getAllKeys: (start?: string, end?: string) => {
    const params = new URLSearchParams()
    if (start) params.set('start', start)
    if (end) params.set('end', end)
    const qs = params.toString()
    return request<ChannelRow[]>(`/api/allkeys/data${qs ? '?' + qs : ''}`)
  },

  // System-wide realtime RPM (count of type=2 log rows in the last 60s),
  // deliberately not studio-scoped so studio_operator sees global load.
  getAllKeysRpm: () => request<{ rpm: number }>('/api/allkeys/rpm'),

  exportCSV: (start: string, end: string) => {
    window.location.href = withBase(`/api/export/csv?start=${start}&end=${end}`)
  },

  testKeys: (keys: string[], model: string, provider: 'claude' | 'openai' = 'claude') =>
    request<{ results: KeyTestResult[] }>('/api/keys/test', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ keys, model, provider }),
    }),

  detectModels: (url: string, key: string) => {
    const qs = new URLSearchParams({ url, key }).toString()
    return request<DetectModelsResponse>(`/api/detect/models?${qs}`)
  },

  // ---- Error Center (local logs, type=5) ----

  listErrors: (params: ErrorQuery) =>
    request<ErrorListResponse>(`/api/errors?${errorQueryString(params)}`),

  errorFacets: (params: ErrorQuery) =>
    request<ErrorFacets>(`/api/errors/facets?${errorQueryString(params)}`),

  // ---- Remote New-API inspector ----

  remoteProfiles: () =>
    request<{ profiles: RemoteProfile[] }>('/api/remote-newapi/profiles'),

  remoteProfileCreate: (payload: {
    name: string
    host: string
    user_id: number
    access_token: string
    proxy?: string
    default_models?: string
    default_group?: string
    default_gemini_group?: string
    default_gemini_models?: string
    default_openai_group?: string
    default_openai_models?: string
    pool_interval_sec?: number
    pool_batch_size?: number
    auto_mode?: boolean
    rpm_base?: number
    rpm_min?: number
  }) =>
    request<RemoteProfile>('/api/remote-newapi/profiles', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  remoteProfileUpdate: (
    id: number,
    payload: {
      name?: string
      host?: string
      user_id?: number
      access_token?: string
      proxy?: string
      default_models?: string
      default_group?: string
      default_gemini_group?: string
      default_gemini_models?: string
      default_openai_group?: string
      default_openai_models?: string
      pool_interval_sec?: number
      pool_batch_size?: number
      auto_mode?: boolean
      rpm_base?: number
      rpm_min?: number
    },
  ) =>
    request<{ ok: boolean }>(`/api/remote-newapi/profiles/${id}`, {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  remoteStudioPolicyList: (profileID: number) =>
    request<{ items: StudioPolicy[] }>(
      `/api/remote-newapi/studio-policy?profile_id=${profileID}`,
    ),

  remoteStudioPolicyUpsert: (payload: { profile_id: number; studio: string; accepting_keys: boolean }) =>
    request<{ ok: boolean }>('/api/remote-newapi/studio-policy', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  remoteProfileDelete: (id: number) =>
    request<{ ok: boolean }>(`/api/remote-newapi/profiles/${id}`, { method: 'DELETE' }),

  // Read cached channel list from local mirror (remote_channel_current).
  // No hit to the remote — used to render the page immediately on refresh
  // or profile switch. Content freshness comes from the cron sync loop.
  remoteCachedChannels: (profileID: number) =>
    request<{ channels: RemoteChannel[]; total: number; cached_at: number; cached: boolean }>(
      `/api/remote-newapi/channels/cached?profile_id=${profileID}`,
    ),

  // Trigger the same paginated remote fetch the 15-min snapshot cron
  // does, then UPSERT the local mirror. Studio operators call this from
  // "获取用量" to break out of the cron cadence when they need fresh
  // used_quota now. Backend guards against concurrent refreshes per
  // profile — surface the 429 to the caller.
  remoteChannelsRefresh: (profileID: number) =>
    // complete=false: the server ran out of its time budget, kept the newest
    // `fetched` channels and left the rest to a background full sync
    // (background=true). fetched=0 with background=true: a background sync
    // was already running, so the server skipped paging the remote.
    // complete/background are missing on older servers.
    request<{ ok: boolean; fetched: number; total: number; refreshed: number; complete?: boolean; background?: boolean }>(
      `/api/remote-newapi/channels/refresh?profile_id=${profileID}`,
      { method: 'POST' },
    ),

  remoteFetchChannels: (
    payload: { profile_id?: number; host?: string; user_id?: number; access_token?: string; group?: string; status?: string; type?: string; page_size?: number },
  ) =>
    request<RemoteChannelListResponse>('/api/remote-newapi/channels', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  remoteChannelGet: (profileID: number, channelID: number) =>
    request<{ channel: RemoteChannel }>(
      `/api/remote-newapi/channels/${channelID}?profile_id=${profileID}`,
    ),

  remoteChannelCreate: (payload: RemoteChannelCreateRequest) =>
    request<RemoteChannelCreateResponse>('/api/remote-newapi/channels/create', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  remoteChannelUpdate: (payload: RemoteChannelUpdateRequest) =>
    request<{ ok: boolean }>('/api/remote-newapi/channels', {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // Local-only bulk write. Any missing pointer field is left untouched
  // per row — so { unit_price_cny: 4.3 } only sets prices, doesn't touch
  // quota_usd / note.
  remoteChannelMetaBulk: (payload: {
    profile_id: number
    channel_ids: number[]
    quota_usd?: number
    unit_price_cny?: number
    note?: string
    auto_disable?: boolean
    auto_disable_reserve_usd?: number
  }) =>
    request<{ updated: number; failed: number[] }>('/api/remote-newapi/channels/meta/bulk', {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // Global on/off + tick interval for the auto-disable-on-quota loop.
  // GET returns current state; POST accepts partial updates.
  remoteAutoDisableConfigGet: () =>
    request<{ enabled: boolean; interval_sec: number }>('/api/remote-newapi/auto-disable/config'),
  remoteAutoDisableConfigSet: (payload: { enabled?: boolean; interval_sec?: number }) =>
    request<{ enabled: boolean; interval_sec: number }>('/api/remote-newapi/auto-disable/config', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // Per-profile per-day downstream discount (multiplier from used_usd
  // to revenue_usd). Missing days fall back to the latest date ≤ day.
  remoteDownstreamDailyList: (profileID?: number, start?: string, end?: string) => {
    const qs = new URLSearchParams()
    if (profileID != null) qs.set('profile_id', String(profileID))
    if (start) qs.set('start', start)
    if (end) qs.set('end', end)
    const suf = qs.toString()
    return request<{ items: { profile_id: number; date: string; discount: number; note: string; updated_at: number }[] }>(
      `/api/remote-newapi/downstream-daily${suf ? '?' + suf : ''}`,
    )
  },

  remoteDownstreamDailyUpsert: (payload: { profile_id: number; date: string; discount: number; note?: string }) =>
    request<{ ok: boolean }>('/api/remote-newapi/downstream-daily', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  remoteDownstreamDailyDelete: (profileID: number, date: string) =>
    request<{ deleted: number }>(`/api/remote-newapi/downstream-daily?profile_id=${profileID}&date=${date}`, {
      method: 'DELETE',
    }),

  // Deprecated per-channel per-date downstream; kept for schema/api
  // compat only. Frontend no longer calls this.
  remoteChannelDownstreamBulk: (payload: {
    profile_id: number
    channel_ids: number[]
    downstream_cny: number
    date?: string   // YYYY-MM-DD, default today UTC
  }) =>
    request<{ updated: number; date: string }>('/api/remote-newapi/channels/downstream/bulk', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // Aggregate rpm/tpm/last-hour for the whole profile in one shot — used
  // by the summary cards. Cached 30s on the server; no channel filter.
  remoteStatSummary: (profileID: number) =>
    request<{ rpm: number; tpm: number; quota_last_hour: number; cached: boolean }>(
      `/api/remote-newapi/stat/summary?profile_id=${profileID}`,
    ),

  remoteChannelDelete: (profileID: number, channelID: number) =>
    request<{ ok: boolean }>(
      `/api/remote-newapi/channels/${channelID}?profile_id=${profileID}`,
      { method: 'DELETE' },
    ),

  remoteTestKey: (key: string, model: string) =>
    request<KeyTestResult>('/api/remote-newapi/channels/test', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ key, model }),
    }),

  // Scheduled upload queue (drip pool). pool_size=0 uploads immediately
  // on the next scheduler tick; >0 keeps at most that many `active` at a
  // time, waiting for each active row to hit its quota (remote status ≠ 1)
  // before promoting the next pending item.
  remotePendingEnqueue: (payload: {
    profile_id: number
    name_prefix: string
    // Optional channel type override (14 = Anthropic, 24 = Gemini, ...).
    // Backend defaults to 14 when omitted.
    type?: number
    models: string
    group?: string
    tag?: string
    priority?: number
    pool_size: number
    // Studio-operator only: when true the row skips the FIFO pool and
    // goes into the immediate-upload lane (pool_size=0 on the DB row).
    // Ignored for super admin.
    immediate?: boolean
    items: { key: string; quota_usd?: number; note?: string; priority?: number }[]
  }) =>
    request<{ inserted: number; skipped: number; total: number }>('/api/remote-newapi/pending', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  remotePendingList: (profileID: number, statusFilter?: string) => {
    const qs = new URLSearchParams({ profile_id: String(profileID) })
    if (statusFilter) qs.set('status', statusFilter)
    return request<{ items: PendingKey[] }>(`/api/remote-newapi/pending?${qs}`)
  },

  remotePendingDelete: (id: number) =>
    request<{ deleted: number }>(`/api/remote-newapi/pending/${id}`, { method: 'DELETE' }),

  // Vertex AI (channel_type=41) bypasses the pending queue — Vertex
  // needs region + settings JSON that the pending schema doesn't carry,
  // and a batch of SA JSONs is small enough to POST synchronously.
  // `key_json` on each item is the raw service-account JSON (parsed
  // object); the client serialises with JSON.stringify so the backend
  // sees the object exactly as uploaded. Each result carries `ok`
  // and either `channel_id` or `error` — partial success is normal.
  // key_type selects Vertex auth mode: 'json' (default, existing) uploads
  // Service Account JSON blobs via items[].key_json; 'api_key' uploads
  // plain Vertex Express API keys via items[].key. The backend stamps
  // channel.settings = {"vertex_key_type": "<key_type>"} either way.
  remoteVertexCreate: (payload: {
    profile_id: number
    name_prefix: string
    models: string
    group?: string
    region: string
    key_type?: 'json' | 'api_key'
    items: (
      | { key_json: unknown; quota_usd?: number; note?: string }
      | { key: string;       quota_usd?: number; note?: string }
    )[]
  }) =>
    request<{
      results: { index: number; ok: boolean; channel_id?: number; error?: string }[]
      ok: number
      total: number
    }>('/api/remote-newapi/vertex/create', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // Per-profile visibility allowlist. Empty allowlist = visible to all
  // remote_studio_operator users (default). Populated list = only the
  // listed rs_auth_user ids may see the profile in the operator picker
  // and pass the upload preflight. Admin+ only.
  remoteProfileVisibilityGet: (profileID: number) =>
    request<{
      allowlist: number[]
      operators: { id: number; username: string; studio: string }[]
    }>(`/api/remote-newapi/profiles/${profileID}/visibility`),

  remoteProfileVisibilitySet: (profileID: number, user_ids: number[]) =>
    request<{ ok: boolean; allowlist: number[] }>(
      `/api/remote-newapi/profiles/${profileID}/visibility`,
      {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ user_ids }),
      },
    ),

  // Azure OpenAI (channel_type=3) also bypasses the pending queue —
  // each Azure resource has its own base_url + api_version pair, which
  // the pending schema doesn't carry. Payload shape mirrors
  // remoteVertexCreate; the batch shares one resource endpoint.
  remoteAzureCreate: (payload: {
    profile_id: number
    name_prefix: string
    models: string
    group?: string
    base_url: string
    api_version?: string
    items: { key: string; quota_usd?: number; note?: string }[]
  }) =>
    request<{
      results: { index: number; ok: boolean; channel_id?: number; error?: string }[]
      ok: number
      total: number
    }>('/api/remote-newapi/azure/create', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // AWS Bedrock (channel_type=33) also bypasses the pending queue — the
  // batch shares one region, which the backend bakes into channel.key
  // ("<ak>|<sk>|<region>" for ak_sk, "<apikey>|<region>" for api_key) and
  // into a region-prefixed Claude model_mapping. key_type selects the auth
  // mode; items[].key carries the credential without the region.
  remoteAwsCreate: (payload: {
    profile_id: number
    name_prefix: string
    models: string
    group?: string
    // region = legacy single; regions = one channel per region. Prefer regions.
    region?: string
    regions?: string[]
    key_type?: 'ak_sk' | 'api_key'
    // Optional outbound proxy URL stamped into channel.settings.proxy on every
    // created channel. Omit / empty → no proxy.
    proxy?: string
    items: { key: string; quota_usd?: number; note?: string }[]
  }) =>
    request<{
      results: { index: number; ok: boolean; channel_id?: number; error?: string }[]
      ok: number
      total: number
    }>('/api/remote-newapi/aws/create', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  remoteChannelLastHour: (profileID: number, channelIDs: number[]) =>
    request<RemoteChannelLastHourResponse>('/api/remote-newapi/channels/last-hour', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ profile_id: profileID, channel_ids: channelIDs }),
    }),

  // Per-channel usage over an arbitrary window. Omit channel_ids to have
  // the backend resolve the caller's owned set (studio operator only
  // sees their own uploads; admin sees the whole profile).
  remoteChannelUsageRange: (payload: {
    profile_id: number
    start_timestamp: number
    end_timestamp: number
    channel_ids?: number[]
  }) =>
    request<RemoteChannelUsageRangeResponse>('/api/remote-newapi/channels/usage-range', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // Server-side channel test (like new-api's 测试): the remote runs the test
  // with its own stored key, so no key needs to be pasted. Returns latency +
  // message. Studio operators are scoped to their own channels server-side.
  remoteChannelTest: (payload: { profile_id: number; channel_id: number; model?: string }) =>
    request<{ ok: boolean; message: string; latency_ms: number }>(
      '/api/remote-newapi/channels/test-remote',
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      },
    ),

  // Azure region detection: decrypts the channel's locally-stored key and
  // probes Azure regional endpoints to find its region. Azure channels only;
  // ok=false with a message when there's no local key / no region matched.
  remoteChannelDetectRegion: (payload: { profile_id: number; channel_id: number }) =>
    request<{ ok: boolean; region?: string; message?: string }>(
      '/api/remote-newapi/channels/detect-region',
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      },
    ),

  // Studio-scoped delete: an operator deletes a channel they uploaded (removed
  // on the remote new-api too). Server-side scoped to the caller's channels.
  remoteChannelDeleteOperator: (payload: { profile_id: number; channel_id: number }) =>
    request<{ ok: boolean }>('/api/remote-newapi/channels/delete', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // Studio-scoped edit: name/status/group + local quota_usd/note on a channel
  // the operator owns. Only fields present are changed.
  remoteChannelUpdateOperator: (payload: {
    profile_id: number
    channel_id: number
    name?: string
    status?: number
    group?: string
    models?: string
    base_url?: string
    api_version?: string
    quota_usd?: number | null
    note?: string
  }) =>
    request<{ ok: boolean }>('/api/remote-newapi/channels/update', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // Categorised error breakdown for one channel over the past N seconds
  // (default 1h). Groups upstream error logs by (error_type, status_code).
  // Backend caches for 5min per (profile, channel, window).
  remoteChannelErrors: (profileID: number, channelID: number, windowSec = 3600) =>
    request<{
      total: number
      buckets: Array<{ error_type: string; status_code: number; count: number }>
      sample_size?: number
      window_sec?: number
    }>('/api/remote-newapi/channels/errors', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ profile_id: profileID, channel_id: channelID, window_sec: windowSec }),
    }),

  // Success / error counts per channel over `windowSec` (default 1h).
  // Uses the remote paginated log endpoint with page_size=1 to pull
  // `total` from pageInfo — cheap regardless of the actual count.
  remoteChannelCounts: (profileID: number, channelIDs: number[], windowSec = 3600) =>
    request<{
      data: Record<string, { success: number; errors: number }>
      window_sec: number
    }>('/api/remote-newapi/channels/counts', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ profile_id: profileID, channel_ids: channelIDs, window_sec: windowSec }),
    }),

  // Profile-wide aggregate: total success/error counts + bucket
  // distribution by (error_type, status_code) over `windowSec`. Error
  // side is now backed by the local remote_error_log table (kept fresh
  // by a 60s sync loop), so bucket counts are exact rather than
  // sampled. `sync_lag_sec` reflects how stale the local mirror is.
  remoteProfileErrorSummary: (profileID: number, windowSec = 3600) => {
    const qs = new URLSearchParams({ window_sec: String(windowSec) })
    return request<{
      total_success: number
      total_errors: number
      error_rate: number
      buckets: Array<{ error_type: string; status_code: number; count: number; share: number }>
      sample_size: number
      truncated: boolean
      window_sec: number
      cached: boolean
      last_synced_at: number
      sync_lag_sec: number
    }>(`/api/remote-newapi/profiles/${profileID}/error-summary?${qs}`)
  },

  // Historical snapshots written by the periodic sync loop (see
  // startRemoteSnapshotSync). Two shapes:
  //   • without channel_id: latest snapshot per channel within `since`,
  //     used to derive per-row Δ used_quota.
  //   • with channel_id: full time series for that channel, used for the
  //     sparkline that expands under a row.
  remoteSnapshotLatest: (profileID: number, sinceEpoch?: number) => {
    const qs = new URLSearchParams({ profile_id: String(profileID) })
    if (sinceEpoch) qs.set('since', String(sinceEpoch))
    return request<{ latest: Record<string, { captured_at: number; used_quota: number }> }>(
      `/api/remote-newapi/snapshots?${qs}`,
    )
  },

  remoteSnapshotSeries: (profileID: number, channelID: number, sinceEpoch?: number) => {
    const qs = new URLSearchParams({
      profile_id: String(profileID),
      channel_id: String(channelID),
    })
    if (sinceEpoch) qs.set('since', String(sinceEpoch))
    return request<{ channel_id: number; points: { captured_at: number; used_quota: number; status: number }[] }>(
      `/api/remote-newapi/snapshots?${qs}`,
    )
  },

  // ---- Provider Testing ----

  testingListProjects: () =>
    request<{ projects: TestProject[] }>('/api/testing/projects'),

  testingCreateProject: (payload: {
    name: string
    url: string
    api_key: string
    grader_url?: string
    grader_api_key?: string
    grader_model?: string
  }) =>
    request<TestProject>('/api/testing/projects', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  testingGetProject: (id: string) =>
    request<TestProject>(`/api/testing/projects/${encodeURIComponent(id)}`),

  testingUpdateProject: (
    id: string,
    payload: {
      name?: string
      url?: string
      api_key?: string
      grader_url?: string
      grader_api_key?: string
      grader_model?: string
    },
  ) =>
    request<TestProject>(`/api/testing/projects/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  testingDeleteProject: (id: string) =>
    request<{ ok: boolean; deleted_runs: number }>(`/api/testing/projects/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  testingListRuns: (projectId: string) =>
    request<{ runs: TestRun[] }>(`/api/testing/projects/${encodeURIComponent(projectId)}/runs`),

  testingStartRun: (
    projectId: string,
    payload: { model: string; pass_at?: number; run_grader?: boolean },
  ) =>
    request<{ run_id: string; project_id: string; started_at: number; run_grader: boolean; model: string; pass_at: number }>(
      `/api/testing/projects/${encodeURIComponent(projectId)}/runs`,
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      },
    ),

  testingGetRun: (id: string) =>
    request<TestRunDetail>(`/api/testing/runs/${encodeURIComponent(id)}`),

  testingRunStatus: (id: string) =>
    request<TestRunLiveStatus>(`/api/testing/runs/${encodeURIComponent(id)}/status`),

  testingCancelRun: (id: string) =>
    request<{ ok: boolean }>(`/api/testing/runs/${encodeURIComponent(id)}/cancel`, { method: 'POST' }),

  testingRegrade: (id: string, phase: 'detect' | 'eval') =>
    request<{ ok: boolean; phase: string }>(`/api/testing/runs/${encodeURIComponent(id)}/regrade`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ phase }),
    }),

  testingDeleteRun: (id: string) =>
    request<{ ok: boolean; project_id: string }>(`/api/testing/runs/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  saveKeyPricing: (payload: { channel_id: number; quota_usd?: number; unit_price_cny?: number; note?: string }[]) =>
    request<{ saved: number }>('/api/keys/pricing', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  bulkSaveKeyPricing: (text: string) =>
    request<{ saved: number; not_found: string[]; errors: { line: number; reason: string }[] }>('/api/keys/pricing/bulk', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ text }),
    }),

  getDownstreamPricing: () =>
    request<DownstreamPricing[]>('/api/profit/downstream/pricing'),

  saveDownstreamPricing: (payload: { group: string; discount: number; note: string }[]) =>
    request<{ saved: number }>('/api/profit/downstream/pricing', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  deleteDownstreamPricing: (group: string) =>
    request<{ ok: boolean }>(`/api/profit/downstream/pricing/${encodeURIComponent(group)}`, {
      method: 'DELETE',
    }),

  listDownstreamDaily: (params?: { group?: string; start?: string; end?: string }) => {
    const q = new URLSearchParams()
    if (params?.group) q.set('group', params.group)
    if (params?.start) q.set('start', params.start)
    if (params?.end) q.set('end', params.end)
    const suffix = q.toString() ? `?${q.toString()}` : ''
    return request<{ items: DownstreamDaily[] }>(`/api/profit/downstream/daily${suffix}`)
  },

  saveDownstreamDaily: (payload: { group: string; date: string; discount: number; note?: string }[]) =>
    request<{ saved: number }>('/api/profit/downstream/daily', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  deleteDownstreamDaily: (group: string, date: string) => {
    const q = new URLSearchParams({ group, date })
    return request<{ ok: boolean }>(`/api/profit/downstream/daily?${q.toString()}`, { method: 'DELETE' })
  },

  getFXRates: () => request<FXRateResponse>('/api/profit/fx'),

  saveFXRates: (payload: { date: string; rate: number }[]) =>
    request<{ saved: number }>('/api/profit/fx', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  saveDefaultFXRate: (rate: number) =>
    request<{ ok: boolean; rate: number }>('/api/profit/fx/default', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ rate }),
    }),

  deleteFXRate: (date: string) =>
    request<{ ok: boolean }>(`/api/profit/fx/${encodeURIComponent(date)}`, {
      method: 'DELETE',
    }),

  getProfitDaily: (start: string, end: string) =>
    request<ProfitSummary>(`/api/profit/daily?start=${start}&end=${end}`),

  refreshToday: () =>
    request<{
      ok: boolean
      date: string
      elapsed_ms: number
      local_elapsed_ms?: number
      pipi_refresh_elapsed_ms?: number
      pipi_refresh_error?: string
      pipi_sync_elapsed_ms?: number
      pipi_sync_error?: string
    }>('/api/refresh', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
    }),

  getRefreshStatus: () =>
    request<{ running: boolean }>('/api/refresh/status'),

  syncPipi: (payload?: { start?: string; end?: string; days?: number }) =>
    request<{ ok: boolean; start: string; end: string }>('/api/profit/pipi/sync', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload ?? {}),
    }),

  getPipiStatus: () =>
    request<{ configured: boolean; start?: string; end?: string; status?: string; last_sync_at?: number }>(
      '/api/profit/pipi/status'
    ),

  // ---- Local pool (KeyCapacity → Pool 上 Key tab) ----

  localPoolGetConfig: () =>
    request<LocalPoolConfig>('/api/local-pool/config'),

  localPoolSetConfig: (payload: Partial<LocalPoolConfig>) =>
    request<LocalPoolConfig>('/api/local-pool/config', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  localPoolGetRPM: () => request<{ rpm: number }>('/api/local-pool/rpm'),

  localPoolAllowedTypes: () =>
    request<{ limits: number[] }>('/api/local-pool/allowed-types'),

  localPoolEnqueue: (payload: {
    studio: string
    suffix: string
    type?: number
    unit_price_cny?: number
    models?: string
    channels: { key: string; quota_usd: number; unit_price_cny?: number }[]
  }) =>
    request<{ inserted: number; skipped: number; total: number }>('/api/local-pool/enqueue', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  localPoolList: (studio?: string, status?: string) => {
    const qs = new URLSearchParams()
    if (studio) qs.set('studio', studio)
    if (status) qs.set('status', status)
    const suffix = qs.toString()
    return request<{ items: LocalPendingKey[] }>(`/api/local-pool/queue${suffix ? '?' + suffix : ''}`)
  },

  localPoolDelete: (id: number) =>
    request<{ deleted: number }>(`/api/local-pool/pending/${id}`, { method: 'DELETE' }),

  // ---- Local model health scheduler (Model Health page) ----

  localHealthGetConfig: () => request<LocalHealthConfig>('/api/local-health/config'),

  localHealthSetConfig: (payload: Partial<LocalHealthConfig>) =>
    request<LocalHealthConfig>('/api/local-health/config', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  localHealthListRules: () => request<{ rules: LocalHealthRule[] }>('/api/local-health/rules'),

  localHealthCreateRule: (payload: Partial<LocalHealthRule>) =>
    request<LocalHealthRule>('/api/local-health/rules', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  localHealthUpdateRule: (id: number, payload: Partial<LocalHealthRule>) =>
    request<LocalHealthRule>(`/api/local-health/rules/${id}`, {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  localHealthDeleteRule: (id: number) =>
    request<{ ok: boolean }>(`/api/local-health/rules/${id}`, { method: 'DELETE' }),

  localHealthPreviewRule: (id: number) =>
    request<LocalHealthPreview>(`/api/local-health/rules/${id}/preview`),

  localHealthStatus: (params?: { state?: string; tag?: string; channel_id?: number; limit?: number }) => {
    const qs = new URLSearchParams()
    if (params?.state) qs.set('state', params.state)
    if (params?.tag) qs.set('tag', params.tag)
    if (params?.channel_id != null) qs.set('channel_id', String(params.channel_id))
    if (params?.limit != null) qs.set('limit', String(params.limit))
    const suffix = qs.toString()
    return request<LocalHealthStatus>(`/api/local-health/status${suffix ? '?' + suffix : ''}`)
  },

  localHealthEvents: (params?: { channel_id?: number; kind?: string; limit?: number }) => {
    const qs = new URLSearchParams()
    if (params?.channel_id != null) qs.set('channel_id', String(params.channel_id))
    if (params?.kind) qs.set('kind', params.kind)
    if (params?.limit != null) qs.set('limit', String(params.limit))
    const suffix = qs.toString()
    return request<{ events: LocalHealthEvent[] }>(`/api/local-health/events${suffix ? '?' + suffix : ''}`)
  },

  localHealthProbe: (payload: { channel_id: number; model: string }) =>
    request<{ class: string; message: string; error_code: string; seconds: number; http_code: number }>(
      '/api/local-health/probe',
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      },
    ),

  // ---- Model auto-cleanup (Model Cleanup page) ----
  // Log-driven: strips a model from channels that fail it outright (0 success +
  // "Operation not allowed" errors) within a window. No billed probes.

  modelCleanupGetConfig: () => request<ModelCleanupConfig>('/api/model-cleanup/config'),

  modelCleanupSetConfig: (payload: Partial<ModelCleanupConfig>) =>
    request<ModelCleanupConfig>('/api/model-cleanup/config', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  modelCleanupEvents: (params?: { channel_id?: number; kind?: string; limit?: number }) => {
    const qs = new URLSearchParams()
    if (params?.channel_id != null) qs.set('channel_id', String(params.channel_id))
    if (params?.kind) qs.set('kind', params.kind)
    if (params?.limit != null) qs.set('limit', String(params.limit))
    const suffix = qs.toString()
    return request<{ events: ModelCleanupEvent[] }>(`/api/model-cleanup/events${suffix ? '?' + suffix : ''}`)
  },

  modelCleanupStats: () =>
    request<{ stats: ModelCleanupStat[] }>('/api/model-cleanup/stats'),

  modelCleanupRunNow: () =>
    request<{ summary: ModelCleanupSummary; dry_run: boolean }>('/api/model-cleanup/run', { method: 'POST' }),

  // ---- Channel priority auto-tuning (Channel Priority page) ----

  chanPrioGetConfig: () => request<ChanPrioConfig>('/api/channel-priority/config'),

  chanPrioSetConfig: (payload: Partial<ChanPrioConfig>) =>
    request<ChanPrioConfig>('/api/channel-priority/config', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  chanPrioEvents: (params?: { channel_id?: number; action?: string; limit?: number }) => {
    const qs = new URLSearchParams()
    if (params?.channel_id != null) qs.set('channel_id', String(params.channel_id))
    if (params?.action) qs.set('action', params.action)
    if (params?.limit != null) qs.set('limit', String(params.limit))
    const suffix = qs.toString()
    return request<{ events: ChanPrioEvent[] }>(`/api/channel-priority/events${suffix ? '?' + suffix : ''}`)
  },

  chanPrioStatus: () =>
    request<{ demoted_count: number; demoted: ChanPrioDemoted[] }>('/api/channel-priority/status'),

  chanPrioRunNow: () =>
    request<{ summary: ChanPrioSummary; dry_run: boolean }>('/api/channel-priority/run', { method: 'POST' }),

  // Local Channel Sync: list stored credentials that can be stood up as
  // local channels, and sync a batch of them. Admin+ only (server gate).
  localSyncList: () =>
    request<{ items: SyncableCredential[] }>('/api/remote-newapi/local-sync/syncable'),

  localSync: (items: { profile_id: number; remote_channel_id: number }[]) =>
    request<{ results: LocalSyncResult[]; ok: number; total: number }>(
      '/api/remote-newapi/local-sync',
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ items }),
      },
    ),

  // Local → Remote sync: push local (studio-uploaded) channels up to a chosen
  // remote profile. syncable/create are Admin+; usage is studio-scoped on the
  // server so studio operators see only their own pushed keys' remote burn.
  localToRemoteSyncable: (profileID: number, opts?: { studio?: string; group?: string }) => {
    const qs = new URLSearchParams({ profile_id: String(profileID) })
    if (opts?.studio) qs.set('studio', opts.studio)
    if (opts?.group) qs.set('group', opts.group)
    return request<{ items: LocalToRemoteSyncable[] }>(`/api/local-remote-sync/syncable?${qs.toString()}`)
  },

  localToRemoteSync: (
    profileID: number,
    items: { local_channel_id: number }[],
    opts?: { group?: string; force?: boolean },
  ) =>
    request<{ results: LocalToRemoteResult[]; ok: number; total: number }>(
      '/api/local-remote-sync',
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          profile_id: profileID,
          items,
          ...(opts?.group ? { group: opts.group } : {}),
          ...(opts?.force ? { force: true } : {}),
        }),
      },
    ),

  localRemoteUsage: (opts?: { studio?: string; profile_id?: number; window_sec?: number }) => {
    const qs = new URLSearchParams()
    if (opts?.studio) qs.set('studio', opts.studio)
    if (opts?.profile_id != null) qs.set('profile_id', String(opts.profile_id))
    if (opts?.window_sec != null) qs.set('window_sec', String(opts.window_sec))
    const suffix = qs.toString()
    return request<{ items: LocalRemoteUsageRow[]; window_sec: number }>(
      `/api/local-remote-sync/usage${suffix ? '?' + suffix : ''}`,
    )
  },

  // Supplier Account portal. providers/models proxy the third-party portal;
  // accounts/metrics are scoped by role on the server (suppliers see only
  // their own uploads, admin+ see all; cost is stripped for suppliers).
  supplierProviders: () =>
    request<{ list: SupplierProvider[]; account_regions?: SupplierRegion[] }>(
      '/api/supplier-account/providers',
    ),

  supplierModels: () =>
    request<{ list: SupplierModel[] }>('/api/supplier-account/models'),

  supplierAccounts: () =>
    request<{ accounts: SupplierAccount[]; fx_rate: number }>('/api/supplier-account/accounts'),

  // Admin-only: pull the portal's account roster into the local table.
  supplierSyncAccounts: () =>
    request<{ synced: number; total: number }>('/api/supplier-account/sync', {
      method: 'POST',
    }),

  // Admin-only: set a per-account USD cost cap (0 clears it).
  supplierSetQuota: (id: number, quota_usd: number) =>
    request<{ id: number; quota_usd: number }>(`/api/supplier-account/accounts/${id}/quota`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ quota_usd }),
    }),

  supplierUploadAccount: (payload: {
    provider: string
    model: string
    api_key: string
    account_id?: string
    account_type?: number
    tpm?: string
    rpm?: string
    remark?: string
    // Azure only: model endpoint URL, forwarded upstream as adc_config={"url":...}.
    url?: string
    // AWS (aws_third) ARN mode: account register region + AWS region/account id,
    // plus a per-model ARN map forwarded upstream as adc_config={"arns":{...}}.
    region?: string
    aws_region?: string
    aws_project_id?: string
    arns?: Record<string, string>
  }) =>
    request<{ id: number; alias: string; msg: string }>('/api/supplier-account/accounts', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  supplierMetrics: (payload: { begin_time: string; end_time: string }) =>
    request<{ accounts: SupplierMetric[] }>('/api/supplier-account/metrics', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // Admin-only: read + write the OpenAPI token and the supplier-visible
  // provider allowlist. The token is never returned in full (last4 only).
  getSupplierSettings: () =>
    request<SupplierSettings>('/api/supplier-account/settings'),

  setSupplierSettings: (payload: {
    openapi_token?: string
    visible_providers?: string[]
    provider_defaults?: Record<string, SupplierProviderDefault>
    quota_webhook?: string
    fx_rate?: number
    quota_tick_sec?: number
    default_discount?: string
    default_tpm?: string
    default_rpm?: string
  }) =>
    request<SupplierSettings>('/api/supplier-account/settings', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // Per-provider default models + account type, for prefilling the upload
  // form. Available to suppliers too.
  getSupplierProviderDefaults: () =>
    request<{ defaults: Record<string, SupplierProviderDefault>; default_tpm?: string; default_rpm?: string }>('/api/supplier-account/provider-defaults'),

  // ---- KHub (pd-maas) proxy. All calls hit report-service, which forwards to
  // pd-maas with a shared server-side provider token. Gated to supplier_02 +
  // admin on the server. Responses carry the upstream { code, data, message }.

  // ---- CC Max (Claude OAuth) onboarding. Suppliers authorize their own
  // Claude accounts through their own socks5; the server uploads them to the
  // 账号资源录入 portal's claude lane. List + usage come from the portal, scoped
  // to the uploader server-side (admins see all).

  ccmaxOAuthStart: (proxy: CCMaxProxyInput) =>
    request<CCMaxOAuthStart>('/api/ccmax/oauth/start', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(proxy),
    }),

  // account_id (portal id) set ⇒ re-authorize that account (password may be
  // blank = unchanged) instead of uploading a new one.
  ccmaxSubmit: (payload: CCMaxSubmitForm & { state: string; code: string; account_id?: number }) =>
    request<{ id: number; alias: string; email: string; msg: string }>('/api/ccmax/oauth/submit', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  ccmaxOptions: () =>
    request<{ plans: string[]; register_locations: { value: string; label: string }[] | null }>('/api/ccmax/options'),

  ccmaxAccounts: () =>
    request<{ accounts: CCMaxAccount[]; fx_rate: number; upload_disabled: boolean }>('/api/ccmax/accounts'),

  // Failure reason as the portal records it (sync / check failure or the
  // Claude-side state such as 封号 / token 撤销).
  ccmaxAccountReason: (id: number) =>
    request<{ found: boolean; content: string }>(`/api/ccmax/accounts/${id}/reason`),

  ccmaxSetRemark: (id: number, remark: string) =>
    request<{ remark: string }>(`/api/ccmax/accounts/${id}/remark`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ remark }),
    }),

  getCCMaxSettings: () => request<CCMaxSettings>('/api/ccmax/settings'),

  setCCMaxSettings: (payload: { username?: string; password?: string; openapi_token?: string }) =>
    request<CCMaxSettings>('/api/ccmax/settings', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  ccmaxManagers: () => request<CCMaxManagers>('/api/ccmax/managers'),

  setCCMaxManagerMembers: (managerId: number, memberIds: number[]) =>
    request<{ id: number; member_ids: number[] }>(`/api/ccmax/managers/${managerId}/members`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ member_ids: memberIds }),
    }),

  ccmaxMembers: () =>
    request<{
      members: { id: number; username: string; status: number; created_at: number; upload_disabled: boolean }[]
    }>('/api/ccmax/members'),

  // disabled: bar that supplier_ccmax user from uploading new accounts
  // (re-authorizing existing ones stays allowed).
  setCCMaxMemberUpload: (id: number, disabled: boolean) =>
    request<{ id: number; upload_disabled: boolean }>(`/api/ccmax/members/${id}/upload`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ disabled }),
    }),

  // managerId: admin-only, assigns the new user to that ccmax_manager (0 = none);
  // a manager's new user is always assigned to them.
  createCCMaxMember: (username: string, managerId = 0) =>
    request<{ id: number; username: string; password: string }>('/api/ccmax/members', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ username, manager_id: managerId }),
    }),

  ccmaxUsers: () => request<CCMaxUsersStats>('/api/ccmax/users'),

  // from/to: UTC+8 dates (YYYY-MM-DD); omitted = this month.
  // party: also return that party's per-day, per-account detail.
  ccmaxSettlement: (from?: string, to?: string, party?: number) => {
    const q = new URLSearchParams()
    if (from) q.set('from', from)
    if (to) q.set('to', to)
    if (party) q.set('party', String(party))
    return request<CCMaxSettlement>(`/api/ccmax/settlement?${q}`)
  },
  // Admin: mark (settled=true) or unmark a party's days.
  ccmaxSettlementMark: (partyId: number, days: string[], settled: boolean) =>
    request<{ ok: boolean }>('/api/ccmax/settlement/mark', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ party_id: partyId, days, settled }),
    }),
  // Admin: re-pull the portal bill for [from, to] (days before today).
  ccmaxDailySync: (from: string, to: string) =>
    request<{ synced_through: string }>('/api/ccmax/daily/sync', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ from, to }),
    }),

  getCCMaxReportSettings: () => request<CCMaxReportSettings>('/api/ccmax/report/settings'),

  setCCMaxReportSettings: (payload: Partial<CCMaxReportSettings>) =>
    request<CCMaxReportSettings>('/api/ccmax/report/settings', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  pushCCMaxReport: () => request<{ text: string }>('/api/ccmax/report/push', { method: 'POST' }),

  keyhubCategories: () =>
    request<KeyhubEnvelope<KeyhubCategory[]>>('/api/keyhub/categories'),

  keyhubKeys: (params?: { page?: number; page_size?: number; category_code?: string; keyword?: string }) => {
    const qs = new URLSearchParams()
    if (params?.page != null) qs.set('page', String(params.page))
    if (params?.page_size != null) qs.set('page_size', String(params.page_size))
    if (params?.category_code) qs.set('category_code', params.category_code)
    if (params?.keyword) qs.set('keyword', params.keyword)
    const suffix = qs.toString()
    return request<KeyhubEnvelope<unknown>>(`/api/keyhub/keys${suffix ? '?' + suffix : ''}`)
  },

  keyhubImport: (payload: KeyhubImportPayload) =>
    request<KeyhubEnvelope<unknown>>('/api/keyhub/keys/import', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  keyhubUsageOverview: (start?: number | string, end?: number | string) => {
    const qs = new URLSearchParams()
    if (start != null && start !== '') qs.set('start_timestamp', String(start))
    if (end != null && end !== '') qs.set('end_timestamp', String(end))
    const suffix = qs.toString()
    return request<KeyhubEnvelope<KeyhubUsageOverview>>(`/api/keyhub/usage/overview${suffix ? '?' + suffix : ''}`)
  },

  keyhubUsageFilterOptions: () =>
    request<KeyhubEnvelope<KeyhubFilterOptions>>('/api/keyhub/usage/logs/filter-options'),

  keyhubUsageLogs: (query: KeyhubLogQuery) => {
    const suffix = keyhubLogQueryString(query)
    return request<KeyhubEnvelope<KeyhubLogsData>>(`/api/keyhub/usage/logs${suffix ? '?' + suffix : ''}`)
  },

  keyhubUsageLogStat: (query: KeyhubLogQuery) => {
    const suffix = keyhubLogQueryString(query)
    return request<KeyhubEnvelope<unknown>>(`/api/keyhub/usage/logs/stat${suffix ? '?' + suffix : ''}`)
  },

  // Per-category default models, readable by supplier_02 too.
  keyhubDefaultModels: () =>
    request<{ default_models: Record<string, string> }>('/api/keyhub/default-models'),

  // Admin-only connection settings.
  getKeyhubSettings: () => request<KeyhubSettings>('/api/keyhub/settings'),

  setKeyhubSettings: (payload: {
    base_url?: string
    username?: string
    password?: string
    default_models?: Record<string, string>
  }) =>
    request<KeyhubSettings>('/api/keyhub/settings', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // ---- 供给台 (GYNH) proxy. report-service holds one shared portal login;
  // the account list is scoped to the uploader server-side (admins see all).

  gynhOptions: () => request<GynhOptions>('/api/gynh/options'),

  gynhAccounts: () => request<{ accounts: GynhAccount[] }>('/api/gynh/accounts'),

  // Uploads ONE key; the page loops over the batch.
  gynhCreateAccount: (payload: GynhAccountPayload) =>
    request<{ id: number; msg: string }>('/api/gynh/accounts', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  gynhUsage: () => request<GynhUsage>('/api/gynh/usage'),

  // Estimated OpenAI usage tier per key, by index (tier null = probe failed).
  gynhTierProbe: (keys: string[]) =>
    request<{ results: { tier: number | null; http_status: number; error?: string }[] }>('/api/gynh/tier-probe', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ keys }),
    }),

  getGynhSettings: () => request<GynhSettings>('/api/gynh/settings'),

  setGynhSettings: (payload: { base_url?: string; username?: string; password?: string }) =>
    request<GynhSettings>('/api/gynh/settings', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // ---- mm-asl 供应商工作台 proxy. report-service holds one shared portal
  // login; submissions and usage are scoped to the uploader server-side
  // (admins see all).

  mmaslOptions: (provider?: string) => request<MmaslOptions>(`/api/mmasl/options${mmaslQuery({ provider })}`),

  mmaslProxyOptions: (provider: string, proxyType: string) =>
    request<{ list: { region: string; available: boolean }[] }>(
      `/api/mmasl/proxy-options${mmaslQuery({ provider, proxy_type: proxyType })}`,
    ),

  mmaslSubmissions: () =>
    request<{ mode: string; daily_quota: MmaslDailyQuota | null; list: MmaslSubmission[] }>('/api/mmasl/submissions'),

  // One key, or one 智谱 batch (answers {list}).
  mmaslSubmit: (payload: MmaslSubmissionPayload) =>
    request<MmaslSubmission & { list?: MmaslSubmission[] }>('/api/mmasl/submissions', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // 同步账号 ID (sync) or 继续提交 (send).
  mmaslSubmissionAction: (id: string, action: 'sync' | 'send') =>
    request<MmaslSubmission>(`/api/mmasl/submissions/${encodeURIComponent(id)}/${action}`, { method: 'POST' }),

  mmaslResources: () => request<{ resources: MmaslResource[] }>('/api/mmasl/resources'),

  mmaslBills: (q: { start: string; end: string; account_id?: string }) =>
    request<MmaslBills>(`/api/mmasl/usage/bills${mmaslQuery({ ...q, id_type: q.account_id ? 'internal' : undefined })}`),

  mmaslRealtime: (q: { start: string; end: string }) => request<MmaslRealtime>(`/api/mmasl/usage/realtime${mmaslQuery(q)}`),

  mmaslRequests: (q: { start: string; end: string; page: number; cursor?: string; account_id?: string }) =>
    request<MmaslRequests>(
      `/api/mmasl/usage/requests${mmaslQuery({ ...q, id_type: q.account_id ? 'internal' : 'provider' })}`,
    ),

  getMmaslSettings: () => request<MmaslSettings>('/api/mmasl/settings'),

  setMmaslSettings: (payload: { base_url?: string; username?: string; password?: string }) =>
    request<MmaslSettings>('/api/mmasl/settings', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // ---- 腾讯一站 (super admin) ----

  tencentUsers: () => request<{ list: TencentUser[] }>('/api/tencent/users'),

  // The server generates the password and returns it only in this response.
  createTencentUser: (payload: { username: string; studio: string; role: TencentUserRole; manager_id?: number }) =>
    request<TencentCreatedUser>('/api/tencent/users', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),

  // Live preview of a month (YYYY-MM) from the current source data.
  tencentStatementPreview: (month: string) =>
    request<TencentStatementPreview>(`/api/tencent/statement?month=${encodeURIComponent(month)}`),

  // Recomputes the month's source cache in the background (202); started is
  // false when a computation of the month is already running.
  recomputeTencentStatement: (month: string) =>
    request<TencentRecomputeResponse>(`/api/tencent/statement/recompute?month=${encodeURIComponent(month)}`, {
      method: 'POST',
    }),

  // The daily source-cache refresh time, "HH:MM" Beijing or "off".
  tencentSourceCacheSettings: () => request<{ time: string; last_day: string }>('/api/tencent/source-cache/settings'),

  // A month's statement config (its own, else the latest earlier month's,
  // else the built-in October one); from says which.
  tencentConfig: (month: string) => request<TencentConfigResponse>(`/api/tencent/config?month=${encodeURIComponent(month)}`),

  // Stores the whole config for the month; later months inherit it.
  setTencentConfig: (month: string, config: TencentMonthConfig) =>
    request<{ ok: boolean; config: TencentMonthConfig }>('/api/tencent/config', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ month, config }),
    }),

  // A month's (YYYY-MM, default this Beijing month) daily original cost per
  // platform / vendor / model, from the cache; super admin or tencent_viewer.
  tencentUsage: (month: string) => request<TencentUsageResponse>(`/api/tencent/usage?month=${encodeURIComponent(month)}`),

  // Recomputes the month's usage in the background (202, super admin).
  refreshTencentUsage: (month: string) =>
    request<{ month: string; computing: boolean; started: boolean; computed_at: number }>(
      `/api/tencent/usage/refresh?month=${encodeURIComponent(month)}`,
      { method: 'POST' },
    ),

  // The month's accounts and channels with their cost / discount, what is
  // missing, and the month's profit (super admin).
  tencentCosts: (month: string) => request<TencentCostsResponse>(`/api/tencent/costs?month=${encodeURIComponent(month)}`),

  // Sets account costs in one go; unit_price_cny null removes it.
  setTencentCosts: (items: TencentCostUpdate[]) =>
    request<{ ok: boolean; updated: number }>('/api/tencent/costs', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ items }),
    }),

  // Sets channel discounts, each from its effective date on.
  setTencentDiscounts: (items: { vendor: string; effective_date: string; discount: number }[]) =>
    request<{ ok: boolean; updated: number }>('/api/tencent/discounts', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ items }),
    }),

  // The 磨损率 taken off the gross downstream revenue (a fraction).
  tencentProfitSettings: () => request<{ loss_rate: number; default_loss_rate: number }>('/api/tencent/profit/settings'),

  setTencentProfitSettings: (lossRate: number) =>
    request<{ loss_rate: number; default_loss_rate: number }>('/api/tencent/profit/settings', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ loss_rate: lossRate }),
    }),

  deleteTencentDiscount: (vendor: string, effectiveDate: string) =>
    request<{ ok: boolean }>(
      `/api/tencent/discounts?vendor=${encodeURIComponent(vendor)}&effective_date=${encodeURIComponent(effectiveDate)}`,
      { method: 'DELETE' },
    ),

  // Whether the 账号 1 / 账号 2 portal logins are set up, and 账号 2's label.
  tencentSettings: () => request<TencentSettings>('/api/tencent/settings'),

  // 404 when the month has no snapshot yet.
  tencentSnapshot: (month: string) => request<TencentSnapshot>(`/api/tencent/statements/${month}`),

  // generate: first snapshot (draft); regenerate: drafts only; confirm: draft → confirmed.
  tencentSnapshotAction: (month: string, action: 'generate' | 'regenerate' | 'confirm') =>
    request<TencentSnapshot>(`/api/tencent/statements/${month}/${action}`, { method: 'POST' }),

  // xlsx download of a month's snapshot; vendor '' = the whole statement.
  tencentExportUrl: (month: string, vendor = '') =>
    withBase(`/api/tencent/statements/${month}/export${vendor ? `?vendor=${encodeURIComponent(vendor)}` : ''}`),

  pushTencentStatement: (month: string) =>
    request<{ month: string; status: string; rows: TencentPushRow[] }>('/api/tencent/statement-push', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ month }),
    }),

  tencentPushLogs: (limit = 50) => request<{ list: TencentPushLog[] }>(`/api/tencent/push-logs?limit=${limit}`),

  tencentPushSettings: () => request<TencentPushSettings>('/api/tencent/push-settings'),

  // Only the given sections / fields change; the others keep their stored values.
  setTencentPushSettings: (payload: TencentPushSettingsUpdate) =>
    request<TencentPushSettings>('/api/tencent/push-settings', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    }),
}

// One stored credential and its resolved local-channel target. Mirrors the
// backend syncableCredential struct (local_channel_sync.go). key_masked is
// "…" + last 8 chars; plaintext never leaves the server.
export type SyncableCredential = {
  profile_id: number
  profile_name: string
  remote_channel_id: number
  channel_type: number
  channel_type_name: string
  key_type: string
  region: string
  key_masked: string
  resolved_models: string
  resolved_group: string
  channel_name: string
  already_synced: boolean
  local_channel_id: number
  created_at: number
}

export type LocalSyncResult = {
  profile_id: number
  remote_channel_id: number
  ok: boolean
  skipped: boolean
  channel_id?: number
  error?: string
}

// Local → Remote sync. localToRemoteSyncable lists local channels eligible to
// push to a target profile (with already_synced state for that target); usage
// reports each pushed key's remote consumption.
export type LocalToRemoteSyncable = {
  local_channel_id: number
  name: string
  studio: string
  group: string
  models: string
  channel_type: number
  channel_type_name: string
  key_masked: string
  quota_usd?: number
  used_usd: number
  status: number
  already_synced: boolean
  remote_channel_id: number
}

export type LocalToRemoteResult = {
  local_channel_id: number
  profile_id: number
  ok: boolean
  skipped: boolean
  remote_channel_id?: number
  error?: string
}

export type LocalRemoteUsageRow = {
  local_channel_id: number
  profile_id: number
  profile_name: string
  remote_channel_id: number
  studio: string
  name: string
  remote_status: number
  remote_used_usd: number
  remote_quota_usd?: number
  remote_remaining_usd?: number
  remote_recent_usd?: number
  local_used_usd: number
  updated_at: number
}

export type LocalHealthConfig = {
  enabled: boolean
  tick_sec: number
  probe_batch: number
  bootstrap_batch: number
  probe_timeout_sec: number
  concurrency: number
  max_actions_per_tick: number
  // False when MAIN_SERVICE_URL / MAIN_SERVICE_TOKEN are missing — the
  // scheduler cannot run at all in that case.
  token_configured: boolean
}

export type LocalHealthRule = {
  id: number
  name: string
  match_tag: string
  // -1 means "any channel type".
  match_type: number
  match_group: string
  match_channel_ids: string
  // Empty falls back to the configured batch-create model list for the
  // channel's type.
  candidate_models: string
  enabled: boolean
  // enforce=false is observe-only: transitions are recorded but new-api is
  // never modified.
  enforce: boolean
  probe_interval_sec: number
  down_window_sec: number
  down_fail_min: number
  recover_ok_min: number
  created_at: number
  updated_at: number
}

export type LocalHealthPreview = {
  rule: LocalHealthRule
  channel_count: number
  pair_count: number
  // Every probe is a real billed upstream call — this is the number an
  // operator needs before enabling a rule.
  probes_per_day: number
  sample_channels: {
    channel_id: number
    name: string
    type: number
    status: number
    group: string
    tag: string
    current_models: string
    candidate_models: string
  }[]
  token_configured: boolean
}

export type LocalHealthItem = {
  channel_id: number
  model: string
  rule_id: number
  state: 'unknown' | 'up' | 'down' | 'unsupported'
  consecutive_ok: number
  consecutive_fail: number
  last_ok_at: number
  last_checked_at: number
  next_check_at: number
  last_class: string
  last_error: string
  last_latency_ms: number
  channel_name: string
  tag: string
  group: string
  channel_status: number
  channel_type: number
  in_models: boolean
  disabled_by_us: boolean
}

export type LocalHealthTick = {
  at: number
  probed: number
  ok: number
  model_down: number
  channel_down: number
  throttled: number
  neutral: number
  unsupported: number
  actions: number
  breaker_open: boolean
  duration_ms: number
}

export type LocalHealthStatus = {
  config: LocalHealthConfig
  items: LocalHealthItem[]
  state_counts: Record<string, number>
  // How far behind the due-queue is. A growing lag silently stretches the
  // configured down window.
  queue_lag_sec: number
  channels_disabled: number
  last_tick: LocalHealthTick
}

export type LocalHealthEvent = {
  id: number
  channel_id: number
  model: string
  rule_id: number
  kind: string
  detail: string
  dry_run: boolean
  created_at: number
}

export type LocalPoolConfig = {
  pool_interval_sec: number
  pool_batch_size: number
  auto_mode: boolean
  rpm_base: number
  rpm_min: number
  // Kept separate from batch_create_default_models so the Pool 上 Key
  // tab has its own model rotation independent of the classic
  // batch-create default.
  default_models: string
  // channels."group" value the scheduler uses when it inserts pool
  // rows. Snapshotted per-pending-row at enqueue so a mid-flight
  // change doesn't retarget already-queued keys. Empty → 'default'.
  default_group: string
  // Per-studio channel-type allowlist. A studio absent from the map (or with
  // an empty list) is unrestricted. Supported types: 14 Anthropic, 20 OpenRouter.
  studio_type_limits?: Record<string, number[]>
}

export type LocalPendingKey = {
  id: number
  studio: string
  suffix: string
  key_masked: string
  quota_usd: number
  unit_price_cny?: number | null
  models: string
  group_name: string
  status: 'pending' | 'active' | 'used' | 'failed'
  priority: number
  channel_id: number
  attempts: number
  failed_reason?: string
  created_at: number
  updated_at: number
}

// Either a pasted url (socks5://user:pass@host:port; wins when set) or the
// separate fields.
export type CCMaxProxyInput = {
  url: string
  host: string
  port: string
  username: string
  password: string
}

// Response of POST /api/ccmax/oauth/start: the authorize URL plus the socks5
// exit (as seen by ip-api.com) so the supplier can sanity-check the region.
export type CCMaxOAuthStart = {
  auth_url: string
  state: string
  exit_ip: string
  country: string
  timezone: string
}

// Required portal fields for a claude 上号 besides the credential (filled
// server-side from the OAuth result). Dates are YYYY-MM-DD.
export type CCMaxSubmitForm = {
  plan: string
  account: string
  password: string
  register_location: string
  register_time: string
  plan_start_time: string
  plan_end_time: string
}

// A portal claude account, trimmed server-side (credential/password stripped).
// id is the portal account id (matches SupplierMetric.aid).
export type CCMaxAccount = {
  id: number
  alias: string
  account: string
  status: string
  plan: string
  register_location: string
  plan_end_time: string
  register_time: string
  plan_start_time: string
  created_at: string
  // Uploader username; admin only.
  username?: string
  // Local note; editable only for accounts uploaded through this page.
  remark: string
  remark_editable: boolean
  // Cumulative usage as the portal reports it on the roster. cost_rmb is yuan.
  // The *_used_percent values are fractions (0.04 = 4%) despite the name.
  input_tokens: number
  output_tokens: number
  cost_rmb: number
  five_hour_used_percent: number
  week_used_percent: number
  // Window reset times, unix seconds (0 = unknown).
  five_hour_reset_at: number
  week_reset_at: number
  // Proxy host:port of the last credential uploaded through this page.
  proxy_display: string
}

// GET /api/ccmax/managers: each ccmax_manager with the supplier_ccmax users
// they may see, plus every supplier_ccmax user to pick from.
export type CCMaxManagers = {
  managers: { id: number; username: string; member_ids: number[] }[]
  suppliers: { id: number; username: string }[]
}

// GET /api/ccmax/users: every supplier_ccmax user with their accounts' usage.
// month_cost_rmb covers month_from ~ month_to (UTC+8).
export type CCMaxUserStats = {
  id: number
  username: string
  status: number
  created_at: number
  managers: { id: number; username: string }[]
  accounts: number
  serving: number
  input_tokens: number
  output_tokens: number
  cost_rmb: number
  month_cost_rmb: number
}

export type CCMaxUsersStats = {
  users: CCMaxUserStats[]
  fx_rate: number
  month_from: string
  month_to: string
}

// GET /api/ccmax/settlement: portal daily bills (original price, ¥) summed
// over from~to per settlement party — a ccmax_manager (all its 号商) or a 号商
// with no manager. days lists each day with a non-zero bill and whether it is
// settled (settled_rmb = the bill when marked). Days after synced_through have
// no bill yet (yesterday is pulled daily at bill_hour, UTC+8).
export type CCMaxSettlementParty = {
  id: number
  username: string
  kind: 'manager' | 'user'
  cost_rmb: number
  settled_rmb: number
  unsettled_rmb: number
  days: { ds: string; cost_rmb: number; settled: boolean; settled_rmb: number; settled_at: number }[]
  members: {
    id: number
    username: string
    cost_rmb: number
    accounts: { id: number; account: string; alias: string; cost_rmb: number }[]
  }[]
}

export type CCMaxSettlementDetail = {
  ds: string
  user_id: number
  username: string
  account_id: number
  account: string
  alias: string
  cost_rmb: number
}

export type CCMaxSettlement = {
  from: string
  to: string
  synced_through: string
  bill_hour: number
  fx_rate: number
  parties: CCMaxSettlementParty[]
  detail?: CCMaxSettlementDetail[]
}

// Lark push of CC Max totals: webhook ('' = off) + push hours (UTC+8, "10,22").
export type CCMaxReportSettings = {
  webhook: string
  hours: string
}

export type CCMaxSettings = {
  username: string
  password_set: boolean
  openapi_token_set: boolean
  openapi_token_last4: string
}

// ---- 腾讯一站 ----

// The roles 腾讯一站 creates: 账号 1, CCMax 号商, CCMax Manager.
export type TencentUserRole = 'supplier_01' | 'supplier_ccmax' | 'ccmax_manager'
// third_party = 账号 1, supplier2 = 账号 2.
export type TencentPlatform = 'third_party' | 'supplier2' | 'ccmax'

export type TencentUser = {
  id: number
  username: string
  studio: string
  role: number
  role_name: string
  platforms: TencentPlatform[]
  status: number
  created_at: number
  supplier_accounts: number
  ccmax_accounts: number
  // 账号 2 accounts assigned to the user (rs_supplier2_owner).
  supplier2_accounts: number
  manager_id: number
  manager_username: string
  members: number
}

export type TencentCreatedUser = {
  id: number
  username: string
  studio: string
  role: TencentUserRole
  manager_id: number
  password: string
  studio_shared_with: string[]
}

export type TencentPricing = 'usd' | 'ccmax' | 'rmb'

// One column C vendor's pricing on the statement.
export type TencentVendorConfig = {
  vendor: string
  pricing: TencentPricing
  discount: number | null // I as a fraction; null = not agreed yet
  tax_text: string // H
  note: string // 汇总表 备注
  label: string // the discount's name in the parameter block
}

export type TencentMonthConfig = {
  company: string // A
  boc_rate: number // K: BOC USD selling rate
  boc_rate_date: string // YYYY-MM-DD
  ccmax_divisor: number
  vendors: TencentVendorConfig[]
}

export type TencentConfigResponse = {
  month: string
  config: TencentMonthConfig
  from: 'month' | 'inherit' | 'default'
  inherited: string
  default_rate_date: string
  boc_rate_source_url: string
}

// One 「API账单」 row (template columns A–M). official / tencent / invoice_rmb
// are G / J / L at full precision in the row's currency.
export type TencentLine = {
  line_key: string
  // proxy only on months confirmed before New API Proxy was retired.
  platform: TencentPlatform | 'proxy'
  pricing: TencentPricing
  supplier: string
  bill_month: number
  vendor: string
  model: string
  account_id: string
  key: string
  official: number
  tax_rate: string
  discount: number
  tencent: number
  ref_fx_rate: number
  invoice_rmb: number
  bill_name: string
  source: string
}

// One 「汇总表」 row: a vendor's G and its L rounded to the cent.
export type TencentSummaryRow = {
  supplier: string
  bill_month: number
  vendor: string
  pricing: TencentPricing
  official: number
  invoice_rmb: number
  note: string
  source: string
  lines: number
}

export type TencentStatementPreview = {
  month: string
  bill_month: number
  config: TencentMonthConfig
  headers: string[]
  summary_headers: string[]
  lines: TencentLine[]
  summary: TencentSummaryRow[]
  total_invoice_rmb: number
  warnings: string[]
  // cache: priced from the daily source cache with the current config;
  // live: read just now (?live=1).
  source: 'cache' | 'live'
  // When the sources were read (unix seconds); 0 = never computed yet.
  computed_at: number
  // A background computation of the month is running.
  computing: boolean
  // Why the last computation failed (the previous data stays).
  cache_error?: string
}

// One Beijing day's original cost (RMB, before discounts) of a platform's
// vendor and model.
export type TencentUsageRow = {
  day: string
  platform: TencentPlatform
  vendor: string
  model: string
  cost: number
}

// A cost in RMB and in USD at the report's fx rate.
export type TencentUsageAmount = { rmb: number; usd: number }

// A platform's or vendor's month total and its daily costs (aligned with days).
export type TencentUsageGroup = {
  key: string
  label: string
  total: TencentUsageAmount
  daily: TencentUsageAmount[]
}

export type TencentUsageReport = {
  month: string
  days: string[] // the 1st to today, or the whole month once it is over
  rows: TencentUsageRow[]
  by_platform: TencentUsageGroup[]
  by_vendor: TencentUsageGroup[]
  daily_totals: TencentUsageAmount[]
  total: TencentUsageAmount
  today: TencentUsageAmount | null // null unless the month is the current one
  fx_rate: number
}

export type TencentUsageResponse = {
  report: TencentUsageReport
  warnings: string[]
  computed_at: number // 0 = never computed yet
  computing: boolean
  cache_error: string
}

// USD figures of the profit report (used = original price).
// revenue_usd is the actual revenue: gross_revenue_usd less loss_usd (the
// 磨损 of payment terms, exchange and invoicing).
export type TencentProfitAmount = {
  used_usd: number
  cost_usd: number
  gross_revenue_usd: number
  loss_usd: number
  revenue_usd: number
  profit_usd: number
  profit_rate: number
}

export type TencentProfitLine = TencentProfitAmount & {
  key: string
  label: string
  platform?: string
  platform_label?: string
  vendor?: string
  account?: string
  account_name?: string
  unit_price_cny?: number
  missing_cost: boolean
  missing_discount: boolean
  daily: TencentProfitAmount[]
}

export type TencentProfitReport = {
  from: string
  to: string
  fx_rate: number
  loss_rate: number
  days: string[]
  daily: (TencentProfitAmount & { date: string })[]
  total: TencentProfitAmount
  by_platform: TencentProfitLine[]
  by_channel: TencentProfitLine[]
  by_account: TencentProfitLine[]
  missing_cost: { platform: string; platform_label: string; account: string; account_name: string; used_usd: number }[]
  missing_discount: { vendor: string; days: string[]; used_usd: number }[]
  warnings: string[]
}

export type TencentCostAccount = {
  platform: TencentPlatform
  platform_label: string
  account_id: string
  account_name: string
  vendors: string
  used_usd: number
  unit_price_cny: number | null
  updated_at: number
  missing: boolean
}

export type TencentDatedDiscount = { effective_date: string; discount: number; updated_at: number }

export type TencentCostChannel = {
  vendor: string
  used_usd: number
  current_discount: number | null
  history: TencentDatedDiscount[]
  missing: boolean
  missing_days: string[]
}

export type TencentCostsResponse = {
  month: string
  fx_rate: number
  computing: boolean
  accounts: TencentCostAccount[]
  channels: TencentCostChannel[]
  profit: TencentProfitReport
  platforms: Record<string, string>
}

export type TencentCostUpdate = {
  platform: TencentPlatform
  account_id: string
  account_name?: string
  unit_price_cny: number | null
}

export type TencentRecomputeResponse = {
  month: string
  computing: boolean
  started: boolean
  computed_at: number
  duration_ms: number
  error: string
}

export type TencentSnapshot = {
  statement: {
    month: string
    status: 'draft' | 'confirmed'
    meta: { month: string; config: TencentMonthConfig; ccmax_first_account: number }
    warnings: string[] | null
    lines: number
    generated_at: number
    confirmed_at: number
  }
  lines: TencentLine[]
  summary: TencentSummaryRow[]
  total_invoice_rmb: number
}

// One Lark card row: a vendor's G (in its currency) and L.
export type TencentPushRow = {
  vendor: string
  pricing: TencentPricing
  lines: number
  official: number
  invoice_rmb: number
}

export type TencentPushLog = {
  id: number
  kind: string
  trigger: 'manual' | 'schedule'
  month: string
  ok: boolean
  error: string
  created_at: number
}

export type TencentStatementPushSettings = {
  webhook: string
  enabled: boolean
  day: number
  hour: number
  base_url: string
}

export type TencentPushSettings = {
  statement: TencentStatementPushSettings
  statement_last_month: string
  supplier_quota: { webhook_set: boolean; webhook_last4: string }
  ccmax_report: { webhook: string; hours: string }
  ops_daily_spend: { enabled: boolean; webhook: string; daily_spend: boolean; daily_spend_hour: number }
}

export type TencentPushSettingsUpdate = {
  statement?: Partial<TencentStatementPushSettings>
  supplier_quota_webhook?: string
  ccmax_report?: { webhook?: string; hours?: string }
  ops_daily_spend?: { enabled?: boolean; webhook?: string; daily_spend?: boolean; daily_spend_hour?: number }
}

export type TencentSettings = {
  supplier1_configured: boolean
  supplier2_configured: boolean
  supplier2_label: string
  system_fx_rate: number
  upload_discount_pct: number
}
