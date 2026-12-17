import { useCallback, useEffect, useState } from 'react'
import { RefreshCw } from 'lucide-react'
import Layout from '../components/Layout'
import { Button, Card, Input, Select } from '../components/ui'
import { toast } from '../components/feedback'
import {
  api,
  apiErrorMessage,
  mmaslError,
  ROLE_ADMIN,
  type MmaslBills,
  type MmaslRealtime,
  type MmaslRequests,
  type MmaslResource,
} from '../api'
import { getCachedRole, loadRole } from '../auth'

// mm-asl 用量 — the portal's bills, realtime summary and request log, scoped
// by report-service to the receipt accounts of the caller's own submissions
// (admins see every account). Bills are in 元 by day; the request log is
// paged by the portal one account at a time, its cost in 微元. Times are
// 北京时间, as on the portal.

// beijing formats a moment as 北京时间 YYYY-MM-DDTHH:mm.
function beijing(d: Date): string {
  return new Date(d.getTime() + 8 * 3600_000).toISOString().slice(0, 16)
}

function yuan(v: number | string | undefined | null): string {
  return `¥${Number(v ?? 0).toLocaleString('zh-CN', { minimumFractionDigits: 2, maximumFractionDigits: 6 })}`
}

function num(v: number | null | undefined): string {
  return v == null ? '—' : Math.round(v).toLocaleString('zh-CN')
}

export default function MmaslUsage() {
  const [role, setRole] = useState<number | null>(getCachedRole())
  useEffect(() => {
    if (role !== null) return
    void loadRole().then(setRole)
  }, [role])
  const isAdmin = role !== null && role >= ROLE_ADMIN

  const [resources, setResources] = useState<MmaslResource[]>([])
  const [loadingResources, setLoadingResources] = useState(false)

  const loadResources = useCallback(async () => {
    setLoadingResources(true)
    try {
      const res = await api.mmaslResources()
      setResources(res.resources ?? [])
    } catch (e) {
      toast.error(apiErrorMessage(e))
    } finally {
      setLoadingResources(false)
    }
  }, [])

  useEffect(() => {
    void loadResources()
  }, [loadResources])

  return (
    <Layout title="mm-asl 用量" subtitle="已录入账号的账单、实时消费与请求日志">
      <Card className="mb-4 space-y-3 p-4">
        <div className="flex items-center justify-between gap-2">
          <div className="text-sm font-semibold">
            {isAdmin ? '回执账号' : '我的账号'} <span className="text-muted-foreground tnum">/ {resources.length}</span>
          </div>
          <Button variant="outline" size="sm" onClick={() => void loadResources()} disabled={loadingResources}>
            <RefreshCw className="size-4" />
            刷新
          </Button>
        </div>
        {resources.length === 0 ? (
          <p className="text-xs text-muted-foreground">
            {loadingResources ? '加载中…' : '还没有已录入的账号；提交被接收并同步账号 ID 后会出现在这里。'}
          </p>
        ) : (
          <div className="flex flex-wrap gap-2">
            {resources.map((r) => (
              <span key={r.id} className="rounded-md bg-muted px-2.5 py-1 text-xs">
                <span className="font-mono">{r.id}</span>
                {r.alias && r.alias !== r.id && <span className="ml-1.5 text-muted-foreground">{r.alias}</span>}
                {isAdmin && <span className="ml-1.5 text-muted-foreground">· {r.uploader || '门户直录'}</span>}
              </span>
            ))}
          </div>
        )}
      </Card>
      <BillsCard resources={resources} isAdmin={isAdmin} />
      <RealtimeCard resources={resources} isAdmin={isAdmin} />
    </Layout>
  )
}

function AccountSelect(props: { resources: MmaslResource[]; value: string; allLabel: string; onChange: (v: string) => void }) {
  return (
    <Select className="w-full" value={props.value} onChange={(e) => props.onChange(e.target.value)}>
      <option value="">{props.allLabel}</option>
      {props.resources.map((r) => (
        <option key={r.id} value={r.id}>
          {r.id}
          {r.alias && r.alias !== r.id ? ` · ${r.alias}` : ''}
        </option>
      ))}
    </Select>
  )
}

