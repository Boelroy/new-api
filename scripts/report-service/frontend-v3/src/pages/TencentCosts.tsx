import { useCallback, useEffect, useMemo, useState } from 'react'
import { Trash2 } from 'lucide-react'
import Layout from '../components/Layout'
import { Badge, Button, Card, Input, Select } from '../components/ui'
import { confirmDialog, toast } from '../components/feedback'
import { thisBeijingMonth } from '../lib/month'
import { api, type TencentCostAccount, type TencentCostChannel, type TencentCostsResponse, type TencentProfitAmount } from '../api'

// 腾讯一站 · 成本与折扣 — what each account (号) costs and what each channel
// (厂商) is sold at, for the profit report: cost USD = used USD × 成本单价 ÷
// 汇率, revenue USD = used USD × the channel's discount in force that day
// (a discount holds from its date until the next), less the 磨损率 (payment
// terms, exchange, invoicing): actual revenue = gross × (1 − 磨损率), which
// profit is on. Accounts and channels used
// this month without a cost / discount are flagged: they count 0, which would
// overstate the margin. Amounts lead with U.

const fmt = (v: number) => v.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 })
const pct = (v: number) => `${(v * 100).toFixed(1)}%`

// thisBeijingDay is today in UTC+8, as YYYY-MM-DD.
function thisBeijingDay(now = Date.now()): string {
  return new Date(now + 8 * 3600_000).toISOString().slice(0, 10)
}

export default function TencentCosts() {
  const [month, setMonth] = useState(thisBeijingMonth())
  const [data, setData] = useState<TencentCostsResponse | null>(null)
  const [loading, setLoading] = useState(false)
  const validMonth = /^\d{4}-\d{2}$/.test(month)

  const load = useCallback(async () => {
    if (!validMonth) return
    setLoading(true)
    try {
      setData(await api.tencentCosts(month))
    } catch (e) {
      toast.error(e)
    } finally {
      setLoading(false)
    }
  }, [month, validMonth])
  useEffect(() => {
    void load()
  }, [load])

  const missingAccounts = data?.accounts.filter((a) => a.missing).length ?? 0
  const missingChannels = data?.channels.filter((c) => c.missing).length ?? 0

  return (
    <Layout title="腾讯一站 · 成本与折扣" subtitle="每个号的成本单价与每个渠道的下游折扣，用于利润报表">
      <Card className="mb-4 flex flex-wrap items-end gap-3 p-4">
        <label className="space-y-1.5">
          <span className="text-xs font-medium text-muted-foreground">月份</span>
          <Input aria-label="月份" type="month" className="w-40" value={month} onChange={(e) => setMonth(e.target.value)} />
        </label>
        <Button variant="outline" disabled={loading} onClick={() => void load()}>
          {loading ? '加载中…' : '刷新'}
        </Button>
        {data && <span className="text-xs text-muted-foreground">汇率 {data.fx_rate}（系统汇率，原价与成本都按它换成 USD）</span>}
        {data?.computing && <Badge tone="warning">本月用量正在计算，稍后刷新</Badge>}
      </Card>

      {data && (missingAccounts > 0 || missingChannels > 0) && (
        <section role="alert" className="card mb-4 space-y-1 border-destructive/40 p-3 text-xs text-destructive">
          {missingAccounts > 0 && <div>{missingAccounts} 个号本月有用量但未设成本，成本按 0 计，毛利偏高。</div>}
          {missingChannels > 0 && <div>{missingChannels} 个渠道有未被折扣覆盖的日期，收入按 0 计。</div>}
        </section>
      )}
      {data && data.profit.warnings.length > 0 && (
        <Card className="mb-4 space-y-1 border-warning/40 p-3 text-xs text-warning">
          {data.profit.warnings.map((w) => (
            <div key={w}>{w}</div>
          ))}
        </Card>
      )}

      {data && (
        <>
          <section aria-label="本月利润" className="mb-2 grid gap-3 sm:grid-cols-2 lg:grid-cols-7">
            <Stat title="原价用量" value={`U ${fmt(data.profit.total.used_usd)}`} />
            <Stat title="成本" value={`U ${fmt(data.profit.total.cost_usd)}`} />
            <Stat title="毛收入" value={`U ${fmt(data.profit.total.gross_revenue_usd)}`} />
            <Stat title={`磨损 ${pct(data.profit.loss_rate)}`} value={`U ${fmt(data.profit.total.loss_usd)}`} />
            <Stat title="实际收入" value={`U ${fmt(data.profit.total.revenue_usd)}`} />
            <Stat title="利润" value={`U ${fmt(data.profit.total.profit_usd)}`} />
            <Stat title="利润率" value={pct(data.profit.total.profit_rate)} />
          </section>
          <LossRateCard lossRate={data.profit.loss_rate} onSaved={() => void load()} />
          <AccountsCard accounts={data.accounts} platforms={data.platforms} onSaved={() => void load()} />
          <ChannelsCard channels={data.channels} profit={Object.fromEntries(data.profit.by_channel.map((l) => [l.vendor ?? '', l]))} onSaved={() => void load()} />
        </>
      )}
    </Layout>
  )
}

