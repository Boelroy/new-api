import { Fragment, useCallback, useEffect, useMemo, useState } from 'react'
import { ChevronDown, ChevronRight, Download } from 'lucide-react'
import Layout from '../components/Layout'
import { Badge, Button, Card, Input, Select } from '../components/ui'
import { toast } from '../components/feedback'
import { downloadCSV } from '../lib/csv'
import { thisBeijingMonth } from '../lib/month'
import { getCachedRole, loadRole } from '../auth'
import {
  api,
  ROLE_SUPER_ADMIN,
  type TencentUsageAmount,
  type TencentUsageGroup,
  type TencentUsageResponse,
  type TencentUsageRow,
} from '../api'

// 腾讯一站 · 长河理想用量 — each Beijing day's original cost (before discounts) of
// the month across 账号 1 / 账号 2 / CCMax, grouped by platform or by vendor
// (the statement's column C), from the server's cache (refreshed hourly).
// Amounts lead with U (USD at the system fx rate), then ¥. The sources carry
// no request or token counts, so only cost is shown. tencent_viewer sees this
// page and nothing else, so nothing it shows says 腾讯 (title, labels, CSV
// name); super admins can also recompute a month.

// USAGE_TITLE names the page everywhere it is shown, including the browser tab.
export const USAGE_TITLE = '长河理想用量'

type GroupBy = 'platform' | 'vendor'

// How often the page asks again while the month is computed.
const POLL_MS = 5000

// SERIES_COLORS colour the groups in the chart and legend, in group order.
const SERIES_COLORS = ['var(--chart-1)', 'var(--chart-4)', 'var(--chart-3)', 'var(--chart-2)', 'var(--chart-5)', '#7c5c9e', '#3f7a8c', '#a35a4a']

const fmt = (v: number) => v.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 })

// Money shows an amount as U first, ¥ second.
function Money(props: { amount: TencentUsageAmount; className?: string }) {
  return (
    <span className={props.className}>
      <span className="tnum">U {fmt(props.amount.usd)}</span>
      <span className="ml-1.5 text-muted-foreground tnum">¥{fmt(props.amount.rmb)}</span>
    </span>
  )
}

function beijingMinute(unix: number): string {
  return new Date((unix + 8 * 3600) * 1000).toISOString().slice(0, 16).replace('T', ' ')
}

