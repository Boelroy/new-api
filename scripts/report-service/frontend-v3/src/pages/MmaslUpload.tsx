import { useCallback, useEffect, useMemo, useState } from 'react'
import { RefreshCw } from 'lucide-react'
import Layout from '../components/Layout'
import { Badge, Button, Card, Input, Select, Textarea } from '../components/ui'
import { toast } from '../components/feedback'
import {
  api,
  apiErrorMessage,
  mmaslError,
  ROLE_ADMIN,
  type MmaslDailyQuota,
  type MmaslOptions,
  type MmaslProvider,
  type MmaslSettings,
  type MmaslSubmission,
  type MmaslSubmissionPayload,
} from '../api'
import { getCachedRole, loadRole } from '../auth'

// mm-asl 上号 — submits keys to the mm-asl 供应商工作台 portal through the
// report-service proxy, which holds one shared portal login. The form follows
// the portal's own: the key field depends on the provider (one API Key, a
// Google ADC JSON, or a 智谱 batch of 1-20 keys), TPM is entered in w (万
// tokens/分钟). The page owns the submission id like the portal page does:
// it keeps the id when a submit's result is unknown, so a retry cannot
// create a duplicate, and takes a new one after submission_conflict or
// daily_limit_exceeded.

export const MMASL_STATUS: Record<string, { label: string; tone: 'success' | 'warning' | 'danger' | 'neutral' }> = {
  pending: { label: '待审批', tone: 'warning' },
  approved: { label: '待完成', tone: 'warning' },
  sending: { label: '处理中', tone: 'warning' },
  sent: { label: '已接收', tone: 'success' },
  rejected: { label: '已拒绝', tone: 'danger' },
  failed: { label: '录入失败', tone: 'danger' },
  unknown: { label: '待核对', tone: 'warning' },
  submitting: { label: '结果未知', tone: 'warning' },
}

const PROXY_TYPE_LABEL: Record<string, string> = {
  bind_multi: '代理池',
  bind_single: '单 IP',
  bind_custom: '自定义代理',
}

const REGION_LABEL: Record<string, string> = {
  US: '美国',
  SG: '新加坡',
  JP: '日本',
  TW: '中国台湾',
  MY: '马来西亚',
  ID: '印度尼西亚',
  UK: '英国',
}

function newSubmissionID(): string {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, '0')).join('')
}

// tpmFromWan turns the w (万 tokens/分钟) input into whole tokens/分钟, as the
// portal does: at most 4 decimals, so 0.0001w = 1 token.
function tpmFromWan(value: string): string | null {
  const m = /^(\d*)(?:\.(\d{0,4}))?$/.exec(value.trim())
  if (!m) return null
  const tokens = (m[1] + (m[2] || '').padEnd(4, '0')).replace(/^0+/, '')
  return tokens || null
}

export function mmaslTime(v: string | number | undefined): string {
  if (v === undefined || v === '' || v === 0) return '—'
  const d = typeof v === 'number' ? new Date(v < 1e12 ? v * 1000 : v) : new Date(v)
  return Number.isNaN(d.getTime()) ? String(v) : d.toLocaleString('zh-CN', { hour12: false })
}

export function receiptIDs(s: MmaslSubmission): string {
  const ids = [s.platform_id, ...(s.resources ?? []).map((r) => r.id)].filter((v) => v !== undefined && v !== '' && v !== null)
  return Array.from(new Set(ids.map(String))).join('、')
}