// LossRateCard shows and sets the 磨损率; reports use it at once.
function LossRateCard(props: { lossRate: number; onSaved: () => void }) {
  const [value, setValue] = useState('')
  const [saving, setSaving] = useState(false)

  async function save() {
    const pctValue = Number(value)
    if (value.trim() === '' || !Number.isFinite(pctValue) || pctValue < 0 || pctValue >= 100) {
      toast.error('磨损率须为 0–100 之间的百分数（如 10.5）')
      return
    }
    setSaving(true)
    try {
      await api.setTencentProfitSettings(pctValue / 100)
      toast.success('磨损率已保存')
      setValue('')
      props.onSaved()
    } catch (e) {
      toast.error(e)
    } finally {
      setSaving(false)
    }
  }

  return (
    <section aria-label="磨损率" className="card mb-4 flex flex-wrap items-center gap-3 p-3 text-xs">
      <span className="text-muted-foreground">
        实际收入 = 毛收入（原价 USD × 渠道折扣）− 磨损（毛收入 × 磨损率，账期 / 换汇 / 开票）；利润与利润率按实际收入计算。当前磨损率{' '}
        <b className="text-foreground">{pct(props.lossRate)}</b>
      </span>
      <Input aria-label="磨损率（%）" className="h-7 w-24" placeholder="如 10.5" value={value} onChange={(e) => setValue(e.target.value)} />
      <span className="text-muted-foreground">%</span>
      <Button size="sm" disabled={saving} onClick={() => void save()}>
        修改磨损率
      </Button>
    </section>
  )
}

function Stat(props: { title: string; value: string }) {
  return (
    <Card className="space-y-1 p-4">
      <div className="text-xs text-muted-foreground">{props.title}</div>
      <div className="text-lg font-semibold tnum">{props.value}</div>
    </Card>
  )
}

const accountKey = (a: TencentCostAccount) => `${a.platform}|${a.account_id}`