export default function TencentUsage() {
  const [month, setMonth] = useState(thisBeijingMonth())
  const [groupBy, setGroupBy] = useState<GroupBy>('platform')
  const [data, setData] = useState<TencentUsageResponse | null>(null)
  const [loading, setLoading] = useState(false)
  const [refreshing, setRefreshing] = useState(false)
  const [role, setRole] = useState<number | null>(getCachedRole())
  const validMonth = /^\d{4}-\d{2}$/.test(month)

  useEffect(() => {
    if (role === null) void loadRole().then(setRole)
  }, [role])
  useEffect(() => {
    const prev = document.title
    document.title = USAGE_TITLE
    return () => {
      document.title = prev
    }
  }, [])

  const load = useCallback(async () => {
    if (!validMonth) return
    setLoading(true)
    try {
      setData(await api.tencentUsage(month))
    } catch (e) {
      toast.error(e)
    } finally {
      setLoading(false)
    }
  }, [month, validMonth])
  useEffect(() => {
    void load()
  }, [load])

  // While the month is computed in the background, ask again every few seconds.
  const computing = data?.computing === true && data.report.month === month
  useEffect(() => {
    if (!computing) return
    let cancelled = false
    const timer = window.setTimeout(() => {
      api.tencentUsage(month).then(
        (d) => {
          if (!cancelled) setData(d)
        },
        (e) => {
          if (!cancelled) toast.error(e)
        },
      )
    }, POLL_MS)
    return () => {
      cancelled = true
      window.clearTimeout(timer)
    }
  }, [computing, month, data])

  async function refresh() {
    setRefreshing(true)
    try {
      const r = await api.refreshTencentUsage(month)
      if (!r.started) toast.success('已在重算中，完成后自动刷新')
      setData((d) => (d && d.report.month === month ? { ...d, computing: true } : d))
    } catch (e) {
      toast.error(e)
    } finally {
      setRefreshing(false)
    }
  }

  const report = data && data.report.month === month ? data.report : null
  const groups = report ? (groupBy === 'platform' ? report.by_platform : report.by_vendor) : []
  const platformLabels = useMemo(
    () => Object.fromEntries((report?.by_platform ?? []).map((g) => [g.key, g.label])),
    [report],
  )

  function exportCSV() {
    if (!report) return
    const fx = report.fx_rate
    downloadCSV(
      `${USAGE_TITLE}_${report.month}.csv`,
      ['日期', '来源平台', '模型厂商', '模型', '原始费用 USD', '原始费用 RMB'],
      report.rows.map((r) => [
        r.day,
        platformLabels[r.platform] ?? r.platform,
        r.vendor,
        r.model,
        fx > 0 ? (r.cost / fx).toFixed(4) : '',
        r.cost.toFixed(4),
      ]),
    )
  }

  return (
    <Layout title={USAGE_TITLE} subtitle="账号 1、账号 2、CCMax 每日原始费用（折扣前，北京时间按天）">
      <Card className="mb-4 flex flex-wrap items-end gap-3 p-4">
        <label className="space-y-1.5">
          <span className="text-xs font-medium text-muted-foreground">月份</span>
          <Input aria-label="月份" type="month" className="w-40" value={month} onChange={(e) => setMonth(e.target.value)} />
        </label>
        <label className="space-y-1.5">
          <span className="text-xs font-medium text-muted-foreground">分组</span>
          <Select aria-label="分组" className="block" value={groupBy} onChange={(e) => setGroupBy(e.target.value as GroupBy)}>
            <option value="platform">按平台</option>
            <option value="vendor">按厂商</option>
          </Select>
        </label>
        <Button variant="outline" disabled={loading} onClick={() => void load()}>
          {loading ? '加载中…' : '刷新'}
        </Button>
        <div className="ml-auto flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
          {data && (
            <span>
              {data.computed_at > 0 ? `数据截至 ${beijingMinute(data.computed_at)}（每小时自动更新）` : '尚未计算过本月数据'}
            </span>
          )}
          {computing && <Badge tone="warning">正在计算，完成后自动刷新</Badge>}
          {role !== null && role >= ROLE_SUPER_ADMIN && (
            <Button variant="outline" disabled={refreshing || computing || !validMonth} onClick={() => void refresh()}>
              {computing ? '重算中…' : '立即重算'}
            </Button>
          )}
          <Button variant="outline" disabled={!report || report.rows.length === 0} onClick={exportCSV}>
            <Download className="size-3.5" /> 导出 CSV
          </Button>
        </div>
      </Card>

      {data && (data.warnings.length > 0 || data.cache_error) && (
        <Card className="mb-4 space-y-1 border-warning/40 p-3 text-xs text-warning">
          {data.cache_error && <div>最近一次计算失败：{data.cache_error}</div>}
          {data.warnings.map((w) => (
            <div key={w}>{w}</div>
          ))}
        </Card>
      )}

      {report && (
        <>
          <section aria-label="汇总" className="mb-4 grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
            <SummaryCard title="本月合计" amount={report.total} />
            {report.today && <SummaryCard title="今日" amount={report.today} />}
            {groups.map((g) => (
              <SummaryCard key={g.key} title={g.label} amount={g.total} />
            ))}
          </section>

          <Card className="mb-4 p-4">
            <div className="mb-3 text-sm font-semibold">每日趋势（USD）</div>
            <DailyChart days={report.days} groups={groups} />
          </Card>

          <Card className="overflow-hidden p-0">
            <div className="border-b border-border px-4 py-2.5 text-sm font-semibold">每日明细（点日期展开到模型）</div>
            <DailyTable
              days={report.days}
              groups={groups}
              dailyTotals={report.daily_totals}
              total={report.total}
              rows={report.rows}
              groupKey={(r) => (groupBy === 'platform' ? r.platform : r.vendor)}
              fx={report.fx_rate}
            />
          </Card>
        </>
      )}
    </Layout>
  )
}

function SummaryCard(props: { title: string; amount: TencentUsageAmount }) {
  return (
    <Card className="space-y-1 p-4">
      <div className="text-xs text-muted-foreground">{props.title}</div>
      <div className="text-lg font-semibold tnum">U {fmt(props.amount.usd)}</div>
      <div className="text-xs text-muted-foreground tnum">¥{fmt(props.amount.rmb)}</div>
    </Card>
  )
}