function BillsCard(props: { resources: MmaslResource[]; isAdmin: boolean }) {
  const today = beijing(new Date()).slice(0, 10)
  const [start, setStart] = useState(beijing(new Date(Date.now() - 6 * 86400_000)).slice(0, 10))
  const [end, setEnd] = useState(today)
  const [account, setAccount] = useState('')
  const [data, setData] = useState<MmaslBills | null>(null)
  const [loading, setLoading] = useState(false)

  async function load() {
    if (!start || !end || start > end) return toast.error('请选择有效的日期区间')
    setLoading(true)
    try {
      setData(await api.mmaslBills({ start, end, account_id: account || undefined }))
    } catch (e) {
      toast.error(mmaslError(e).message)
    } finally {
      setLoading(false)
    }
  }

  const byAccount = data?.by_account ?? []
  const list = data?.list ?? []
  const total = data?.total ?? byAccount.reduce((sum, r) => sum + Number(r.cost || 0), 0)

  return (
    <Card className="mb-4 space-y-3 p-4">
      <div className="text-sm font-semibold">账单（元，按日）</div>
      <div className="grid gap-3 sm:grid-cols-[1fr_1fr_1.5fr_auto] sm:items-end">
        <label className="space-y-1.5">
          <span className="text-xs font-medium text-muted-foreground">开始日期</span>
          <Input type="date" value={start} max={today} onChange={(e) => setStart(e.target.value)} />
        </label>
        <label className="space-y-1.5">
          <span className="text-xs font-medium text-muted-foreground">结束日期</span>
          <Input type="date" value={end} max={today} onChange={(e) => setEnd(e.target.value)} />
        </label>
        <label className="space-y-1.5">
          <span className="text-xs font-medium text-muted-foreground">账号</span>
          <AccountSelect resources={props.resources} value={account} allLabel="全部已提交账号" onChange={setAccount} />
        </label>
        <Button onClick={() => void load()} disabled={loading}>
          {loading ? '查询中…' : '查询账单'}
        </Button>
      </div>
      {data && (
        <>
          <p className="text-xs text-muted-foreground">
            {byAccount.length} 个账号 · 区间累计 <span className="font-medium text-foreground tnum">{yuan(total)}</span>
          </p>
          <div className="grid gap-4 lg:grid-cols-2">
            <UsageTable
              headers={['内部账号 ID', ...(props.isAdmin ? ['上传人'] : []), '区间消费']}
              rows={byAccount.map((r) => [String(r.internal_account_id), ...(props.isAdmin ? [r.uploader || '—'] : []), yuan(r.cost)])}
              empty="所选区间没有账单"
            />
            <UsageTable
              headers={['日期', '内部账号 ID', '模型', '消费']}
              rows={list.map((r) => [r.ds_text || '—', String(r.internal_account_id), r.model_name || '—', yuan(r.cost)])}
              empty="所选区间没有账单明细"
            />
          </div>
        </>
      )}
    </Card>
  )
}

