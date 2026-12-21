import { useEffect, useMemo, useState } from 'react'
import { useSearchParams } from 'react-router-dom'
import Layout from '../components/Layout'
import SupplierRecordLog from '../components/SupplierRecordLog'
import SupplierSecondary, { SupplierReportCard } from '../components/SupplierSecondary'
import SummaryCards from '../components/SummaryCards'
import FailReasonModal, { FailBadge } from '../components/FailReasonModal'
import { withBase } from '../basePath'
import {
  api,
  ROLE_ADMIN,
  type SupplierAccount,
  type SupplierMetric,
  type SupplierMetricSummary,
  type SupplierMetricTotals,
  type SupplierModel,
  type SupplierProvider,
  type SupplierProviderDefault,
  type SupplierRegion,
  type SupplierSettings,
} from '../api'

// Supplier Account portal page.
//
//   - supplier_01 (role=4) uploads keys to the third-party account portal and
//     sees ONLY their own accounts + realtime usage (incl. cost).
//   - admin / super_admin see every studio's accounts (+ owner identity)
//     and can upload too.
//
// The supplier/company name embedded in the portal alias is masked server-side
// for everyone; the raw name never reaches this page.
//
// Server enforces the scoping; the `isAdmin` flag here only drives which
// columns are rendered. Uploadable providers: "keyonly" (API key only),
// "azure" (API key + model URL), and "aws" (API key + per-model ARN, ARN mode).

// Local provider of CF OpenRouter uploads (Cloudflare token -> OpenRouter BYOK
// key, uploaded under the 号池's openrouter provider).
const CF_OPENROUTER = 'cf_openrouter'

const ACCOUNT_TYPE_LABELS: Record<number, string> = { 0: '普通', 1: '速刷号' }

// Client-side fallback for the 账号上号 TPM/RPM prefill, used until the server
// config loads. The authoritative defaults are admin-configurable and returned
// by the provider-defaults / settings endpoints.
const DEFAULT_TPM = '4000000000'
const DEFAULT_RPM = '10000'

const STATUS_LABELS: Record<string, string> = {
  online: '在线',
  offline: '离线',
  wait_check: '待验证',
  check_fail: '验证失败',
  store: '入库',
  arrearage: '欠费',
}

// Format a Date as the portal's expected "2006-01-02 15:04:05" local string.
function fmtLocal(d: Date): string {
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}

function todayStart(): string {
  const d = new Date()
  d.setHours(0, 0, 0, 0)
  return fmtLocal(d)
}