// DailyChart stacks each group's USD per day as a bar.
function DailyChart(props: { days: string[]; groups: TencentUsageGroup[] }) {
  const width = 720
  const height = 200
  const pad = { top: 8, bottom: 22, left: 8, right: 8 }
  const max = Math.max(
    0,
    ...props.days.map((_, i) => props.groups.reduce((sum, g) => sum + (g.daily[i]?.usd ?? 0), 0)),
  )
  const slot = (width - pad.left - pad.right) / Math.max(props.days.length, 1)
  const barW = Math.max(slot * 0.7, 1)
  const scale = (v: number) => (max > 0 ? (v / max) * (height - pad.top - pad.bottom) : 0)
  return (
    <div>
      <svg viewBox={`0 0 ${width} ${height}`} className="h-52 w-full" role="img" aria-label="每日趋势图">
        {props.days.map((day, i) => {
          let y = height - pad.bottom
          const x = pad.left + i * slot + (slot - barW) / 2
          return (
            <g key={day}>
              {props.groups.map((g, gi) => {
                const h = scale(g.daily[i]?.usd ?? 0)
                y -= h
                return h > 0 ? (
                  <rect key={g.key} x={x} y={y} width={barW} height={h} fill={SERIES_COLORS[gi % SERIES_COLORS.length]}>
                    <title>{`${day} ${g.label}: U ${fmt(g.daily[i].usd)} / ¥${fmt(g.daily[i].rmb)}`}</title>
                  </rect>
                ) : null
              })}
              {(i === 0 || (i + 1) % 5 === 0) && (
                <text x={x + barW / 2} y={height - 6} textAnchor="middle" className="fill-muted-foreground text-[10px]">
                  {Number(day.slice(8))}
                </text>
              )}
            </g>
          )
        })}
      </svg>
      <div className="mt-2 flex flex-wrap gap-3 text-xs">
        {props.groups.map((g, gi) => (
          <span key={g.key} className="flex items-center gap-1.5">
            <span className="inline-block size-2.5 rounded-sm" style={{ background: SERIES_COLORS[gi % SERIES_COLORS.length] }} />
            {g.label}
          </span>
        ))}
      </div>
    </div>
  )
}

// DailyTable lists each day's cost per group and in total; a day expands to
// its models per group.
function DailyTable(props: {
  days: string[]
  groups: TencentUsageGroup[]
  dailyTotals: TencentUsageAmount[]
  total: TencentUsageAmount
  rows: TencentUsageRow[]
  groupKey: (r: TencentUsageRow) => string
  fx: number
}) {
  const [open, setOpen] = useState<string | null>(null)
  const headers = ['日期', ...props.groups.map((g) => g.label), '当日合计']
  const amount = (rmb: number): TencentUsageAmount => ({ rmb, usd: props.fx > 0 ? rmb / props.fx : 0 })
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-left text-xs">
        <thead className="bg-muted/50 text-muted-foreground">
          <tr>
            {headers.map((h) => (
              <th key={h} className="whitespace-nowrap px-3 py-2 font-medium">
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {props.days.map((day, i) => {
            const expanded = open === day
            const models = props.rows.filter((r) => r.day === day)
            return (
              <Fragment key={day}>
                <tr className="border-t border-border">
                  <td className="whitespace-nowrap px-3 py-1.5">
                    <button
                      type="button"
                      className="inline-flex items-center gap-1 hover:underline disabled:no-underline"
                      aria-expanded={expanded}
                      disabled={models.length === 0}
                      onClick={() => setOpen(expanded ? null : day)}
                    >
                      {models.length > 0 ? expanded ? <ChevronDown className="size-3" /> : <ChevronRight className="size-3" /> : <span className="w-3" />}
                      {day}
                    </button>
                  </td>
                  {props.groups.map((g) => (
                    <td key={g.key} className="whitespace-nowrap px-3 py-1.5">
                      <Money amount={g.daily[i]} />
                    </td>
                  ))}
                  <td className="whitespace-nowrap px-3 py-1.5 font-medium">
                    <Money amount={props.dailyTotals[i]} />
                  </td>
                </tr>
                {expanded &&
                  props.groups.flatMap((g) =>
                    models
                      .filter((r) => props.groupKey(r) === g.key)
                      .map((r) => (
                        <tr key={`${g.key}|${r.platform}|${r.vendor}|${r.model}`} className="bg-muted/30 text-muted-foreground">
                          <td className="px-3 py-1 pl-8">
                            {g.label} · <span className="font-mono">{r.model}</span>
                            {props.groupKey(r) === r.platform ? ` · ${r.vendor}` : ''}
                          </td>
                          <td colSpan={props.groups.length} />
                          <td className="whitespace-nowrap px-3 py-1">
                            <Money amount={amount(r.cost)} />
                          </td>
                        </tr>
                      )),
                  )}
              </Fragment>
            )
          })}
          <tr className="border-t border-border font-semibold">
            <td className="px-3 py-1.5">本月合计</td>
            {props.groups.map((g) => (
              <td key={g.key} className="whitespace-nowrap px-3 py-1.5">
                <Money amount={g.total} />
              </td>
            ))}
            <td className="whitespace-nowrap px-3 py-1.5">
              <Money amount={props.total} />
            </td>
          </tr>
        </tbody>
      </table>
    </div>
  )
}