function RealtimeCard(props: { resources: MmaslResource[]; isAdmin: boolean }) {
  const now = beijing(new Date())
  const [start, setStart] = useState(`${now.slice(0, 10)}T00:00`)
  const [end, setEnd] = useState(now)
  const [account, setAccount] = useState('')
  const [realtime, setRealtime] = useState<MmaslRealtime | null>(null)
  const [realtimeError, setRealtimeError] = useState('')
  const [logs, setLogs] = useState<MmaslRequests | null>(null)
  const [logsError, setLogsError] = useState('')
  const [page, setPage] = useState(1)
  // The portal pages the log by cursor: page n+1 needs page n's next_cursor.
  const [cursors, setCursors] = useState<Record<number, unknown>>({})
  const [loading, setLoading] = useState(false)
  const [query, setQuery] = useState<{ start: string; end: string; account: string } | null>(null)

  // A supplier with one account reads its log without picking it.
  const logAccount = account || (!props.isAdmin && props.resources.length === 1 ? props.resources[0].id : '')

  async function loadLogs(q: { start: string; end: string; account: string }, p: number, cur: Record<number, unknown>) {
    setLogsError('')
    if (!props.isAdmin && !q.account) {
      setLogs(null)
      setLogsError(props.resources.length ? '请选择一个账号查看请求日志。' : '还没有可查询的账号。')
      return
    }
    try {
      const res = await api.mmaslRequests({
        start: q.start,
        end: q.end,
        page: p,
        cursor: cur[p] !== undefined ? JSON.stringify(cur[p]) : undefined,
        account_id: q.account || undefined,
      })
      setLogs(res)
      setPage(p)
      if (res.next_cursor) setCursors({ ...cur, [p + 1]: res.next_cursor })
    } catch (e) {
      setLogs(null)
      setLogsError(mmaslError(e).message)
    }
  }

  async function search() {
    if (!start || !end || start > end) return toast.error('请选择有效的时间区间')
    const q = { start, end, account: logAccount }
    setQuery(q)
    setCursors({})
    setLoading(true)
    setRealtimeError('')
    await Promise.all([
      api
        .mmaslRealtime({ start, end })
        .then(setRealtime)
        .catch((e) => {
          setRealtime(null)
          setRealtimeError(mmaslError(e).message)
        }),
      loadLogs(q, 1, {}),
    ])
    setLoading(false)
  }

  async function goPage(p: number) {
    if (!query) return
    setLoading(true)
    await loadLogs(query, p, cursors)
    setLoading(false)
  }

  const rows = realtime?.by_account ?? []
  const totals = realtime?.totals
  const summary = [
    ['今日累计', yuan(totals?.today_cost_yuan ?? realtime?.today?.cost_yuan)],
    ['区间消费', yuan(totals?.range_cost_yuan ?? realtime?.range?.cost_yuan)],
    ['RPM', num(totals?.rpm ?? realtime?.realtime_rate?.rpm)],
    ['TPM', num(totals?.tpm ?? realtime?.realtime_rate?.tpm)],
  ]
  const pages = logs?.total && logs.page_size ? Math.max(1, Math.ceil(logs.total / logs.page_size)) : 1

  return (
    <Card className="space-y-3 p-4">
      <div className="text-sm font-semibold">实时汇总与请求日志（北京时间）</div>
      <div className="grid gap-3 sm:grid-cols-[1fr_1fr_1.5fr_auto] sm:items-end">
        <label className="space-y-1.5">
          <span className="text-xs font-medium text-muted-foreground">开始时间</span>
          <Input type="datetime-local" value={start} onChange={(e) => setStart(e.target.value)} />
        </label>
        <label className="space-y-1.5">
          <span className="text-xs font-medium text-muted-foreground">结束时间</span>
          <Input type="datetime-local" value={end} max={now} onChange={(e) => setEnd(e.target.value)} />
        </label>
        <label className="space-y-1.5">
          <span className="text-xs font-medium text-muted-foreground">日志账号</span>
          <AccountSelect
            resources={props.resources}
            value={account}
            allLabel={props.isAdmin ? '全部可见账号' : props.resources.length === 1 ? props.resources[0].id : '请选择账号'}
            onChange={setAccount}
          />
        </label>
        <Button onClick={() => void search()} disabled={loading}>
          {loading ? '查询中…' : '查询'}
        </Button>
      </div>

      {realtimeError && <p className="text-xs text-destructive">实时汇总：{realtimeError}</p>}
      {realtime && (
        <>
          {realtime.realtime_supported === false && <p className="text-xs text-muted-foreground">门户当前不支持实时 RPM / TPM。</p>}
          <div className="grid gap-3 sm:grid-cols-4">
            {summary.map(([label, v]) => (
              <div key={label} className="rounded-md bg-muted px-3 py-2">
                <div className="text-xs text-muted-foreground">{label}</div>
                <div className="mt-0.5 text-lg font-semibold tnum">{v}</div>
              </div>
            ))}
          </div>
          <UsageTable
            headers={['内部账号 ID', ...(props.isAdmin ? ['上传人'] : []), 'RPM', 'TPM', '区间请求数', '区间 Token', '区间消费', '今日累计']}
            rows={rows.map((r) => [
              r.label || r.key || String(r.internal_account_id ?? '—'),
              ...(props.isAdmin ? [r.uploader || '—'] : []),
              num(r.rpm),
              num(r.tpm),
              num(r.requests ?? 0),
              num(r.tokens ?? 0),
              yuan(r.cost_yuan),
              yuan(r.today_cost_yuan),
            ])}
            empty="暂无统计数据"
          />
        </>
      )}

      {logsError && <p className="text-xs text-muted-foreground">请求日志：{logsError}</p>}
      {logs && (
        <>
          <UsageTable
            headers={['请求时间', '内部账号 ID', '厂商', '模型', '状态码', '输入 Token', '输出 Token', '消费', '耗时（ms）']}
            rows={(logs.list ?? []).map((r) => [
              r.create_time,
              String(r.internal_account_id ?? '—'),
              r.provider_name || '—',
              r.model_name || '—',
              String(r.status_code || r.err_code || '—'),
              num(r.prompt_tokens),
              num(r.completion_tokens),
              yuan(Number(r.cost || 0) / 1_000_000),
              num(r.duration_ms),
            ])}
            empty="所选范围内没有请求记录"
          />
          <div className="flex items-center justify-end gap-2 text-xs text-muted-foreground">
            <span className="tnum">
              第 {page} / {pages} 页{logs.total != null && ` · 共 ${logs.total} 条`}
            </span>
            <Button variant="outline" size="sm" disabled={loading || page <= 1} onClick={() => void goPage(page - 1)}>
              上一页
            </Button>
            <Button variant="outline" size="sm" disabled={loading || page >= pages} onClick={() => void goPage(page + 1)}>
              下一页
            </Button>
          </div>
        </>
      )}
    </Card>
  )
}

function UsageTable(props: { headers: string[]; rows: string[][]; empty: string }) {
  return (
    <div className="overflow-x-auto rounded-lg border border-border">
      <table className="w-full text-left text-xs">
        <thead className="bg-muted/50 text-muted-foreground">
          <tr>
            {props.headers.map((h) => (
              <th key={h} className="whitespace-nowrap px-3 py-2 font-medium">
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {props.rows.map((row, i) => (
            <tr key={i} className="border-t border-border">
              {row.map((cell, j) => (
                <td key={j} className="whitespace-nowrap px-3 py-2 tnum">
                  {cell}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
      {props.rows.length === 0 && <p className="p-6 text-center text-xs text-muted-foreground">{props.empty}</p>}
    </div>
  )
}