// AccountsCard edits each account's 成本单价 (RMB per 1 USD of original-price
// usage), one at a time or for the selected accounts at once.
function AccountsCard(props: { accounts: TencentCostAccount[]; platforms: Record<string, string>; onSaved: () => void }) {
  const [platform, setPlatform] = useState('')
  const [onlyMissing, setOnlyMissing] = useState(false)
  const [selected, setSelected] = useState<Set<string>>(new Set())
  const [batch, setBatch] = useState('')
  const [edits, setEdits] = useState<Record<string, string>>({})
  const [saving, setSaving] = useState(false)

  const rows = useMemo(
    () => props.accounts.filter((a) => (!platform || a.platform === platform) && (!onlyMissing || a.missing)),
    [props.accounts, platform, onlyMissing],
  )
  const allSelected = rows.length > 0 && rows.every((a) => selected.has(accountKey(a)))

  async function save(items: { account: TencentCostAccount; price: number | null }[]) {
    setSaving(true)
    try {
      await api.setTencentCosts(
        items.map(({ account, price }) => ({
          platform: account.platform,
          account_id: account.account_id,
          account_name: account.account_name,
          unit_price_cny: price,
        })),
      )
      toast.success(`已保存 ${items.length} 个号的成本`)
      setEdits({})
      setSelected(new Set())
      props.onSaved()
    } catch (e) {
      toast.error(e)
    } finally {
      setSaving(false)
    }
  }

  function parsePrice(raw: string): number | null | undefined {
    if (raw.trim() === '') return null
    const v = Number(raw)
    if (!Number.isFinite(v) || v < 0 || v > 100) {
      toast.error('成本单价须为 0–100 之间的数字（元 / 1 USD 原价）')
      return undefined
    }
    return v
  }

  async function applyBatch() {
    const price = parsePrice(batch)
    if (price === undefined) return
    const chosen = props.accounts.filter((a) => selected.has(accountKey(a)))
    if (chosen.length === 0) return
    if (price === null) {
      const ok = await confirmDialog({ title: '清除成本', message: `清除选中 ${chosen.length} 个号的成本？`, confirmText: '清除' })
      if (!ok) return
    }
    await save(chosen.map((account) => ({ account, price })))
  }

  async function saveRow(account: TencentCostAccount) {
    const price = parsePrice(edits[accountKey(account)] ?? '')
    if (price === undefined) return
    await save([{ account, price }])
  }

  return (
    <section className="card mb-4 overflow-hidden p-0" aria-label="号成本">
      <div className="flex flex-wrap items-end gap-3 border-b border-border px-4 py-2.5">
        <div className="text-sm font-semibold">号成本（元 / 1 USD 原价）</div>
        <Select aria-label="来源" value={platform} onChange={(e) => setPlatform(e.target.value)}>
          <option value="">全部来源</option>
          {Object.entries(props.platforms).map(([k, label]) => (
            <option key={k} value={k}>
              {label}
            </option>
          ))}
        </Select>
        <label className="flex items-center gap-1.5 text-xs">
          <Input type="checkbox" aria-label="只看缺成本" checked={onlyMissing} onChange={(e) => setOnlyMissing(e.target.checked)} />
          只看缺成本
        </label>
        <div className="ml-auto flex items-center gap-2">
          <Input aria-label="批量成本单价" className="w-28" placeholder="如 3.5，空 = 清除" value={batch} onChange={(e) => setBatch(e.target.value)} />
          <Button disabled={saving || selected.size === 0} onClick={() => void applyBatch()}>
            设为选中的 {selected.size} 个号
          </Button>
        </div>
      </div>
      <div className="overflow-x-auto">
        <table className="w-full text-left text-xs">
          <thead className="bg-muted/50 text-muted-foreground">
            <tr>
              <th className="px-3 py-2">
                <input
                  type="checkbox"
                  aria-label="全选"
                  checked={allSelected}
                  onChange={(e) => {
                    const next = new Set(selected)
                    for (const a of rows) {
                      if (e.target.checked) next.add(accountKey(a))
                      else next.delete(accountKey(a))
                    }
                    setSelected(next)
                  }}
                />
              </th>
              {['来源', '号', '渠道', '本月原价用量', '成本单价', ''].map((h) => (
                <th key={h} className="whitespace-nowrap px-3 py-2 font-medium">
                  {h}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {rows.length === 0 ? (
              <tr>
                <td colSpan={7} className="px-3 py-6 text-center text-muted-foreground">
                  没有符合条件的号。
                </td>
              </tr>
            ) : (
              rows.map((a) => {
                const key = accountKey(a)
                const edit = edits[key]
                return (
                  <tr key={key} className={a.missing ? 'border-t border-border bg-destructive/5' : 'border-t border-border'}>
                    <td className="px-3 py-1.5">
                      <input
                        type="checkbox"
                        aria-label={`选择 ${a.account_name || a.account_id}`}
                        checked={selected.has(key)}
                        onChange={(e) => {
                          const next = new Set(selected)
                          if (e.target.checked) next.add(key)
                          else next.delete(key)
                          setSelected(next)
                        }}
                      />
                    </td>
                    <td className="whitespace-nowrap px-3 py-1.5">{a.platform_label}</td>
                    <td className="px-3 py-1.5">
                      {a.account_name || '—'} <span className="font-mono text-muted-foreground">#{a.account_id}</span>
                    </td>
                    <td className="px-3 py-1.5">{a.vendors || '—'}</td>
                    <td className="whitespace-nowrap px-3 py-1.5 tnum">U {fmt(a.used_usd)}</td>
                    <td className="whitespace-nowrap px-3 py-1.5">
                      <div className="flex items-center gap-2">
                        <Input
                          aria-label={`成本单价 ${a.account_id}`}
                          className="h-7 w-24"
                          value={edit ?? (a.unit_price_cny == null ? '' : String(a.unit_price_cny))}
                          placeholder="未设置"
                          onChange={(e) => setEdits({ ...edits, [key]: e.target.value })}
                        />
                        {a.missing && <Badge tone="danger">缺成本</Badge>}
                      </div>
                    </td>
                    <td className="px-3 py-1.5">
                      {edit !== undefined && (
                        <Button size="sm" disabled={saving} onClick={() => void saveRow(a)}>
                          保存
                        </Button>
                      )}
                    </td>
                  </tr>
                )
              })
            )}
          </tbody>
        </table>
      </div>
    </section>
  )
}

// ChannelsCard lists each channel's discounts by effective date and adds or
// removes one.
function ChannelsCard(props: { channels: TencentCostChannel[]; profit: Record<string, TencentProfitAmount>; onSaved: () => void }) {
  const [form, setForm] = useState({ vendor: '', date: thisBeijingDay().slice(0, 8) + '01', discount: '' })
  const [saving, setSaving] = useState(false)

  async function add() {
    const discount = Number(form.discount)
    if (!form.vendor.trim()) return void toast.error('请选择或填写渠道')
    if (!/^\d{4}-\d{2}-\d{2}$/.test(form.date)) return void toast.error('生效日期须为 YYYY-MM-DD')
    if (!Number.isFinite(discount) || discount <= 0 || discount > 5) return void toast.error('折扣须大于 0、不超过 5（如 0.85）')
    setSaving(true)
    try {
      await api.setTencentDiscounts([{ vendor: form.vendor.trim(), effective_date: form.date, discount }])
      toast.success('折扣已保存')
      setForm({ ...form, discount: '' })
      props.onSaved()
    } catch (e) {
      toast.error(e)
    } finally {
      setSaving(false)
    }
  }

  async function remove(vendor: string, date: string) {
    const ok = await confirmDialog({ title: '删除折扣', message: `删除 ${vendor} 自 ${date} 起的折扣？之前的折扣会延续到之后。`, confirmText: '删除' })
    if (!ok) return
    try {
      await api.deleteTencentDiscount(vendor, date)
      props.onSaved()
    } catch (e) {
      toast.error(e)
    }
  }

  return (
    <section className="card overflow-hidden p-0" aria-label="渠道折扣">
      <div className="border-b border-border px-4 py-2.5 text-sm font-semibold">渠道折扣（毛收入 = 原价 USD × 折扣，按生效日期沿用；实际收入再扣磨损）</div>
      <div className="flex flex-wrap items-end gap-3 border-b border-border px-4 py-3">
        <label className="space-y-1.5">
          <span className="block text-xs text-muted-foreground">渠道</span>
          <Input aria-label="渠道" list="tencent-channel-list" className="w-40" value={form.vendor} onChange={(e) => setForm({ ...form, vendor: e.target.value })} />
          <datalist id="tencent-channel-list">
            {props.channels.map((c) => (
              <option key={c.vendor} value={c.vendor} />
            ))}
          </datalist>
        </label>
        <label className="space-y-1.5">
          <span className="block text-xs text-muted-foreground">生效日期</span>
          <Input aria-label="生效日期" type="date" className="w-40" value={form.date} onChange={(e) => setForm({ ...form, date: e.target.value })} />
        </label>
        <label className="space-y-1.5">
          <span className="block text-xs text-muted-foreground">折扣</span>
          <Input aria-label="折扣" className="w-24" placeholder="如 0.85" value={form.discount} onChange={(e) => setForm({ ...form, discount: e.target.value })} />
        </label>
        <Button disabled={saving} onClick={() => void add()}>
          保存折扣
        </Button>
      </div>
      <div className="overflow-x-auto">
        <table className="w-full text-left text-xs">
          <thead className="bg-muted/50 text-muted-foreground">
            <tr>
              {['渠道', '本月原价用量', '毛收入', '磨损', '实际收入', '当前折扣', '折扣历史'].map((h) => (
                <th key={h} className="whitespace-nowrap px-3 py-2 font-medium">
                  {h}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {props.channels.length === 0 ? (
              <tr>
                <td colSpan={7} className="px-3 py-6 text-center text-muted-foreground">
                  本月没有渠道用量。
                </td>
              </tr>
            ) : (
              props.channels.map((c) => (
                <tr key={c.vendor} className={c.missing ? 'border-t border-border bg-destructive/5' : 'border-t border-border'}>
                  <td className="px-3 py-1.5 font-medium">{c.vendor}</td>
                  <td className="whitespace-nowrap px-3 py-1.5 tnum">U {fmt(c.used_usd)}</td>
                  <td className="whitespace-nowrap px-3 py-1.5 tnum">U {fmt(props.profit[c.vendor]?.gross_revenue_usd ?? 0)}</td>
                  <td className="whitespace-nowrap px-3 py-1.5 tnum">U {fmt(props.profit[c.vendor]?.loss_usd ?? 0)}</td>
                  <td className="whitespace-nowrap px-3 py-1.5 tnum">U {fmt(props.profit[c.vendor]?.revenue_usd ?? 0)}</td>
                  <td className="whitespace-nowrap px-3 py-1.5">
                    {c.current_discount == null ? '未设置' : c.current_discount}
                    {c.missing && (
                      <Badge tone="danger" className="ml-2">
                        缺折扣 {c.missing_days.length} 天（自 {c.missing_days[0]}）
                      </Badge>
                    )}
                  </td>
                  <td className="px-3 py-1.5">
                    <div className="flex flex-wrap gap-1.5">
                      {c.history.map((h) => (
                        <span key={h.effective_date} className="inline-flex items-center gap-1 rounded bg-muted px-1.5 py-0.5 tnum">
                          {h.effective_date} 起 {h.discount}
                          <button
                            type="button"
                            aria-label={`删除 ${c.vendor} ${h.effective_date}`}
                            className="text-muted-foreground hover:text-destructive"
                            onClick={() => void remove(c.vendor, h.effective_date)}
                          >
                            <Trash2 className="size-3" />
                          </button>
                        </span>
                      ))}
                    </div>
                  </td>
                </tr>
              ))
            )}
          </tbody>
        </table>
      </div>
    </section>
  )
}