export default function MmaslUpload() {
  const [role, setRole] = useState<number | null>(getCachedRole())
  useEffect(() => {
    if (role !== null) return
    void loadRole().then(setRole)
  }, [role])
  const isAdmin = role !== null && role >= ROLE_ADMIN

  const [options, setOptions] = useState<MmaslOptions | null>(null)
  const [optionsError, setOptionsError] = useState('')
  const [quota, setQuota] = useState<MmaslDailyQuota | null>(null)
  const [submissions, setSubmissions] = useState<MmaslSubmission[]>([])
  const [loading, setLoading] = useState(false)

  const loadOptions = useCallback(() => {
    setOptionsError('')
    api
      .mmaslOptions()
      .then((o) => {
        setOptions(o)
        setQuota(o.daily_quota)
      })
      .catch((e) => setOptionsError(apiErrorMessage(e)))
  }, [])

  const loadSubmissions = useCallback(async () => {
    setLoading(true)
    try {
      const res = await api.mmaslSubmissions()
      setSubmissions(res.list ?? [])
      setQuota(res.daily_quota)
    } catch (e) {
      toast.error(apiErrorMessage(e))
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    loadOptions()
    void loadSubmissions()
  }, [loadOptions, loadSubmissions])

  return (
    <Layout title="mm-asl 上号" subtitle="提交 Key 到 mm-asl 供应商工作台">
      {isAdmin && (
        <SettingsCard
          onSaved={() => {
            loadOptions()
            void loadSubmissions()
          }}
        />
      )}
      {optionsError ? (
        <Card className="mb-4 p-4 text-sm text-destructive">mm-asl 连接失败：{optionsError}</Card>
      ) : (
        options && (
          <SubmitForm
            options={options}
            quota={quota}
            onQuota={setQuota}
            onSubmitted={() => void loadSubmissions()}
          />
        )
      )}
      <SubmissionsCard submissions={submissions} loading={loading} isAdmin={isAdmin} onRefresh={loadSubmissions} />
    </Layout>
  )
}

type SubmitResult = { ok: boolean; text: string }

function SubmitForm(props: {
  options: MmaslOptions
  quota: MmaslDailyQuota | null
  onQuota: (q: MmaslDailyQuota) => void
  onSubmitted: () => void
}) {
  const { options } = props
  const [providerValue, setProviderValue] = useState(options.providers[0]?.value ?? '')
  const provider: MmaslProvider | undefined = options.providers.find((p) => p.value === providerValue)
  const [catalog, setCatalog] = useState<string[]>([])
  const [catalogError, setCatalogError] = useState('')
  const [models, setModels] = useState<string[]>([])
  const [manualModels, setManualModels] = useState('')
  const [modelSearch, setModelSearch] = useState('')
  const [apiKey, setAPIKey] = useState('')
  const [adcConfig, setADCConfig] = useState('')
  const [batchKeys, setBatchKeys] = useState('')
  const [endpoint, setEndpoint] = useState('')
  const [region, setRegion] = useState('')
  const [proxyType, setProxyType] = useState('')
  const [proxyRegion, setProxyRegion] = useState(options.default_proxy_region)
  const [proxyURL, setProxyURL] = useState('')
  const [proxyChoices, setProxyChoices] = useState<{ region: string; available: boolean }[] | null>(null)
  const [tpmW, setTPMW] = useState(options.default_tpm_w)
  const [rpm, setRPM] = useState('')
  const [discount, setDiscount] = useState(options.default_discount)
  const [remark, setRemark] = useState('')
  const [submissionID, setSubmissionID] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [result, setResult] = useState<SubmitResult | null>(null)

  // Provider change resets the provider-specific fields and loads its models.
  useEffect(() => {
    if (!provider) return
    setModels([])
    setManualModels('')
    setModelSearch('')
    setAPIKey('')
    setADCConfig('')
    setBatchKeys('')
    setEndpoint('')
    setRegion(provider.value === 'google' ? 'US' : (provider.regions?.[0] ?? ''))
    setProxyType(provider.proxy_types[0] ?? '')
    setProxyRegion(provider.proxy_options ? '' : options.default_proxy_region)
    setProxyURL('')
    setRPM(String(provider.default_rpm))
    setSubmissionID('')
    setCatalog([])
    setCatalogError('')
    let live = true
    api
      .mmaslOptions(provider.value)
      .then((o) => live && setCatalog(o.models ?? []))
      .catch((e) => live && setCatalogError(apiErrorMessage(e)))
    return () => {
      live = false
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [providerValue])

  const loadProxyChoices = useCallback(() => {
    if (!provider?.proxy_options || !proxyType || proxyType === 'bind_custom') {
      setProxyChoices(null)
      return
    }
    setProxyChoices(null)
    api
      .mmaslProxyOptions(provider.value, proxyType)
      .then((res) => {
        setProxyChoices(res.list ?? [])
        setProxyRegion((cur) => (res.list.some((o) => o.region === cur && o.available) ? cur : ''))
      })
      .catch((e) => {
        setProxyChoices([])
        toast.error(`代理地区加载失败：${apiErrorMessage(e)}`)
      })
  }, [provider, proxyType])

  useEffect(() => {
    loadProxyChoices()
  }, [loadProxyChoices])

  const selectedModels = useMemo(() => {
    const manual = manualModels
      .split(',')
      .map((m) => m.trim())
      .filter(Boolean)
    return Array.from(new Set([...models, ...manual]))
  }, [models, manualModels])

  const keys = useMemo(() => {
    const seen = new Set<string>()
    return batchKeys
      .split(/\r?\n/)
      .map((k) => k.trim())
      .filter((k) => k !== '' && !seen.has(k) && seen.add(k))
  }, [batchKeys])

  if (!provider) return null
  const visibleModels = catalog.filter((m) => m.toLowerCase().includes(modelSearch.trim().toLowerCase()))
  const toggleModel = (m: string) => setModels((cur) => (cur.includes(m) ? cur.filter((x) => x !== m) : [...cur, m]))
  const customProxy = proxyType === 'bind_custom'
  const pickProxyRegion = provider.proxy_options && !customProxy

  async function submit() {
    if (!provider) return
    if (selectedModels.length === 0) return toast.error('请至少选择或填写一个模型')
    if (provider.key_mode === 'single' && !apiKey.trim()) return toast.error('请填写 API Key')
    if (provider.value === 'openrouter' && apiKey.trim().length < 20) return toast.error('OpenRouter Key 长度至少 20 位')
    if (provider.key_mode === 'adc' && !adcConfig.trim()) return toast.error('请填写 Google ADC JSON')
    if (provider.key_mode === 'batch') {
      if (keys.length === 0 || keys.length > 20) return toast.error('每次填写 1 至 20 个 API Key')
      if (keys.some((k) => /\s/.test(k))) return toast.error('单个 API Key 不能包含空白')
    }
    if (provider.needs_endpoint && !endpoint.trim()) return toast.error(provider.value === 'aws_third' ? '请填写推理配置 ARN' : '请填写资源地址')
    if (provider.regions?.length && !region) return toast.error('请选择账号注册地')
    if (customProxy && !proxyURL.trim()) return toast.error('请填写自定义代理地址')
    if (!customProxy && !proxyRegion.trim()) return toast.error('请选择或填写代理地区')
    const tpm = tpmFromWan(tpmW)
    if (!tpm) return toast.error('TPM 请按 w 填写正数，最多 4 位小数（0.0001w = 1 token/分钟）')
    if (!/^[1-9]\d*$/.test(rpm.trim())) return toast.error('RPM 须为正整数')
    if (!(Number(discount) > 0)) return toast.error('折扣须为正数')

    const id = submissionID || newSubmissionID()
    setSubmissionID(id)
    const payload: MmaslSubmissionPayload = {
      id,
      provider: provider.value,
      models: selectedModels,
      tpm,
      rpm: rpm.trim(),
      discount: discount.trim(),
      remark: remark.trim() || undefined,
      proxy_type: proxyType || undefined,
      proxy_region: customProxy ? undefined : proxyRegion.trim(),
      proxy_url: customProxy ? proxyURL.trim() : undefined,
      endpoint: provider.needs_endpoint ? endpoint.trim() : undefined,
      region: provider.regions?.length ? region : undefined,
    }
    if (provider.key_mode === 'single') payload.api_key = apiKey.trim()
    if (provider.key_mode === 'adc') payload.adc_config = adcConfig
    if (provider.key_mode === 'batch') payload.api_keys = keys

    setSubmitting(true)
    setResult(null)
    try {
      const res = await api.mmaslSubmit(payload)
      setSubmissionID('')
      setAPIKey('')
      setADCConfig('')
      setBatchKeys('')
      if (res.list) {
        const counts = new Map<string, number>()
        res.list.forEach((s) => counts.set(s.status, (counts.get(s.status) ?? 0) + 1))
        const parts = Array.from(counts, ([st, n]) => `${MMASL_STATUS[st]?.label ?? st} ${n} 条`)
        setResult({ ok: true, text: `智谱录入已保存 ${res.list.length} 条 · ${parts.join(' · ')}` })
      } else {
        const ids = receiptIDs(res)
        const text = [MMASL_STATUS[res.status]?.label ?? res.status, res.message, ids && `账号 ID ${ids}`].filter(Boolean).join(' · ')
        setResult({ ok: res.status !== 'failed', text })
      }
      toast.success('已提交')
    } catch (e) {
      const err = mmaslError(e)
      if (err.daily_quota) props.onQuota(err.daily_quota)
      if (err.code === 'submission_conflict' || err.code === 'daily_limit_exceeded') setSubmissionID('')
      const unknown = err.code === 'forward_result_pending' || err.status === undefined || err.status >= 500 || err.status === 401
      setResult({
        ok: false,
        text: unknown
          ? `${err.message}。尚未确认是否已保存，请先查看下方提交记录；如需重试，直接再次提交（沿用同一提交单）。`
          : err.message,
      })
      toast.error(err.message)
    } finally {
      setSubmitting(false)
      props.onSubmitted()
    }
  }

  const quota = props.quota

  return (
    <div className="mb-4 grid gap-4 lg:grid-cols-[minmax(0,1fr)_360px]">
      <Card className="space-y-4 p-4">
        {options.mode === 'mock' && (
          <div className="rounded-md bg-warning/10 px-3 py-2 text-xs text-warning">
            mm-asl 当前为模拟环境，提交不会发送到真实平台。
          </div>
        )}
        <div className="grid gap-4 sm:grid-cols-2">
          <label className="space-y-1.5">
            <span className="text-xs font-medium text-muted-foreground">供应商类型</span>
            <Select className="w-full" value={providerValue} disabled={submitting} onChange={(e) => setProviderValue(e.target.value)}>
              {options.providers.map((p) => (
                <option key={p.value} value={p.value}>
                  {p.label}
                </option>
              ))}
            </Select>
          </label>
          {provider.needs_endpoint && (
            <label className="space-y-1.5">
              <span className="text-xs font-medium text-muted-foreground">
                {provider.value === 'aws_third' ? 'Bedrock 推理配置 ARN' : 'Azure OpenAI 资源地址'}
              </span>
              <Input
                value={endpoint}
                spellCheck={false}
                autoComplete="off"
                placeholder={provider.value === 'aws_third' ? 'arn:aws:bedrock:region:account:inference-profile/…' : 'https://你的资源.openai.azure.com/'}
                onChange={(e) => setEndpoint(e.target.value)}
              />
            </label>
          )}
        </div>

        {provider.key_mode === 'single' && (
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-muted-foreground">API Key</span>
            <Input
              type="password"
              className="font-mono"
              value={apiKey}
              autoComplete="new-password"
              spellCheck={false}
              onChange={(e) => setAPIKey(e.target.value)}
            />
          </label>
        )}
        {provider.key_mode === 'adc' && (
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-muted-foreground">Google ADC 凭据（JSON）</span>
            <Textarea
              className="min-h-24 font-mono text-xs"
              value={adcConfig}
              spellCheck={false}
              autoComplete="off"
              onChange={(e) => setADCConfig(e.target.value)}
            />
          </label>
        )}
        {provider.key_mode === 'batch' && (
          <label className="block space-y-1.5">
            <span className="flex items-center justify-between text-xs font-medium text-muted-foreground">
              <span>API Key（每行一个，1-20 个，自动去重；本批共用所选模型）</span>
              <span className="tnum">{keys.length} 个</span>
            </span>
            <Textarea
              className="min-h-32 font-mono text-xs"
              value={batchKeys}
              spellCheck={false}
              autoComplete="off"
              onChange={(e) => setBatchKeys(e.target.value)}
            />
          </label>
        )}

        <div className="space-y-1.5">
          <div className="flex items-center justify-between gap-2">
            <span className="text-xs font-medium text-muted-foreground">
              模型（已选 {selectedModels.length}）{provider.value === 'aws_third' && ' · 单个 ARN 每次一个模型'}
            </span>
            <div className="flex items-center gap-1">
              <Button variant="ghost" size="sm" onClick={() => setModels(Array.from(new Set([...models, ...visibleModels])))}>
                全选
              </Button>
              <Button variant="ghost" size="sm" onClick={() => setModels([])}>
                清空
              </Button>
            </div>
          </div>
          <Input value={modelSearch} placeholder="搜索可选模型…" onChange={(e) => setModelSearch(e.target.value)} />
          <div className="grid max-h-48 gap-1 overflow-y-auto rounded-lg border border-border p-2 sm:grid-cols-2">
            {visibleModels.map((m) => (
              <label key={m} className="flex min-w-0 items-center gap-2 rounded px-1 py-0.5 text-xs hover:bg-muted">
                <Input type="checkbox" checked={models.includes(m)} onChange={() => toggleModel(m)} />
                <span className="truncate font-mono" title={m}>
                  {m}
                </span>
              </label>
            ))}
            {visibleModels.length === 0 && (
              <p className="p-2 text-xs text-muted-foreground">{catalogError ? `模型加载失败：${catalogError}` : '无可选模型，可在下方手动填写'}</p>
            )}
          </div>
          <Input
            value={manualModels}
            spellCheck={false}
            placeholder="手动填写模型，多个用英文逗号分隔"
            onChange={(e) => setManualModels(e.target.value)}
          />
        </div>

        <div className="grid gap-4 sm:grid-cols-2">
          {provider.regions && provider.regions.length > 0 && (
            <label className="space-y-1.5">
              <span className="text-xs font-medium text-muted-foreground">账号注册地</span>
              <Select className="w-full" value={region} onChange={(e) => setRegion(e.target.value)}>
                {provider.regions.map((r) => (
                  <option key={r} value={r}>
                    {r}（{REGION_LABEL[r] ?? r}）
                  </option>
                ))}
              </Select>
            </label>
          )}
          <label className="space-y-1.5">
            <span className="text-xs font-medium text-muted-foreground">代理类型</span>
            <Select className="w-full" value={proxyType} onChange={(e) => setProxyType(e.target.value)}>
              {provider.proxy_types.map((t) => (
                <option key={t} value={t}>
                  {PROXY_TYPE_LABEL[t] ?? t}
                </option>
              ))}
            </Select>
          </label>
          {customProxy ? (
            <label className="space-y-1.5">
              <span className="text-xs font-medium text-muted-foreground">自定义代理地址</span>
              <Input type="password" value={proxyURL} maxLength={2048} autoComplete="off" onChange={(e) => setProxyURL(e.target.value)} />
            </label>
          ) : pickProxyRegion ? (
            <label className="space-y-1.5">
              <span className="flex items-center justify-between text-xs font-medium text-muted-foreground">
                <span>代理地区</span>
                <button type="button" className="text-primary hover:underline" onClick={loadProxyChoices}>
                  刷新
                </button>
              </span>
              <Select
                className="w-full"
                value={proxyRegion}
                disabled={!proxyChoices || proxyChoices.length === 0}
                onChange={(e) => setProxyRegion(e.target.value)}
              >
                <option value="" disabled>
                  {proxyChoices === null ? '正在加载代理地区…' : proxyChoices.length ? '请选择代理地区' : '暂无代理地区'}
                </option>
                {(proxyChoices ?? []).map((o) => (
                  <option key={o.region} value={o.region} disabled={!o.available}>
                    {o.available ? o.region : `${o.region}（可用代理不足）`}
                  </option>
                ))}
              </Select>
            </label>
          ) : (
            <label className="space-y-1.5">
              <span className="text-xs font-medium text-muted-foreground">代理地区</span>
              <Input value={proxyRegion} maxLength={30} onChange={(e) => setProxyRegion(e.target.value)} />
            </label>
          )}
          <label className="space-y-1.5">
            <span className="text-xs font-medium text-muted-foreground">TPM（w，万 tokens/分钟）</span>
            <Input value={tpmW} inputMode="decimal" onChange={(e) => setTPMW(e.target.value)} />
          </label>
          <label className="space-y-1.5">
            <span className="text-xs font-medium text-muted-foreground">RPM</span>
            <Input value={rpm} inputMode="numeric" onChange={(e) => setRPM(e.target.value)} />
          </label>
          <label className="space-y-1.5">
            <span className="text-xs font-medium text-muted-foreground">供应商填报折扣（%，可超过 100）</span>
            <Input value={discount} inputMode="decimal" onChange={(e) => setDiscount(e.target.value)} />
          </label>
          <label className="space-y-1.5 sm:col-span-2">
            <span className="text-xs font-medium text-muted-foreground">审批备注（可选）</span>
            <Textarea className="min-h-16" value={remark} maxLength={300} onChange={(e) => setRemark(e.target.value)} />
          </label>
        </div>

        <div className="flex items-center justify-end gap-3">
          {submissionID && !submitting && (
            <span className="text-xs text-muted-foreground">重试将沿用上一张提交单</span>
          )}
          <Button onClick={submit} disabled={submitting || (quota !== null && quota.remaining <= 0)}>
            {submitting ? '提交中…' : '提交录入'}
          </Button>
        </div>
      </Card>

      <Card className="space-y-3 p-4">
        <div className="text-sm font-semibold">当日额度</div>
        {quota ? (
          <div className="grid grid-cols-3 gap-2 text-center">
            {[
              ['上限', quota.limit],
              ['已用', quota.used],
              ['剩余', quota.remaining],
            ].map(([label, v]) => (
              <div key={label} className="rounded-md bg-muted px-2 py-2">
                <div className="text-xs text-muted-foreground">{label}</div>
                <div className={`text-lg font-semibold tnum ${label === '剩余' && Number(v) <= 0 ? 'text-destructive' : ''}`}>{v}</div>
              </div>
            ))}
          </div>
        ) : (
          <p className="text-xs text-muted-foreground">门户未返回额度。</p>
        )}
        <div className="pt-2 text-sm font-semibold">提交结果</div>
        {result ? (
          <p className={`rounded-md bg-muted px-2.5 py-2 text-xs break-words ${result.ok ? '' : 'text-destructive'}`}>{result.text}</p>
        ) : (
          <p className="text-xs text-muted-foreground">提交后这里显示结果。</p>
        )}
      </Card>
    </div>
  )
}

function SubmissionsCard(props: { submissions: MmaslSubmission[]; loading: boolean; isAdmin: boolean; onRefresh: () => Promise<void> }) {
  const [keyword, setKeyword] = useState('')
  const [busy, setBusy] = useState('')
  const term = keyword.trim().toLowerCase()
  const rows = props.submissions.filter((s) =>
    [s.id, s.provider, s.model, s.models, s.api_key_preview, receiptIDs(s), s.message, s.remark, s.uploader]
      .join(' ')
      .toLowerCase()
      .includes(term),
  )

  async function act(s: MmaslSubmission, action: 'sync' | 'send') {
    setBusy(s.id)
    try {
      const res = await api.mmaslSubmissionAction(s.id, action)
      const ids = res.status ? receiptIDs(res) : ''
      toast.success([action === 'sync' ? '已同步' : '已继续提交', ids && `账号 ID ${ids}`].filter(Boolean).join(' · '))
      await props.onRefresh()
    } catch (e) {
      toast.error(mmaslError(e).message)
    } finally {
      setBusy('')
    }
  }

  return (
    <Card className="space-y-3 p-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="text-sm font-semibold">
          提交记录 <span className="text-muted-foreground tnum">/ {props.submissions.length}</span>
        </div>
        <div className="flex items-center gap-2">
          <Input className="w-56" value={keyword} placeholder="搜索提交单、账号 ID、模型…" onChange={(e) => setKeyword(e.target.value)} />
          <Button variant="outline" size="sm" onClick={() => void props.onRefresh()} disabled={props.loading}>
            <RefreshCw className="size-4" />
            刷新
          </Button>
        </div>
      </div>
      <div className="overflow-x-auto rounded-lg border border-border">
        <table className="w-full text-left text-xs">
          <thead className="bg-muted/50 text-muted-foreground">
            <tr>
              <th className="px-3 py-2 font-medium">提交时间</th>
              <th className="px-3 py-2 font-medium">供应商与模型</th>
              <th className="px-3 py-2 font-medium">Key</th>
              {props.isAdmin && <th className="px-3 py-2 font-medium">上传人</th>}
              <th className="px-3 py-2 font-medium">状态</th>
              <th className="px-3 py-2 font-medium">账号 ID</th>
              <th className="px-3 py-2 font-medium">消息</th>
              <th className="px-3 py-2 font-medium">操作</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((s) => {
              const st = MMASL_STATUS[s.status] ?? { label: s.status || '—', tone: 'neutral' as const }
              const canSync = s.status === 'sent' && (!s.platform_id || s.receipt_pending)
              const canSend = s.status === 'approved'
              return (
                <tr key={s.id} className="border-t border-border align-top">
                  <td className="whitespace-nowrap px-3 py-2 text-muted-foreground">
                    <div>{mmaslTime(s.created_at)}</div>
                    <div className="font-mono" title={s.id}>
                      {s.id.slice(0, 8)}…
                    </div>
                  </td>
                  <td className="max-w-72 px-3 py-2">
                    <div>{s.provider || '—'}</div>
                    <div className="truncate text-muted-foreground" title={s.model || s.models}>
                      {s.model || s.models || '—'}
                    </div>
                    {s.remark && <div className="truncate text-muted-foreground">{s.remark}</div>}
                  </td>
                  <td className="px-3 py-2 font-mono">{s.api_key_preview || '—'}</td>
                  {props.isAdmin && <td className="px-3 py-2">{s.uploader || '—'}</td>}
                  <td className="px-3 py-2">
                    <Badge tone={st.tone}>{st.label}</Badge>
                    {s.local_only && <div className="mt-1 text-muted-foreground">门户未列出</div>}
                  </td>
                  <td className="px-3 py-2 font-mono">{receiptIDs(s) || '—'}</td>
                  <td className="max-w-60 px-3 py-2">
                    {s.message && <div className="break-words">{s.message}</div>}
                    {s.upstream_error && <div className="break-words text-destructive">{s.upstream_error}</div>}
                    {!s.message && !s.upstream_error && '—'}
                  </td>
                  <td className="whitespace-nowrap px-3 py-2">
                    {canSync && (
                      <Button variant="outline" size="sm" disabled={busy === s.id} onClick={() => void act(s, 'sync')}>
                        同步账号 ID
                      </Button>
                    )}
                    {canSend && (
                      <Button variant="outline" size="sm" disabled={busy === s.id} onClick={() => void act(s, 'send')}>
                        继续提交
                      </Button>
                    )}
                    {!canSync && !canSend && '—'}
                  </td>
                </tr>
              )
            })}
          </tbody>
        </table>
        {rows.length === 0 && (
          <p className="p-6 text-center text-xs text-muted-foreground">{props.loading ? '加载中…' : '暂无提交记录'}</p>
        )}
      </div>
    </Card>
  )
}

// SettingsCard — admin-only shared portal login, stored in report_config
// through /api/mmasl/settings (it overrides the MMASL_* env) and used from
// the next portal call on. Blank password leaves the stored one unchanged.
function SettingsCard(props: { onSaved: () => void }) {
  const [settings, setSettings] = useState<MmaslSettings | null>(null)
  const [baseURL, setBaseURL] = useState('')
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    api
      .getMmaslSettings()
      .then((s) => {
        setSettings(s)
        setBaseURL(s.base_url)
        setUsername(s.username)
      })
      .catch((e) => toast.error(apiErrorMessage(e)))
  }, [])

  async function save() {
    setSaving(true)
    try {
      const s = await api.setMmaslSettings({ base_url: baseURL, username, ...(password ? { password } : {}) })
      setSettings(s)
      setPassword('')
      toast.success('已保存，立即生效')
      props.onSaved()
    } catch (e) {
      toast.error(apiErrorMessage(e))
    } finally {
      setSaving(false)
    }
  }

  return (
    <Card className="mb-4 space-y-3 p-4">
      <div className="flex items-center gap-2 text-sm font-semibold">
        mm-asl 门户配置（管理员）
        {settings && <Badge tone={settings.configured ? 'success' : 'warning'}>{settings.configured ? '已配置' : '未配置'}</Badge>}
      </div>
      <p className="text-xs text-muted-foreground">
        门户地址、账号、密码保存在 report_config 配置里（不是环境变量），保存后立即生效，所有 mm-asl 用户共用这一个门户登录。
      </p>
      <div className="grid gap-4 sm:grid-cols-3">
        <label className="space-y-1.5">
          <span className="text-xs font-medium text-muted-foreground">门户地址</span>
          <Input value={baseURL} placeholder="https://host:port" onChange={(e) => setBaseURL(e.target.value)} />
        </label>
        <label className="space-y-1.5">
          <span className="text-xs font-medium text-muted-foreground">登录账号</span>
          <Input value={username} autoComplete="off" onChange={(e) => setUsername(e.target.value)} />
        </label>
        <label className="space-y-1.5">
          <span className="text-xs font-medium text-muted-foreground">登录密码{settings?.password_set ? '（已设置）' : ''}</span>
          <Input
            type="password"
            value={password}
            autoComplete="new-password"
            placeholder={settings?.password_set ? '留空不修改' : ''}
            onChange={(e) => setPassword(e.target.value)}
          />
        </label>
      </div>
      <div className="flex items-center justify-end">
        <Button onClick={save} disabled={saving || !settings}>
          {saving ? '保存中…' : '保存'}
        </Button>
      </div>
    </Card>
  )
}