function validAccountProxyUrl(value: string): boolean {
  // URL normalizes paths, empty ports and some whitespace. Check the literal
  // authority first so validation describes exactly what we send to the portal.
  const proxyAuthority = /^(?:https?|socks5h?):\/\/[^\s/?#\\]+\/?$/i
  const invalidEscapeOrControl = /%(?![0-9a-f]{2})|[\x00-\x1f\x7f]/i
  if (!proxyAuthority.test(value) || invalidEscapeOrControl.test(value) || /:\/?$/.test(value)) {
    return false
  }
  try {
    const url = new URL(value)
    if (!url.hostname || url.port === '0') return false
    return !url.protocol.startsWith('socks') || Boolean(url.port)
  } catch {
    return false
  }
}

// statusBadge renders a metrics status; with onFailClick a 验证失败 badge opens
// the portal's failure reason.
function statusBadge(status: string, onFailClick?: () => void) {
  const label = STATUS_LABELS[status] || status || '—'
  if (status === 'check_fail' && onFailClick) return <FailBadge label={label} onClick={onFailClick} />
  const tone =
    status === 'online'
      ? 'bg-[#E6F4EE] text-success border-[#CDE9DC]'
      : status === 'check_fail' || status === 'arrearage'
        ? 'bg-red-50 text-red-700 border-red-200'
        : status === 'wait_check'
          ? 'bg-[#FBF0DC] text-warning border-[#F0DFBB]'
          : 'bg-canvas text-secondary border-border'
  return <span className={`inline-block px-2 py-0.5 rounded text-[11px] border ${tone}`}>{label}</span>
}

type Tab = 'accounts' | 'logs' | 'secondary'

const TABS: { id: Tab; label: string }[] = [
  { id: 'accounts', label: '账号上号' },
  { id: 'logs', label: '使用日志' },
]

// 账号 2 (second portal login) tab: admin-only, label set by the admin.
const SECONDARY_TAB = 'secondary'

// Bill cost arrives in RMB; the page shows USD like the per-account column.
function fmtUsd(costRMB: number | null, fxRate: number): string {
  return costRMB != null ? `$${(costRMB / fxRate).toFixed(2)}` : '—'
}

// success_rate is already a percentage, as in the account rows.
function fmtRate(rate: number | null): string {
  return rate != null ? `${rate.toFixed(2)}%` : '—'
}

// Subtotal table for one grouping of the metrics summary (supplier or provider).
function MetricTotalsTable({
  title,
  rows,
  fxRate,
}: {
  title: string
  rows: { key: string; label: string; totals: SupplierMetricTotals }[]
  fxRate: number
}) {
  return (
    <div className="border border-gray-200 rounded-md overflow-x-auto">
      <div className="px-3 py-2 text-xs font-semibold border-b border-gray-200 bg-gray-50">{title}</div>
      <table className="w-full text-xs border-collapse">
        <thead>
          <tr className="text-left border-b border-gray-200">
            <th className="py-1.5 px-3 mono-label">名称</th>
            <th className="py-1.5 px-3 mono-label text-right">账号</th>
            <th className="py-1.5 px-3 mono-label text-right">请求数</th>
            <th className="py-1.5 px-3 mono-label text-right">Prompt</th>
            <th className="py-1.5 px-3 mono-label text-right">Completion</th>
            <th className="py-1.5 px-3 mono-label text-right">成本($)</th>
            <th className="py-1.5 px-3 mono-label text-right">成功率</th>
          </tr>
        </thead>
        <tbody>
          {rows.length === 0 ? (
            <tr>
              <td colSpan={7} className="py-3 px-3 text-center text-gray-400">暂无数据</td>
            </tr>
          ) : (
            rows.map(r => (
              <tr key={r.key} className="border-b border-gray-100">
                <td className="py-1.5 px-3">{r.label}</td>
                <td className="py-1.5 px-3 text-right tabular-nums">{r.totals.accounts.toLocaleString()}</td>
                <td className="py-1.5 px-3 text-right tabular-nums">{r.totals.requests.toLocaleString()}</td>
                <td className="py-1.5 px-3 text-right tabular-nums">{r.totals.prompt_tokens.toLocaleString()}</td>
                <td className="py-1.5 px-3 text-right tabular-nums">{r.totals.completion_tokens.toLocaleString()}</td>
                <td className="py-1.5 px-3 text-right tabular-nums">{fmtUsd(r.totals.cost, fxRate)}</td>
                <td className="py-1.5 px-3 text-right tabular-nums">{fmtRate(r.totals.success_rate)}</td>
              </tr>
            ))
          )}
        </tbody>
      </table>
    </div>
  )
}

export default function SupplierAccounts() {
  const [params, setParams] = useSearchParams()
  const [isAdmin, setIsAdmin] = useState(false)
  // 验证失败 account whose portal reason is shown in the modal.
  const [failTarget, setFailTarget] = useState<{ id: number; alias: string } | null>(null)
  const [secondaryLabel, setSecondaryLabel] = useState('账号 2')
  const visibleTabs = isAdmin ? [...TABS, { id: SECONDARY_TAB as Tab, label: secondaryLabel }] : TABS
  const tab = (visibleTabs.some(t => t.id === params.get('tab')) ? params.get('tab') : 'accounts') as Tab
  const [openapiReady, setOpenapiReady] = useState(true)
  const [providers, setProviders] = useState<SupplierProvider[]>([])
  const [accountRegions, setAccountRegions] = useState<SupplierRegion[]>([])
  const [models, setModels] = useState<SupplierModel[]>([])
  const [bootErr, setBootErr] = useState<string | null>(null)

  // Submit form state.
  const [provider, setProvider] = useState('')
  const [selectedModels, setSelectedModels] = useState<Set<string>>(new Set())
  const [modelSearch, setModelSearch] = useState('')
  const [apiKey, setApiKey] = useState('')
  const [cfAccountId, setCfAccountId] = useState('')
  const [proxyUrl, setProxyUrl] = useState('')
  const [proxyRegion, setProxyRegion] = useState('')
  // Azure model endpoint URL, shared by every selected model. resource_name is
  // derived from its first hostname label upstream.
  const [modelUrl, setModelUrl] = useState('')
  // AWS (aws_third) ARN mode: account register region, optional AWS region /
  // account id (auto-derived from ARN when blank), and a per-model ARN map.
  const [awsRegion, setAwsRegion] = useState('')
  const [regionValue, setRegionValue] = useState('')
  const [awsProjectId, setAwsProjectId] = useState('')
  const [arns, setArns] = useState<Record<string, string>>({})
  const [accountType, setAccountType] = useState(0)
  const [tpm, setTpm] = useState(DEFAULT_TPM)
  const [rpm, setRpm] = useState(DEFAULT_RPM)
  // Admin-configured defaults for the TPM/RPM prefill (reset target on submit).
  const [defaultTpm, setDefaultTpm] = useState(DEFAULT_TPM)
  const [defaultRpm, setDefaultRpm] = useState(DEFAULT_RPM)
  const [remark, setRemark] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [submitProgress, setSubmitProgress] = useState('')
  const [submitMsg, setSubmitMsg] = useState<string | null>(null)
  const [submitErr, setSubmitErr] = useState<string | null>(null)

  // History + metrics.
  const [accounts, setAccounts] = useState<SupplierAccount[]>([])
  const [metrics, setMetrics] = useState<Record<number, SupplierMetric>>({})
  const [beginTime, setBeginTime] = useState(todayStart())
  const [endTime, setEndTime] = useState(fmtLocal(new Date()))
  const [loadingMetrics, setLoadingMetrics] = useState(false)
  const [metricsErr, setMetricsErr] = useState<string | null>(null)
  // Usage filters ('' = all). The supplier filter is admin-only; the server
  // ignores it for suppliers anyway. The list and the summary follow both.
  const [filterSupplier, setFilterSupplier] = useState('')
  const [filterProvider, setFilterProvider] = useState('')
  const [summary, setSummary] = useState<SupplierMetricSummary | null>(null)

  // RMB->USD divisor (from the accounts response); cost/quota are shown in USD.
  const [fxRate, setFxRate] = useState(7.2)

  // Sync-from-portal (admin) + per-account quota editing.
  const [syncing, setSyncing] = useState(false)
  const [syncMsg, setSyncMsg] = useState<string | null>(null)
  const [quotaDrafts, setQuotaDrafts] = useState<Record<number, string>>({})
  const [savingQuota, setSavingQuota] = useState<number | null>(null)

  // Admin settings: OpenAPI token + provider visibility. Collapsed by default
  // to keep the page focused on accounts; admins expand it when needed.
  const [settingsOpen, setSettingsOpen] = useState(false)
  const [settings, setSettings] = useState<SupplierSettings | null>(null)
  const [tokenInput, setTokenInput] = useState('')
  const [visibleSet, setVisibleSet] = useState<Set<string>>(new Set())
  const [savingToken, setSavingToken] = useState(false)
  const [savingVis, setSavingVis] = useState(false)
  const [webhookInput, setWebhookInput] = useState('')
  const [savingWebhook, setSavingWebhook] = useState(false)
  const [proxyInput, setProxyInput] = useState('')
  const [savingProxy, setSavingProxy] = useState(false)
  // OpenRouter management key (CF OpenRouter uploads) + optional per-key limit.
  const [orKeyInput, setOrKeyInput] = useState('')
  const [orLimitInput, setOrLimitInput] = useState('')
  const [savingOr, setSavingOr] = useState(false)
  const [fxInput, setFxInput] = useState('')
  const [savingFx, setSavingFx] = useState(false)
  const [tickInput, setTickInput] = useState('')
  const [savingTick, setSavingTick] = useState(false)
  const [discountInput, setDiscountInput] = useState('')
  const [savingDiscount, setSavingDiscount] = useState(false)
  const [tpmInput, setTpmInput] = useState('')
  const [rpmInput, setRpmInput] = useState('')
  const [savingLimits, setSavingLimits] = useState(false)
  const [settingsMsg, setSettingsMsg] = useState<string | null>(null)
  const [settingsErr, setSettingsErr] = useState<string | null>(null)

  // Per-provider defaults: formDefaults prefills the upload form (all users);
  // defaultsDraft is the admin editor's working copy.
  const [formDefaults, setFormDefaults] = useState<Record<string, SupplierProviderDefault>>({})
  const [defaultsDraft, setDefaultsDraft] = useState<Record<string, SupplierProviderDefault>>({})
  const [defProvider, setDefProvider] = useState('')
  const [savingDefaults, setSavingDefaults] = useState(false)

  // Providers uploadable through this portal: pure API-key vendors, Azure (API
  // key + model URL), and AWS Bedrock (API key + per-model ARN, ARN mode).
  const uploadableProviders = useMemo(
    () => providers.filter(p => p.shape === 'keyonly' || p.shape === 'azure' || p.shape === 'aws'),
    [providers],
  )

  // A local choice such as CF OpenRouter offers its 号池 provider's models.
  const providerModels = useMemo(() => {
    const source = providers.find(p => p.name === provider)?.model_provider || provider
    const list = models.filter(m => m.provider === source)
    const q = modelSearch.trim().toLowerCase()
    if (!q) return list
    return list.filter(m => (m.model_name || m.value || '').toLowerCase().includes(q))
  }, [models, providers, provider, modelSearch])

  const selectedProvider = uploadableProviders.find(p => p.name === provider)
  // Azure providers additionally require a model URL; 速刷号 is not supported for
  // them upstream, so the form pins them to 普通号.
  const isAzure = selectedProvider?.shape === 'azure'
  // CF OpenRouter: the key is a Cloudflare API token; the server turns it into
  // an OpenRouter key (BYOK) and uploads that. Unusable until the admin sets
  // the OpenRouter management key (ready=false).
  const isCFOpenRouter = provider === CF_OPENROUTER
  const cfOpenRouterOffered = providers.find(p => p.name === CF_OPENROUTER)
  // AWS (aws_third) ARN mode: needs a register region, a per-model ARN map, and
  // AWS region / account id (auto-derived from the first ARN when blank). No 速刷号.
  const isAws = selectedProvider?.shape === 'aws'
  // First label of an ARN identifies its region (index 3) and account id
  // (index 4): arn:aws:bedrock:<region>:<account>:inference-profile/...
  const arnRegion = (arn: string) => (arn.trim().split(':')[3] || '').trim()
  const arnAccount = (arn: string) => (arn.trim().split(':')[4] || '').trim()
  // resource_name preview: first label of the URL host (e.g.
  // https://foo-bar.cognitiveservices.azure.com/... -> "foo-bar"). Upstream does
  // the authoritative extraction; this is only a hint for the operator.
  const resourceName = useMemo(() => {
    const u = modelUrl.trim()
    if (!u) return ''
    try {
      return new URL(u).hostname.split('.')[0] || ''
    } catch {
      return ''
    }
  }, [modelUrl])

  // Filter options come from the accounts the caller can see; providers also
  // include the portal's list so a type with no accounts yet can be picked.
  const supplierOptions = useMemo(() => {
    const seen = new Map<number, string>()
    for (const a of accounts) {
      if (!seen.has(a.uploaded_by)) {
        seen.set(a.uploaded_by, [a.studio, a.username || `uid ${a.uploaded_by}`].filter(Boolean).join(' / '))
      }
    }
    return [...seen].map(([id, label]) => ({ id, label }))
  }, [accounts])
  const providerOptions = useMemo(() => {
    const names = new Map<string, string>()
    for (const name of [...providers.map(p => p.name), ...accounts.map(a => a.provider)]) {
      const key = name.trim().toLowerCase()
      if (key && !names.has(key)) names.set(key, name.trim())
    }
    return [...names.values()]
  }, [providers, accounts])
  // Same matching as the server: exact owner, provider case-insensitive.
  const visibleAccounts = useMemo(
    () =>
      accounts.filter(
        a =>
          (!isAdmin || !filterSupplier || String(a.uploaded_by) === filterSupplier) &&
          (!filterProvider || a.provider.trim().toLowerCase() === filterProvider.trim().toLowerCase()),
      ),
    [accounts, isAdmin, filterSupplier, filterProvider],
  )

  async function loadAccounts() {
    try {
      const res = await api.supplierAccounts()
      const list = res.accounts || []
      setAccounts(list)
      if (typeof res.fx_rate === 'number' && res.fx_rate > 0) setFxRate(res.fx_rate)
      const drafts: Record<number, string> = {}
      for (const a of list) drafts[a.id] = a.quota_usd > 0 ? String(a.quota_usd) : ''
      setQuotaDrafts(drafts)
    } catch (e: any) {
      setMetricsErr(e?.message || String(e))
    }
  }

  useEffect(() => {
    void (async () => {
      let admin = false
      try {
        const me = await api.getAuthMe()
        admin = (me?.role ?? 0) >= ROLE_ADMIN
        setIsAdmin(admin)
        if (admin) {
          api.supplier2Settings().then(s => setSecondaryLabel(s.label || '账号 2')).catch(() => {})
        }
      } catch {
        /* role defaults to non-admin */
      }
      try {
        const cfg = await fetch(withBase('/api/auth/config')).then(r => r.json())
        setOpenapiReady(cfg?.supplier_account_openapi_ready === true)
      } catch {
        /* leave optimistic; upload/metrics will surface a 503 if not ready */
      }
      try {
        const d = await api.getSupplierProviderDefaults()
        setFormDefaults(d.defaults || {})
        if (d.default_tpm) {
          setDefaultTpm(d.default_tpm)
          setTpm(d.default_tpm)
        }
        if (d.default_rpm) {
          setDefaultRpm(d.default_rpm)
          setRpm(d.default_rpm)
        }
      } catch {
        /* form just won't prefill */
      }
      if (admin) {
        try {
          const s = await api.getSupplierSettings()
          setSettings(s)
          setVisibleSet(new Set(s.visible_providers || []))
          setDefaultsDraft(s.provider_defaults || {})
          if (typeof s.fx_rate === 'number' && s.fx_rate > 0) {
            setFxRate(s.fx_rate)
            setFxInput(String(s.fx_rate))
          }
          if (typeof s.quota_tick_sec === 'number' && s.quota_tick_sec > 0) {
            setTickInput(String(s.quota_tick_sec))
          }
          if (s.default_discount) {
            setDiscountInput(s.default_discount)
          }
          if (s.default_tpm) setTpmInput(s.default_tpm)
          if (s.default_rpm) setRpmInput(s.default_rpm)
          setOrLimitInput(s.openrouter_key_limit || '')
        } catch {
          /* settings panel just won't prefill */
        }
      }
      try {
        const [prov, mod] = await Promise.all([api.supplierProviders(), api.supplierModels()])
        setProviders(prov.list || [])
        setAccountRegions(prov.account_regions || [])
        setModels(mod.list || [])
      } catch (e: any) {
        setBootErr(e?.message || String(e))
      }
      await loadAccounts()
      // Populate the realtime metric columns on open instead of forcing the
      // user to hit "刷新实时数据" first.
      await handleRefreshMetrics()
    })()
  }, [])

  // Prefill the model picker + account type from the admin-configured
  // defaults whenever the provider changes (or the defaults finish loading).
  useEffect(() => {
    const d = formDefaults[provider]
    setSelectedModels(new Set(d?.models ?? []))
    // Azure/AWS do not support 速刷号 upstream — always 普通号.
    setAccountType(isAzure || isAws ? 0 : (d?.account_type ?? 0))
    setModelSearch('')
    setModelUrl('')
    setArns({})
    setAwsRegion('')
    setAwsProjectId('')
    setRegionValue(isAws ? (accountRegions[0]?.value ?? '') : '')
  }, [provider, formDefaults, isAzure, isAws, accountRegions])

  function toggleModel(value: string) {
    setSelectedModels(prev => {
      const next = new Set(prev)
      if (next.has(value)) next.delete(value)
      else next.add(value)
      return next
    })
  }

  async function handleSubmit() {
    setSubmitMsg(null)
    setSubmitErr(null)
    const modelList = Array.from(selectedModels)
    if (!provider) return setSubmitErr('请选择厂商')
    if (selectedProvider?.ready === false) return setSubmitErr('CF OpenRouter 暂不可用：管理员尚未配置 OpenRouter 管理 Key')
    if (modelList.length === 0) return setSubmitErr('请至少选择一个模型')
    // One key per line = batch upload; every key shares the rest of the form.
    const keys = Array.from(new Set(apiKey.split(/\r?\n/).map(k => k.trim()).filter(Boolean)))
    if (keys.length === 0) return setSubmitErr('请填写 API Key')
    const cfAccountIdVal = cfAccountId.trim()
    if (isCFOpenRouter && !/^[0-9a-fA-F]{32}$/.test(cfAccountIdVal)) {
      return setSubmitErr('请填写正确的 Cloudflare Account ID（32 位十六进制）')
    }
    if (selectedProvider) {
      const shortIdx = keys.findIndex(k => k.length < selectedProvider.key_min_len)
      if (shortIdx >= 0) {
        return setSubmitErr(`第 ${shortIdx + 1} 个 API Key 长度不足 ${selectedProvider.key_min_len} 位`)
      }
    }
    const accountProxyUrl = proxyUrl.trim()
    const accountProxyRegion = proxyRegion.trim()
    if (accountProxyUrl || accountProxyRegion) {
      if (!accountProxyUrl) return setSubmitErr('请填写代理地址')
      if (!validAccountProxyUrl(accountProxyUrl)) return setSubmitErr('代理地址格式不正确，请检查协议、主机和端口')
      if (!accountProxyRegion) return setSubmitErr('请填写代理的实际出口地区')
    }
    const urlVal = modelUrl.trim()
    if (isAzure) {
      if (!urlVal) return setSubmitErr('请填写模型 URL')
      let host = ''
      try {
        host = new URL(urlVal).hostname
      } catch {
        return setSubmitErr('模型 URL 格式不正确')
      }
      // resource_name is the first host label; a bare host with no dot can't yield one.
      if (!host.includes('.') || !host.split('.')[0]) {
        return setSubmitErr('模型 URL 无法提取 resource_name')
      }
    }
    // AWS ARN mode: every selected model needs an ARN; AWS region / account id
    // come from the fields or are derived from the first ARN, and all ARNs must
    // share one region (matches the portal's own validation).
    let awsRegionVal = ''
    let awsProjectVal = ''
    const arnMap: Record<string, string> = {}
    if (isAws) {
      if (!regionValue) return setSubmitErr('请选择账号注册地')
      for (const m of modelList) {
        const arn = (arns[m] || '').trim()
        if (!arn) return setSubmitErr(`请填写模型「${m}」的 ARN`)
        arnMap[m] = arn
      }
      const first = arnMap[modelList[0]]
      awsRegionVal = awsRegion.trim() || arnRegion(first)
      awsProjectVal = awsProjectId.trim() || arnAccount(first)
      if (!awsRegionVal) return setSubmitErr('AWS Region 无法从 ARN 识别，请显式填写')
      if (!awsProjectVal) return setSubmitErr('AWS 账号ID 无法从 ARN 识别，请显式填写')
      for (const m of modelList) {
        const r = arnRegion(arnMap[m])
        if (r && r !== awsRegionVal) {
          return setSubmitErr(`模型「${m}」的 ARN Region（${r}）与 ${awsRegionVal} 不一致`)
        }
      }
    }
    const tpmVal = tpm.trim()
    const rpmVal = rpm.trim()
    // 普通号 (account_type=0) must provide tpm/rpm; 速刷号 (1) may omit them.
    const isNonNegInt = (s: string) => /^\d+$/.test(s)
    if (accountType === 0 && (!tpmVal || !rpmVal)) {
      return setSubmitErr('普通号必须填写 TPM 和 RPM')
    }
    if (tpmVal && !isNonNegInt(tpmVal)) return setSubmitErr('TPM 必须为非负整数')
    if (rpmVal && !isNonNegInt(rpmVal)) return setSubmitErr('RPM 必须为非负整数')
    setSubmitting(true)
    // Sequential on purpose: the portal dedupes by key and rate-limits, and a
    // per-key result list is what the operator needs to retry failures.
    const okLines: string[] = []
    const errLines: string[] = []
    const failedKeys: string[] = []
    try {
      for (const [i, key] of keys.entries()) {
        setSubmitProgress(keys.length > 1 ? ` ${i + 1}/${keys.length}` : '')
        const tail = key.length > 8 ? `…${key.slice(-8)}` : key
        try {
          const res = await api.supplierUploadAccount({
            provider,
            model: modelList.join(','),
            api_key: key,
            proxy_type: accountProxyUrl ? 'bind_custom' : undefined,
            proxy_region: accountProxyRegion || undefined,
            proxy_url: accountProxyUrl || undefined,
            account_type: accountType,
            tpm: tpmVal || undefined,
            rpm: rpmVal || undefined,
            remark: remark.trim() || undefined,
            url: isAzure ? urlVal : undefined,
            region: isAws ? regionValue : undefined,
            aws_region: isAws ? awsRegionVal : undefined,
            aws_project_id: isAws ? awsProjectVal : undefined,
            arns: isAws ? arnMap : undefined,
            cf_account_id: isCFOpenRouter ? cfAccountIdVal : undefined,
          })
          okLines.push(keys.length > 1 ? `${tail}：${res.msg}（别名：${res.alias}）` : `${res.msg}（别名：${res.alias}）`)
        } catch (e: any) {
          errLines.push(keys.length > 1 ? `${tail}：${e?.message || String(e)}` : e?.message || String(e))
          failedKeys.push(key)
        }
      }
      if (okLines.length > 0) {
        setSubmitMsg((keys.length > 1 ? `成功 ${okLines.length}/${keys.length}\n` : '') + okLines.join('\n'))
      }
      if (errLines.length > 0) {
        // Keep the failed keys (and the rest of the form) so they can be retried.
        setSubmitErr((keys.length > 1 ? `失败 ${errLines.length}/${keys.length}（失败的 Key 已保留在输入框）\n` : '') + errLines.join('\n'))
        setApiKey(failedKeys.join('\n'))
        if (okLines.length > 0) await loadAccounts()
        return
      }
      setApiKey('')
      setProxyUrl('')
      setProxyRegion('')
      setModelUrl('')
      setArns({})
      setAwsRegion('')
      setAwsProjectId('')
      setTpm(defaultTpm)
      setRpm(defaultRpm)
      setRemark('')
      setSelectedModels(new Set())
      await loadAccounts()
    } catch (e: any) {
      setSubmitErr(e?.message || String(e))
    } finally {
      setSubmitting(false)
      setSubmitProgress('')
    }
  }

  async function handleSaveToken() {
    setSettingsMsg(null)
    setSettingsErr(null)
    setSavingToken(true)
    try {
      const s = await api.setSupplierSettings({ openapi_token: tokenInput.trim() })
      setSettings(s)
      setTokenInput('')
      setOpenapiReady(s.openapi_token_set)
      setSettingsMsg(s.openapi_token_set ? `OpenAPI token 已保存（…${s.openapi_token_last4}）` : 'OpenAPI token 已清空')
    } catch (e: any) {
      setSettingsErr(e?.message || String(e))
    } finally {
      setSavingToken(false)
    }
  }

  function toggleVisible(name: string) {
    setVisibleSet(prev => {
      const next = new Set(prev)
      if (next.has(name)) next.delete(name)
      else next.add(name)
      return next
    })
  }

  async function handleSaveVisibility() {
    setSettingsMsg(null)
    setSettingsErr(null)
    setSavingVis(true)
    try {
      const s = await api.setSupplierSettings({ visible_providers: Array.from(visibleSet) })
      setSettings(s)
      setVisibleSet(new Set(s.visible_providers || []))
      setSettingsMsg(s.visible_providers.length === 0 ? '已保存：全部厂商对工作室可见' : `已保存：${s.visible_providers.length} 个厂商对工作室可见`)
    } catch (e: any) {
      setSettingsErr(e?.message || String(e))
    } finally {
      setSavingVis(false)
    }
  }

  function toggleDefaultModel(prov: string, model: string) {
    setDefaultsDraft(prev => {
      const cur = prev[prov] ?? { models: [], account_type: 0 }
      const has = cur.models.includes(model)
      const models = has ? cur.models.filter(m => m !== model) : [...cur.models, model]
      return { ...prev, [prov]: { ...cur, models } }
    })
  }

  function setDefaultAccountType(prov: string, at: number) {
    setDefaultsDraft(prev => {
      const cur = prev[prov] ?? { models: [], account_type: 0 }
      return { ...prev, [prov]: { ...cur, account_type: at } }
    })
  }

  async function handleSaveDefaults() {
    setSettingsMsg(null)
    setSettingsErr(null)
    setSavingDefaults(true)
    try {
      const s = await api.setSupplierSettings({ provider_defaults: defaultsDraft })
      setSettings(s)
      setDefaultsDraft(s.provider_defaults || {})
      setFormDefaults(s.provider_defaults || {})
      setSettingsMsg('厂商默认配置已保存')
    } catch (e: any) {
      setSettingsErr(e?.message || String(e))
    } finally {
      setSavingDefaults(false)
    }
  }

  async function handleRefreshMetrics(supplier = filterSupplier, provider = filterProvider) {
    setMetricsErr(null)
    setLoadingMetrics(true)
    // Always query up to "now" rather than the end-time picker value, so a
    // refresh reflects the latest usage even if the picker is stale.
    const now = fmtLocal(new Date())
    setEndTime(now)
    try {
      const res = await api.supplierMetrics({
        begin_time: beginTime,
        end_time: now,
        uploaded_by: isAdmin && supplier ? Number(supplier) : undefined,
        providers: provider ? [provider] : undefined,
      })
      const map: Record<number, SupplierMetric> = {}
      for (const m of res.accounts || []) map[m.aid] = m
      setMetrics(map)
      setSummary(res.summary ?? null)
      if (typeof res.fx_rate === 'number' && res.fx_rate > 0) setFxRate(res.fx_rate)
    } catch (e: any) {
      setMetricsErr(e?.message || String(e))
    } finally {
      setLoadingMetrics(false)
    }
  }

  async function handleSync() {
    setMetricsErr(null)
    setSyncMsg(null)
    setSyncing(true)
    try {
      const res = await api.supplierSyncAccounts()
      setSyncMsg(`已从号池同步 ${res.synced}/${res.total} 个账号`)
      await loadAccounts()
      await handleRefreshMetrics()
    } catch (e: any) {
      setMetricsErr(e?.message || String(e))
    } finally {
      setSyncing(false)
    }
  }

  async function handleSaveQuota(id: number) {
    setMetricsErr(null)
    const raw = (quotaDrafts[id] ?? '').trim()
    const usd = raw === '' ? 0 : Number(raw)
    if (!Number.isFinite(usd) || usd < 0) {
      setMetricsErr('额度必须是非负数字（$）')
      return
    }
    setSavingQuota(id)
    try {
      await api.supplierSetQuota(id, usd)
      setAccounts(prev => prev.map(a => (a.id === id ? { ...a, quota_usd: usd } : a)))
    } catch (e: any) {
      setMetricsErr(e?.message || String(e))
    } finally {
      setSavingQuota(null)
    }
  }

  async function handleSaveWebhook() {
    setSettingsMsg(null)
    setSettingsErr(null)
    setSavingWebhook(true)
    try {
      const s = await api.setSupplierSettings({ quota_webhook: webhookInput.trim() })
      setSettings(s)
      setWebhookInput('')
      setSettingsMsg(s.quota_webhook_set ? `额度报警 webhook 已保存（…${s.quota_webhook_last4}）` : '额度报警 webhook 已清空')
    } catch (e: any) {
      setSettingsErr(e?.message || String(e))
    } finally {
      setSavingWebhook(false)
    }
  }

  async function handleSavePortalProxy() {
    setSettingsMsg(null)
    setSettingsErr(null)
    setSavingProxy(true)
    try {
      const s = await api.setSupplierSettings({ portal_proxy: proxyInput.trim() })
      setSettings(s)
      setProxyInput('')
      setSettingsMsg(s.portal_proxy ? `号池门户代理已保存（${s.portal_proxy}）` : '号池门户代理已清除，改为直连')
    } catch (e: any) {
      setSettingsErr(e?.message || String(e))
    } finally {
      setSavingProxy(false)
    }
  }

  async function handleSaveOpenRouter() {
    setSettingsMsg(null)
    setSettingsErr(null)
    const limit = orLimitInput.trim()
    if (limit && !(Number(limit) > 0)) {
      setSettingsErr('OR Key 额度上限必须是正数，留空表示不限')
      return
    }
    setSavingOr(true)
    try {
      // An empty key input keeps the stored key; only the limit is saved then.
      const key = orKeyInput.trim()
      const s = await api.setSupplierSettings({
        openrouter_key_limit: limit,
        ...(key ? { openrouter_mgmt_key: key } : {}),
      })
      setSettings(s)
      setOrKeyInput('')
      setOrLimitInput(s.openrouter_key_limit || '')
      setProviders(prev => prev.map(p => (p.name === CF_OPENROUTER ? { ...p, ready: s.openrouter_mgmt_key_set } : p)))
      setSettingsMsg(s.openrouter_mgmt_key_set ? `OpenRouter 管理 Key 已保存（…${s.openrouter_mgmt_key_last4}）` : 'OpenRouter 设置已保存（管理 Key 未配置）')
    } catch (e: any) {
      setSettingsErr(e?.message || String(e))
    } finally {
      setSavingOr(false)
    }
  }

  async function handleClearOpenRouterKey() {
    setSettingsMsg(null)
    setSettingsErr(null)
    setSavingOr(true)
    try {
      const s = await api.setSupplierSettings({ openrouter_mgmt_key: '' })
      setSettings(s)
      setOrKeyInput('')
      setProviders(prev => prev.map(p => (p.name === CF_OPENROUTER ? { ...p, ready: false } : p)))
      setSettingsMsg('OpenRouter 管理 Key 已清空，CF OpenRouter 上号暂停')
    } catch (e: any) {
      setSettingsErr(e?.message || String(e))
    } finally {
      setSavingOr(false)
    }
  }

  async function handleSaveFx() {
    setSettingsMsg(null)
    setSettingsErr(null)
    const fx = Number(fxInput.trim())
    if (!Number.isFinite(fx) || fx <= 0) {
      setSettingsErr('汇率必须是正数')
      return
    }
    setSavingFx(true)
    try {
      const s = await api.setSupplierSettings({ fx_rate: fx })
      setSettings(s)
      if (typeof s.fx_rate === 'number' && s.fx_rate > 0) {
        setFxRate(s.fx_rate)
        setFxInput(String(s.fx_rate))
      }
      setSettingsMsg(`汇率已保存：1 USD = ${s.fx_rate} RMB`)
    } catch (e: any) {
      setSettingsErr(e?.message || String(e))
    } finally {
      setSavingFx(false)
    }
  }

  async function handleSaveDiscount() {
    setSettingsMsg(null)
    setSettingsErr(null)
    const d = discountInput.trim()
    const v = Number(d)
    if (!d || !Number.isFinite(v) || v < 0) {
      setSettingsErr('默认折扣必须是非负数字（如 88）')
      return
    }
    setSavingDiscount(true)
    try {
      const s = await api.setSupplierSettings({ default_discount: d })
      setSettings(s)
      if (s.default_discount) setDiscountInput(s.default_discount)
      setSettingsMsg(`普通号默认折扣已保存：${s.default_discount}`)
    } catch (e: any) {
      setSettingsErr(e?.message || String(e))
    } finally {
      setSavingDiscount(false)
    }
  }

  async function handleSaveLimits() {
    setSettingsMsg(null)
    setSettingsErr(null)
    const t = tpmInput.trim()
    const r = rpmInput.trim()
    const isNonNegInt = (s: string) => /^\d+$/.test(s)
    if (!isNonNegInt(t) || !isNonNegInt(r)) {
      setSettingsErr('默认 TPM / RPM 必须为非负整数')
      return
    }
    setSavingLimits(true)
    try {
      const s = await api.setSupplierSettings({ default_tpm: t, default_rpm: r })
      setSettings(s)
      if (s.default_tpm) {
        setTpmInput(s.default_tpm)
        setDefaultTpm(s.default_tpm)
        setTpm(s.default_tpm)
      }
      if (s.default_rpm) {
        setRpmInput(s.default_rpm)
        setDefaultRpm(s.default_rpm)
        setRpm(s.default_rpm)
      }
      setSettingsMsg(`默认 TPM / RPM 已保存：${s.default_tpm} / ${s.default_rpm}`)
    } catch (e: any) {
      setSettingsErr(e?.message || String(e))
    } finally {
      setSavingLimits(false)
    }
  }

  async function handleSaveTick() {
    setSettingsMsg(null)
    setSettingsErr(null)
    const sec = Number(tickInput.trim())
    if (!Number.isInteger(sec) || sec < 300 || sec > 86400) {
      setSettingsErr('检查间隔需为 300–86400 秒之间的整数')
      return
    }
    setSavingTick(true)
    try {
      const s = await api.setSupplierSettings({ quota_tick_sec: sec })
      setSettings(s)
      if (typeof s.quota_tick_sec === 'number' && s.quota_tick_sec > 0) {
        setTickInput(String(s.quota_tick_sec))
      }
      setSettingsMsg(`额度检查间隔已保存：每 ${s.quota_tick_sec} 秒`)
    } catch (e: any) {
      setSettingsErr(e?.message || String(e))
    } finally {
      setSavingTick(false)
    }
  }

  return (
    <Layout
      title="账号上号 / 账号资源录入"
      subtitle={isAdmin ? '管理员视角：可见所有工作室的账号与用量' : '仅展示你上传的账号与实时用量'}
    >
      <div className="flex items-center gap-1 border-b border-gray-200 mb-4">
        {visibleTabs.map(t => (
          <button
            key={t.id}
            onClick={() => setParams({ tab: t.id }, { replace: true })}
            className={`px-3 py-2 text-sm border-b-2 -mb-px transition-colors ${
              tab === t.id
                ? 'border-gray-900 text-gray-900 font-medium'
                : 'border-transparent text-gray-500 hover:text-gray-800'
            }`}
          >
            {t.label}
          </button>
        ))}
      </div>

      {tab === 'logs' && <SupplierRecordLog isAdmin={isAdmin} />}

      {tab === SECONDARY_TAB && isAdmin && <SupplierSecondary onLabel={l => setSecondaryLabel(l || '账号 2')} />}

      {tab === 'accounts' && (<>
      {bootErr && (
        <div className="mb-4 bg-rose-50 border border-rose-200 text-rose-700 text-sm rounded-md px-3 py-2">
          加载厂商/模型失败：{bootErr}
        </div>
      )}

      {!openapiReady && (
        <div className="mb-4 bg-amber-50 border border-amber-200 text-amber-800 text-sm rounded-md px-3 py-2">
          OpenAPI token 尚未配置（<code>SUPPLIER_ACCOUNT_TOKEN</code>）——厂商/模型可正常浏览，但<b>上号与实时用量暂不可用</b>，配置后即可启用。
        </div>
      )}

      {isAdmin && (
        <SupplierReportCard
          confirmLabel="账号上号"
          load={api.supplierReport}
          save={api.setSupplierReport}
          push={api.pushSupplierReport}
        />
      )}

      {isAdmin && (
        <section className="mb-5 bg-white border border-gray-200 rounded-lg p-4 sm:p-5">
          <button
            type="button"
            onClick={() => setSettingsOpen(o => !o)}
            className="w-full flex items-center justify-between text-left"
          >
            <h2 className="text-base font-semibold">管理员设置</h2>
            <span className="text-xs text-gray-400 select-none">{settingsOpen ? '收起 ▾' : '展开 ▸'}</span>
          </button>
          {settingsOpen && (
          <div className="mt-4">
          {settingsErr && (
            <div className="mb-3 bg-rose-50 border border-rose-200 text-rose-700 text-xs rounded-md px-3 py-2">{settingsErr}</div>
          )}
          {settingsMsg && (
            <div className="mb-3 bg-emerald-50 border border-emerald-200 text-emerald-700 text-xs rounded-md px-3 py-2">{settingsMsg}</div>
          )}

          <div className="grid grid-cols-1 md:grid-cols-2 gap-6">
            {/* OpenAPI token */}
            <div>
              <div className="flex items-center justify-between mb-1">
                <label className="text-xs font-medium text-gray-600">OpenAPI Token</label>
                <span className="text-[11px] text-gray-400">
                  {settings?.openapi_token_set ? `已配置 …${settings.openapi_token_last4}` : '未配置'}
                </span>
              </div>
              <div className="flex gap-2">
                <input
                  type="password"
                  value={tokenInput}
                  onChange={e => setTokenInput(e.target.value)}
                  placeholder={settings?.openapi_token_set ? '输入新 token 覆盖，留空并保存则清除' : '粘贴管理员签发的 OpenAPI token'}
                  className="flex-1 border border-gray-300 rounded-md px-2.5 py-2 text-sm font-mono"
                />
                <button
                  onClick={handleSaveToken}
                  disabled={savingToken}
                  className="bg-brand hover:bg-brand-700 disabled:opacity-60 text-white text-xs rounded-md px-3 py-2 whitespace-nowrap"
                >
                  {savingToken ? '保存中…' : '保存'}
                </button>
              </div>
              <p className="text-[11px] text-gray-400 mt-1">用于上号与实时用量（/openapi/*）。保存后立即生效,无需重启。</p>
            </div>

            {/* Provider visibility */}
            <div>
              <div className="flex items-center justify-between mb-1">
                <label className="text-xs font-medium text-gray-600">工作室可见厂商（不勾 = 全部可见）</label>
                <button
                  onClick={handleSaveVisibility}
                  disabled={savingVis}
                  className="bg-brand hover:bg-brand-700 disabled:opacity-60 text-white text-xs rounded-md px-3 py-1.5"
                >
                  {savingVis ? '保存中…' : '保存可见性'}
                </button>
              </div>
              <div className="border border-gray-300 rounded-md max-h-40 overflow-y-auto p-1">
                {uploadableProviders.length === 0 ? (
                  <div className="text-xs text-gray-400 px-2 py-2">厂商加载中…</div>
                ) : (
                  uploadableProviders.map(p => (
                    <label key={p.name} className="flex items-center gap-2 px-2 py-1.5 rounded hover:bg-gray-50 cursor-pointer text-sm">
                      <input type="checkbox" checked={visibleSet.has(p.name)} onChange={() => toggleVisible(p.name)} />
                      <span>{p.label || p.name}</span>
                    </label>
                  ))
                )}
              </div>
            </div>
          </div>

          {/* OpenRouter management key for CF OpenRouter uploads. */}
          {cfOpenRouterOffered && (
            <div className="mt-6 border-t border-gray-100 pt-4">
              <div className="flex items-center justify-between mb-1">
                <label className="text-xs font-medium text-gray-600">OpenRouter 管理 Key（CF OpenRouter 上号用）</label>
                <span className="text-[11px] text-gray-400">
                  {settings?.openrouter_mgmt_key_set ? `已配置 …${settings.openrouter_mgmt_key_last4}` : '未配置'}
                </span>
              </div>
              <div className="flex flex-wrap gap-2">
                <input
                  type="password"
                  autoComplete="off"
                  value={orKeyInput}
                  onChange={e => setOrKeyInput(e.target.value)}
                  placeholder={settings?.openrouter_mgmt_key_set ? '输入新管理 Key 覆盖，留空则保留原 Key' : '粘贴 OpenRouter Management API Key'}
                  className="flex-1 min-w-[16rem] border border-gray-300 rounded-md px-2.5 py-2 text-sm font-mono"
                />
                <input
                  value={orLimitInput}
                  onChange={e => setOrLimitInput(e.target.value)}
                  inputMode="decimal"
                  placeholder="单 Key 额度上限 $（空=不限）"
                  className="w-52 border border-gray-300 rounded-md px-2.5 py-2 text-sm"
                />
                <button
                  onClick={handleSaveOpenRouter}
                  disabled={savingOr}
                  className="bg-brand hover:bg-brand-700 disabled:opacity-60 text-white text-xs rounded-md px-3 py-2 whitespace-nowrap"
                >
                  {savingOr ? '保存中…' : '保存'}
                </button>
                {settings?.openrouter_mgmt_key_set && (
                  <button
                    onClick={handleClearOpenRouterKey}
                    disabled={savingOr}
                    className="border border-gray-300 hover:bg-gray-50 disabled:opacity-60 text-xs rounded-md px-3 py-2 whitespace-nowrap"
                  >
                    清除管理 Key
                  </button>
                )}
              </div>
              <p className="text-[11px] text-gray-400 mt-1">
                选「CF OpenRouter」上号时，用此 Key 为每把 CF Key 新建一把 OpenRouter Key 并登记为 Cloudflare BYOK（仅走 CF Key，不花 OpenRouter 余额）。未配置时该选项不可用。
              </p>
            </div>
          )}

          {/* Account quota alert webhook + RMB→USD fx rate. */}
          <div className="mt-6 border-t border-gray-100 pt-4 grid grid-cols-1 md:grid-cols-2 gap-6">
            <div>
              <div className="flex items-center justify-between mb-1">
                <label className="text-xs font-medium text-gray-600">额度报警 Webhook</label>
                <span className="text-[11px] text-gray-400">
                  {settings?.quota_webhook_set ? `已配置 …${settings.quota_webhook_last4}` : '未配置'}
                </span>
              </div>
              <div className="flex gap-2">
                <input
                  type="password"
                  value={webhookInput}
                  onChange={e => setWebhookInput(e.target.value)}
                  placeholder={settings?.quota_webhook_set ? '输入新 webhook 覆盖，留空并保存则清除' : '粘贴飞书机器人 webhook'}
                  className="flex-1 border border-gray-300 rounded-md px-2.5 py-2 text-sm font-mono"
                />
                <button
                  onClick={handleSaveWebhook}
                  disabled={savingWebhook}
                  className="bg-brand hover:bg-brand-700 disabled:opacity-60 text-white text-xs rounded-md px-3 py-2 whitespace-nowrap"
                >
                  {savingWebhook ? '保存中…' : '保存'}
                </button>
              </div>
              <p className="text-[11px] text-gray-400 mt-1">账号累计消耗达到额度时推送到此（独立于群余额报警）。保存后立即生效。</p>
            </div>

            <div>
              <div className="flex items-center justify-between mb-1">
                <label className="text-xs font-medium text-gray-600">号池门户代理</label>
                <span className="text-[11px] text-gray-400 font-mono truncate ml-2">
                  {settings?.portal_proxy || '未配置（直连）'}
                </span>
              </div>
              <div className="flex gap-2">
                <input
                  type="password"
                  value={proxyInput}
                  onChange={e => setProxyInput(e.target.value)}
                  placeholder={settings?.portal_proxy ? '输入新代理覆盖，留空并保存则改为直连' : 'http://user:pass@host:port 或 socks5://…'}
                  className="flex-1 border border-gray-300 rounded-md px-2.5 py-2 text-sm font-mono"
                />
                <button
                  onClick={handleSavePortalProxy}
                  disabled={savingProxy}
                  className="bg-brand hover:bg-brand-700 disabled:opacity-60 text-white text-xs rounded-md px-3 py-2 whitespace-nowrap"
                >
                  {savingProxy ? '保存中…' : '保存'}
                </button>
              </div>
              <p className="text-[11px] text-gray-400 mt-1">账号 1、账号 2、CC Max 访问号池门户的请求都走这个代理。保存后立即生效。</p>
            </div>

            <div>
              <label className="text-xs font-medium text-gray-600 mb-1 block">汇率（1 USD = ? RMB）</label>
              <div className="flex gap-2">
                <input
                  value={fxInput}
                  onChange={e => setFxInput(e.target.value)}
                  placeholder="7.2"
                  className="w-32 border border-gray-300 rounded-md px-2.5 py-2 text-sm"
                />
                <button
                  onClick={handleSaveFx}
                  disabled={savingFx}
                  className="bg-brand hover:bg-brand-700 disabled:opacity-60 text-white text-xs rounded-md px-3 py-2 whitespace-nowrap"
                >
                  {savingFx ? '保存中…' : '保存汇率'}
                </button>
              </div>
              <p className="text-[11px] text-gray-400 mt-1">号池成本按 RMB 计，账号成本与额度均按此汇率折算为 USD。</p>
            </div>

            <div>
              <label className="text-xs font-medium text-gray-600 mb-1 block">普通号默认折扣（百分比，如 88）</label>
              <div className="flex gap-2">
                <input
                  value={discountInput}
                  onChange={e => setDiscountInput(e.target.value)}
                  placeholder="88"
                  className="w-32 border border-gray-300 rounded-md px-2.5 py-2 text-sm"
                />
                <button
                  onClick={handleSaveDiscount}
                  disabled={savingDiscount}
                  className="bg-brand hover:bg-brand-700 disabled:opacity-60 text-white text-xs rounded-md px-3 py-2 whitespace-nowrap"
                >
                  {savingDiscount ? '保存中…' : '保存折扣'}
                </button>
              </div>
              <p className="text-[11px] text-gray-400 mt-1">普通号上号时结算折扣统一按此值提交（上号表单不展示，速刷号不带折扣）。</p>
            </div>

            <div>
              <label className="text-xs font-medium text-gray-600 mb-1 block">上号默认 TPM / RPM（非负整数）</label>
              <div className="flex gap-2">
                <input
                  value={tpmInput}
                  onChange={e => setTpmInput(e.target.value)}
                  inputMode="numeric"
                  placeholder="TPM，如 4000000000"
                  className="w-44 border border-gray-300 rounded-md px-2.5 py-2 text-sm"
                />
                <input
                  value={rpmInput}
                  onChange={e => setRpmInput(e.target.value)}
                  inputMode="numeric"
                  placeholder="RPM，如 10000"
                  className="w-32 border border-gray-300 rounded-md px-2.5 py-2 text-sm"
                />
                <button
                  onClick={handleSaveLimits}
                  disabled={savingLimits}
                  className="bg-brand hover:bg-brand-700 disabled:opacity-60 text-white text-xs rounded-md px-3 py-2 whitespace-nowrap"
                >
                  {savingLimits ? '保存中…' : '保存默认'}
                </button>
              </div>
              <p className="text-[11px] text-gray-400 mt-1">上号表单的 TPM / RPM 会按此值预填（仍可手动修改），保存后即时生效，无需重新部署。</p>
            </div>

            <div>
              <label className="text-xs font-medium text-gray-600 mb-1 block">额度检查间隔（秒，300–86400）</label>
              <div className="flex gap-2">
                <input
                  value={tickInput}
                  onChange={e => setTickInput(e.target.value)}
                  placeholder="3600"
                  className="w-32 border border-gray-300 rounded-md px-2.5 py-2 text-sm"
                />
                <button
                  onClick={handleSaveTick}
                  disabled={savingTick}
                  className="bg-brand hover:bg-brand-700 disabled:opacity-60 text-white text-xs rounded-md px-3 py-2 whitespace-nowrap"
                >
                  {savingTick ? '保存中…' : '保存间隔'}
                </button>
              </div>
              <p className="text-[11px] text-gray-400 mt-1">额度报警循环多久检查一次用量。默认 3600 秒（1 小时），保存后下个周期生效。</p>
            </div>
          </div>

          {/* Per-provider defaults: default models + default account type. */}
          <div className="mt-6 border-t border-gray-100 pt-4">
            <div className="flex items-center justify-between mb-2">
              <label className="text-xs font-medium text-gray-600">厂商默认（默认模型 + 默认账号类型,选厂商后上号表单自动预填）</label>
              <button
                onClick={handleSaveDefaults}
                disabled={savingDefaults}
                className="bg-brand hover:bg-brand-700 disabled:opacity-60 text-white text-xs rounded-md px-3 py-1.5"
              >
                {savingDefaults ? '保存中…' : '保存默认配置'}
              </button>
            </div>
            <select
              value={defProvider}
              onChange={e => setDefProvider(e.target.value)}
              className="w-full sm:w-72 border border-gray-300 rounded-md px-2.5 py-2 text-sm mb-3 bg-white"
            >
              <option value="">选择厂商配置默认…</option>
              {uploadableProviders.map(p => {
                const n = defaultsDraft[p.name]?.models.length ?? 0
                return <option key={p.name} value={p.name}>{p.label || p.name}{n ? ` · 默认 ${n} 模型` : ''}</option>
              })}
            </select>
            {defProvider && (
              <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
                <div>
                  <div className="text-[11px] text-gray-400 mb-1">默认模型（可多选）</div>
                  <div className="border border-gray-300 rounded-md max-h-44 overflow-y-auto p-1">
                    {models.filter(m => m.provider === (providers.find(p => p.name === defProvider)?.model_provider || defProvider)).length === 0 ? (
                      <div className="text-xs text-gray-400 px-2 py-2">该厂商暂无模型</div>
                    ) : (
                      models
                        .filter(m => m.provider === (providers.find(p => p.name === defProvider)?.model_provider || defProvider))
                        .map(m => {
                          const val = m.model_name || m.value
                          const checked = (defaultsDraft[defProvider]?.models ?? []).includes(val)
                          return (
                            <label key={val} className="flex items-center gap-2 px-2 py-1.5 rounded hover:bg-gray-50 cursor-pointer text-sm">
                              <input type="checkbox" checked={checked} onChange={() => toggleDefaultModel(defProvider, val)} />
                              <span>{val}</span>
                            </label>
                          )
                        })
                    )}
                  </div>
                </div>
                <div>
                  <div className="text-[11px] text-gray-400 mb-1">默认账号类型</div>
                  <select
                    value={defaultsDraft[defProvider]?.account_type ?? 0}
                    onChange={e => setDefaultAccountType(defProvider, Number(e.target.value))}
                    className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm bg-white"
                  >
                    <option value={0}>普通</option>
                    <option value={1}>速刷号</option>
                  </select>
                  <p className="text-[11px] text-gray-400 mt-1">工作室选择该厂商时,模型与账号类型会按此预填(仍可手动改)。</p>
                </div>
              </div>
            )}
          </div>
          </div>
          )}
        </section>
      )}

      <div className="grid grid-cols-1 lg:grid-cols-[minmax(320px,380px)_1fr] gap-5">
        {/* ---- Submit form ---- */}
        <section className="bg-white border border-gray-200 rounded-lg p-4 sm:p-5 h-fit">
          <h2 className="text-base font-semibold mb-1">提交 API 账号</h2>
          <p className="text-[11px] text-gray-400 mb-4">支持「仅 API Key」、Azure（API Key + 模型 URL）及 AWS（API Key + 各模型 ARN）类型厂商。</p>

          <label className="block text-xs font-medium text-gray-600 mb-1">厂商 *</label>
          <select
            value={provider}
            onChange={e => setProvider(e.target.value)}
            className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm mb-3 bg-white"
          >
            <option value="">请选择厂商</option>
            {uploadableProviders.map(p => (
              <option key={p.name} value={p.name} disabled={p.ready === false}>
                {p.label || p.name}{p.ready === false ? '（未配置管理 Key，暂不可用）' : ''}
              </option>
            ))}
          </select>
          {cfOpenRouterOffered?.ready === false && (
            <p className="text-[11px] text-amber-600 -mt-2 mb-3">CF OpenRouter 需要管理员先在「管理员设置」里配置 OpenRouter 管理 Key。</p>
          )}
          {isCFOpenRouter && (
            <p className="text-[11px] text-gray-500 -mt-2 mb-3">
              填写 Cloudflare Account ID 和 API Token，系统会自动新建一把 OpenRouter Key 绑定该 CF Key（BYOK）后上号；模型为号池 OpenRouter 的模型。
            </p>
          )}

          <label className="block text-xs font-medium text-gray-600 mb-1">
            模型选择 *（可多选，已选 {selectedModels.size}）
          </label>
          {provider ? (
            <div className="border border-gray-300 rounded-md mb-3">
              <input
                value={modelSearch}
                onChange={e => setModelSearch(e.target.value)}
                placeholder="输入关键字搜索模型"
                className="w-full border-b border-gray-200 px-2.5 py-1.5 text-sm outline-none rounded-t-md"
              />
              <div className="max-h-52 overflow-y-auto p-1">
                {providerModels.length === 0 ? (
                  <div className="text-xs text-gray-400 px-2 py-3">没有匹配的模型</div>
                ) : (
                  providerModels.map(m => (
                    <label key={m.value} className="flex items-center gap-2 px-2 py-1.5 rounded hover:bg-gray-50 cursor-pointer text-sm">
                      <input
                        type="checkbox"
                        checked={selectedModels.has(m.model_name || m.value)}
                        onChange={() => toggleModel(m.model_name || m.value)}
                      />
                      <span>{m.model_name || m.value}</span>
                    </label>
                  ))
                )}
              </div>
            </div>
          ) : (
            <div className="text-xs text-gray-400 border border-dashed border-gray-200 rounded-md px-2.5 py-3 mb-3">
              请先选择厂商
            </div>
          )}

          {isCFOpenRouter && (
            <>
              <label className="block text-xs font-medium text-gray-600 mb-1">Cloudflare Account ID *</label>
              <input
                value={cfAccountId}
                onChange={e => setCfAccountId(e.target.value)}
                placeholder="32 位十六进制，Cloudflare 控制台右侧「Account ID」"
                className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm mb-1 font-mono"
              />
              <p className="text-[11px] text-gray-500 mb-3">多行 Token 时共用这个 Account ID，Token 需属于该账号。</p>
            </>
          )}

          <label className="block text-xs font-medium text-gray-600 mb-1">API Key *（每行一个，多行即批量提交，其余配置共用）</label>
          <textarea
            value={apiKey}
            onChange={e => setApiKey(e.target.value)}
            placeholder={
              isCFOpenRouter
                ? '请填写 Cloudflare API Token（CF Key），每行一个'
                : isAzure
                ? '请填写 Azure OpenAI 的 API Key'
                : isAws
                  ? '请填写 Bedrock 长 API Key（ARN 方式）'
                  : 'sk-xxxxxxxxxxxxxxxx\nsk-yyyyyyyyyyyyyyyy'
            }
            rows={4}
            className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm mb-3 font-mono"
          />

          {isAws && (
            <>
              <label className="block text-xs font-medium text-gray-600 mb-1">账号注册地 *</label>
              <select
                value={regionValue}
                onChange={e => setRegionValue(e.target.value)}
                className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm mb-3 bg-white"
              >
                {accountRegions.length === 0 && <option value="">（暂无可选注册地）</option>}
                {accountRegions.map(r => (
                  <option key={r.value} value={r.value}>{r.label}</option>
                ))}
              </select>

              <div className="grid grid-cols-2 gap-3 mb-3">
                <div>
                  <label className="block text-xs font-medium text-gray-600 mb-1">AWS Region</label>
                  <input
                    value={awsRegion}
                    onChange={e => setAwsRegion(e.target.value)}
                    placeholder="us-east-1（留空从 ARN 识别）"
                    className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm font-mono"
                  />
                </div>
                <div>
                  <label className="block text-xs font-medium text-gray-600 mb-1">AWS 账号ID</label>
                  <input
                    value={awsProjectId}
                    onChange={e => setAwsProjectId(e.target.value)}
                    placeholder="留空从 ARN 识别"
                    className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm font-mono"
                  />
                </div>
              </div>

              <label className="block text-xs font-medium text-gray-600 mb-1">各模型 ARN *</label>
              {selectedModels.size === 0 ? (
                <div className="text-xs text-gray-400 border border-dashed border-gray-200 rounded-md px-2.5 py-3 mb-3">
                  请先在上方选择模型，再为每个模型填写 ARN
                </div>
              ) : (
                <div className="space-y-2 mb-1">
                  {Array.from(selectedModels).map(m => (
                    <div key={m}>
                      <div className="text-[11px] text-gray-500 mb-0.5 font-mono">{m}</div>
                      <input
                        value={arns[m] || ''}
                        onChange={e => setArns(prev => ({ ...prev, [m]: e.target.value }))}
                        placeholder="arn:aws:bedrock:us-east-1:123456789012:inference-profile/..."
                        className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm font-mono"
                      />
                    </div>
                  ))}
                </div>
              )}
              <p className="text-[11px] text-gray-400 mt-1 mb-3">
                每个选中模型都需填写 ARN；AWS Region / 账号ID 留空时自动从首个 ARN 识别，所有 ARN 需同一 Region。
              </p>
            </>
          )}

          {isAzure && (
            <>
              <label className="block text-xs font-medium text-gray-600 mb-1">模型 URL *</label>
              <input
                value={modelUrl}
                onChange={e => setModelUrl(e.target.value)}
                placeholder="https://xxx.cognitiveservices.azure.com/openai/responses?api-version=..."
                className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm font-mono"
              />
              <p className="text-[11px] text-gray-400 mt-1 mb-3">
                所有选中模型共用该 URL，只需填写一次。resource_name 由域名首段自动提取
                {resourceName ? <>：<span className="font-mono text-gray-600">{resourceName}</span></> : '。'}
              </p>
            </>
          )}

          <fieldset disabled={submitting} className="mb-3">
            <legend className="text-xs font-medium text-gray-600 mb-1">账号代理（可选）</legend>
            <p className="text-[11px] text-gray-500 mb-2">留空使用门户代理池。自定义代理时填写以下两项，批量录入时所有账号共用。</p>
            <label htmlFor="supplier-proxy-url" className="block text-xs text-gray-600 mb-1">代理地址</label>
            <input
              id="supplier-proxy-url"
              type="password"
              autoComplete="off"
              spellCheck={false}
              value={proxyUrl}
              onChange={e => setProxyUrl(e.target.value)}
              placeholder="socks5://user:pass@host:1080"
              className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm font-mono mb-2"
            />
            <label htmlFor="supplier-proxy-region" className="block text-xs text-gray-600 mb-1">代理出口地区</label>
            <input
              id="supplier-proxy-region"
              value={proxyRegion}
              onChange={e => setProxyRegion(e.target.value)}
              placeholder="例如：美国"
              className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm"
            />
          </fieldset>

          <label className="block text-xs font-medium text-gray-600 mb-1">账号类型</label>
          <select
            value={accountType}
            onChange={e => setAccountType(Number(e.target.value))}
            disabled={isAzure || isAws}
            className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm mb-3 bg-white disabled:bg-gray-50 disabled:text-gray-400"
          >
            <option value={0}>普通</option>
            {!isAzure && !isAws && <option value={1}>速刷号</option>}
          </select>

          <div className="grid grid-cols-2 gap-3 mb-3">
            <div>
              <label className="block text-xs font-medium text-gray-600 mb-1">
                TPM{accountType === 0 ? ' *' : '（选填）'}
              </label>
              <input
                value={tpm}
                onChange={e => setTpm(e.target.value)}
                inputMode="numeric"
                placeholder="每分钟 Token 数"
                className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm"
              />
            </div>
            <div>
              <label className="block text-xs font-medium text-gray-600 mb-1">
                RPM{accountType === 0 ? ' *' : '（选填）'}
              </label>
              <input
                value={rpm}
                onChange={e => setRpm(e.target.value)}
                inputMode="numeric"
                placeholder="每分钟请求数"
                className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm"
              />
            </div>
          </div>

          <label className="block text-xs font-medium text-gray-600 mb-1">备注</label>
          <input
            value={remark}
            onChange={e => setRemark(e.target.value)}
            placeholder="其他补充说明"
            className="w-full border border-gray-300 rounded-md px-2.5 py-2 text-sm mb-4"
          />

          {submitErr && (
            <div className="mb-3 bg-rose-50 border border-rose-200 text-rose-700 text-xs rounded-md px-3 py-2 whitespace-pre-line break-all">{submitErr}</div>
          )}
          {submitMsg && (
            <div className="mb-3 bg-emerald-50 border border-emerald-200 text-emerald-700 text-xs rounded-md px-3 py-2 whitespace-pre-line break-all">{submitMsg}</div>
          )}

          <button
            onClick={handleSubmit}
            disabled={submitting}
            className="w-full bg-emerald-600 hover:bg-emerald-700 disabled:opacity-60 text-white text-sm font-medium rounded-md px-3 py-2.5 transition-colors"
          >
            {submitting ? `提交中${submitProgress}…` : '提交账号'}
          </button>
        </section>

        {/* ---- History + metrics ---- */}
        <section className="bg-white border border-gray-200 rounded-lg p-4 sm:p-5">
          <div className="flex flex-col sm:flex-row sm:items-end sm:justify-between gap-3 mb-4">
            <div>
              <h2 className="text-base font-semibold">历史提交记录 · 实时数据</h2>
              <p className="text-[11px] text-gray-400 mt-0.5">请求/Token 为实时数据（延迟约 2 分钟，跨度最长 7 天）；消费为离线账单（按自然日统计，延迟约 2 小时）。</p>
            </div>
            <div className="flex flex-wrap items-end gap-2">
              <div>
                <label className="block text-[10px] text-gray-400 mb-0.5">开始</label>
                <input value={beginTime} onChange={e => setBeginTime(e.target.value)} className="border border-gray-300 rounded-md px-2 py-1.5 text-xs w-40" />
              </div>
              <div>
                <label className="block text-[10px] text-gray-400 mb-0.5">结束</label>
                <input value={endTime} onChange={e => setEndTime(e.target.value)} className="border border-gray-300 rounded-md px-2 py-1.5 text-xs w-40" />
              </div>
              {isAdmin && (
                <button
                  onClick={handleSync}
                  disabled={syncing}
                  className="bg-indigo-600 hover:bg-indigo-700 disabled:opacity-60 text-white text-xs rounded-md px-3 py-2 transition-colors whitespace-nowrap"
                  title="从号池拉取账号名单到本地"
                >
                  {syncing ? '同步中…' : '从号池同步'}
                </button>
              )}
              <button
                onClick={() => handleRefreshMetrics()}
                disabled={loadingMetrics}
                className="bg-brand hover:bg-brand-700 disabled:opacity-60 text-white text-xs rounded-md px-3 py-2 transition-colors"
              >
                {loadingMetrics ? '刷新中…' : '刷新实时数据'}
              </button>
            </div>
          </div>

          {metricsErr && (
            <div className="mb-3 bg-rose-50 border border-rose-200 text-rose-700 text-xs rounded-md px-3 py-2">{metricsErr}</div>
          )}
          {syncMsg && (
            <div className="mb-3 bg-emerald-50 border border-emerald-200 text-emerald-700 text-xs rounded-md px-3 py-2">{syncMsg}</div>
          )}

          {accounts.length > 0 && (
            <div className="flex flex-wrap items-end gap-2 mb-3">
              {isAdmin && (
                <div>
                  <label className="block text-[10px] text-gray-400 mb-0.5">供应商</label>
                  <select
                    value={filterSupplier}
                    onChange={e => {
                      setFilterSupplier(e.target.value)
                      void handleRefreshMetrics(e.target.value, filterProvider)
                    }}
                    className="border border-gray-300 rounded-md px-2 py-1.5 text-xs bg-white"
                  >
                    <option value="">全部供应商</option>
                    {supplierOptions.map(s => (
                      <option key={s.id} value={String(s.id)}>{s.label}</option>
                    ))}
                  </select>
                </div>
              )}
              <div>
                <label className="block text-[10px] text-gray-400 mb-0.5">厂商类型</label>
                <select
                  value={filterProvider}
                  onChange={e => {
                    setFilterProvider(e.target.value)
                    void handleRefreshMetrics(filterSupplier, e.target.value)
                  }}
                  className="border border-gray-300 rounded-md px-2 py-1.5 text-xs bg-white"
                >
                  <option value="">全部类型</option>
                  {providerOptions.map(p => (
                    <option key={p} value={p}>{p}</option>
                  ))}
                </select>
              </div>
            </div>
          )}

          {summary && accounts.length > 0 && (
            <>
              <SummaryCards
                cards={[
                  { label: '账号数', value: summary.total.accounts.toLocaleString() },
                  { label: '请求数', value: summary.total.requests.toLocaleString() },
                  { label: 'Prompt Tokens', value: summary.total.prompt_tokens.toLocaleString() },
                  { label: 'Completion Tokens', value: summary.total.completion_tokens.toLocaleString() },
                  { label: '成本($)', value: fmtUsd(summary.total.cost, fxRate) },
                  { label: '成功率', value: fmtRate(summary.total.success_rate) },
                ]}
              />
              <div className={`grid gap-3 mb-4 ${isAdmin ? 'lg:grid-cols-2' : ''}`}>
                {isAdmin && (
                  <MetricTotalsTable
                    title="按供应商小计"
                    fxRate={fxRate}
                    rows={summary.by_supplier.map(s => ({
                      key: String(s.uploaded_by),
                      label: [s.studio, s.username || `uid ${s.uploaded_by}`].filter(Boolean).join(' / '),
                      totals: s,
                    }))}
                  />
                )}
                <MetricTotalsTable
                  title="按厂商类型小计"
                  fxRate={fxRate}
                  rows={summary.by_provider.map(p => ({ key: p.provider, label: p.provider || '—', totals: p }))}
                />
              </div>
            </>
          )}

          {accounts.length === 0 ? (
            <div className="text-sm text-gray-400 border border-dashed border-gray-200 rounded-md px-3 py-10 text-center">
              还没有提交记录，从左侧填写并提交第一条账号吧
            </div>
          ) : visibleAccounts.length === 0 ? (
            <div className="text-sm text-gray-400 border border-dashed border-gray-200 rounded-md px-3 py-10 text-center">
              当前筛选下没有账号
            </div>
          ) : (
            <div className="overflow-x-auto">
              <table className="w-full text-sm border-collapse">
                <thead>
                  <tr className="text-left border-b border-gray-200">
                    <th className="py-2 pr-3 mono-label">别名</th>
                    <th className="py-2 pr-3 mono-label">厂商</th>
                    {isAdmin && <th className="py-2 pr-3 mono-label">工作室 / 上传人</th>}
                    <th className="py-2 pr-3 mono-label">类型</th>
                    <th className="py-2 pr-3 mono-label">Key</th>
                    <th className="py-2 pr-3 mono-label">状态</th>
                    <th className="py-2 pr-3 mono-label text-right">请求数</th>
                    <th className="py-2 pr-3 mono-label text-right">成功率</th>
                    <th className="py-2 pr-3 mono-label text-right">成本($)</th>
                    <th className="py-2 pr-3 mono-label text-right">额度($)</th>
                  </tr>
                </thead>
                <tbody>
                  {visibleAccounts.map(a => {
                    const m = metrics[a.remote_account_id]
                    const usdSpent = m?.cost != null ? m.cost / fxRate : null
                    const overQuota = a.quota_usd > 0 && usdSpent != null && usdSpent >= a.quota_usd
                    const nearQuota = a.quota_usd > 0 && usdSpent != null && usdSpent >= a.quota_usd * 0.8
                    const costTone = overQuota ? 'text-rose-600 font-semibold' : nearQuota ? 'text-amber-600' : ''
                    return (
                      <tr key={a.id} className="border-b border-gray-100 hover:bg-gray-50">
                        <td className="py-2 pr-3">
                          <div className="font-medium">{a.alias || `#${a.remote_account_id}`}</div>
                          {a.remark && <div className="text-[10px] text-gray-400">{a.remark}</div>}
                        </td>
                        <td className="py-2 pr-3">
                          {a.provider === CF_OPENROUTER ? (
                            <span className="inline-block px-2 py-0.5 rounded text-[11px] border bg-orange-50 text-orange-700 border-orange-200">CF OpenRouter</span>
                          ) : (
                            <div>{a.provider}</div>
                          )}
                        </td>
                        {isAdmin && (
                          <td className="py-2 pr-3">
                            <div>{a.studio || '—'}</div>
                            <div className="text-[10px] text-gray-400">{a.username || `uid ${a.uploaded_by}`}</div>
                          </td>
                        )}
                        <td className="py-2 pr-3">{ACCOUNT_TYPE_LABELS[a.account_type] ?? a.account_type}</td>
                        <td className="py-2 pr-3 font-mono text-xs text-gray-500">…{a.key_last8}</td>
                        <td className="py-2 pr-3">{m ? (
                            statusBadge(m.status, () =>
                              setFailTarget({ id: a.remote_account_id, alias: a.alias || `#${a.remote_account_id}` }),
                            )
                          ) : (
                            <span className="text-gray-300">—</span>
                          )}</td>
                        <td className="py-2 pr-3 text-right tabular-nums">{m?.requests ?? '—'}</td>
                        <td className="py-2 pr-3 text-right tabular-nums">
                          {m?.success_rate != null ? `${m.success_rate}%` : '—'}
                        </td>
                        <td className={`py-2 pr-3 text-right tabular-nums ${costTone}`}>
                          {usdSpent != null ? `$${usdSpent.toFixed(2)}` : '—'}
                        </td>
                        <td className="py-2 pr-3 text-right tabular-nums">
                          {isAdmin ? (
                            <div className="flex items-center justify-end gap-1">
                              <input
                                value={quotaDrafts[a.id] ?? ''}
                                onChange={e => setQuotaDrafts(prev => ({ ...prev, [a.id]: e.target.value }))}
                                placeholder="无限制"
                                className="w-16 border border-gray-300 rounded px-1.5 py-1 text-xs text-right"
                              />
                              <button
                                onClick={() => handleSaveQuota(a.id)}
                                disabled={savingQuota === a.id}
                                className="text-[11px] text-indigo-600 hover:text-indigo-800 disabled:opacity-50"
                              >
                                {savingQuota === a.id ? '…' : '存'}
                              </button>
                            </div>
                          ) : a.quota_usd > 0 ? (
                            `$${a.quota_usd.toFixed(2)}`
                          ) : (
                            '—'
                          )}
                        </td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>
          )}
        </section>
      </div>
      </>)}
      <FailReasonModal target={failTarget} load={api.supplierAccountFailReason} onClose={() => setFailTarget(null)} />
    </Layout>
  )
}
