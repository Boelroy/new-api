import { useCallback, useEffect, useState } from 'react'
import { useSearchParams } from 'react-router-dom'
import Layout from '../components/Layout'
import { Button, Card } from '../components/ui'
import { toast, confirmDialog } from '../components/feedback'
import {
  api,
  type RemoteLane,
  type RemoteLaneTest,
  type RemoteStreamGuardConfig,
  type RemoteStreamGuardEvent,
  type RemoteStreamGuardRun,
  type RemoteStreamGuardStatus,
  type StreamGuardConfig,
  type StreamGuardEvent,
} from '../api'
import { ModelCooldownPanel } from './RemoteModelCooldown'
import { ChannelPriorityPanel, NumField } from './ChannelPriority'

// 调度: the three automatic traffic schedulers as tabs of one page — 429 model
// cooldown, 429 channel-priority tuning, and the stream-failure guard.

function fmtTime(unix: number): string {
  if (!unix) return '—'
  const d = new Date(unix * 1000)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}

const ACTION_LABEL: Record<string, string> = {
  'strip_model+demote': '下模型 + 降优先级',
  strip_model: '下模型',
  demote: '降优先级',
}

const CHANNEL_STATUS: Record<number, { text: string; cls: string }> = {
  1: { text: '启用', cls: 'text-emerald-600' },
  2: { text: '手动禁用', cls: 'text-gray-500' },
  3: { text: '自动禁用', cls: 'text-rose-600' },
}

function LocalStreamGuardPanel() {
  const [events, setEvents] = useState<StreamGuardEvent[]>([])
  const [cfg, setCfg] = useState<StreamGuardConfig | null>(null)
  const [saving, setSaving] = useState(false)
  // Bumped on every save so the inputs remount with the stored (clamped) value.
  const [rev, setRev] = useState(0)
  const [busy, setBusy] = useState<number | null>(null)

  const load = useCallback(async () => {
    try {
      const res = await api.streamGuardEvents()
      setEvents(res.events)
    } catch (e) {
      toast.error(e)
    }
  }, [])

  useEffect(() => {
    api.streamGuardConfig().then(setCfg).catch(e => toast.error(e))
  }, [])

  const save = async (patch: Partial<StreamGuardConfig>) => {
    setSaving(true)
    try {
      setCfg(await api.saveStreamGuardConfig(patch))
      setRev(r => r + 1)
      toast.success('已保存，下一轮检查生效')
    } catch (e) {
      toast.error(e)
    } finally {
      setSaving(false)
    }
  }

  useEffect(() => {
    void load()
    const t = setInterval(load, 30000)
    return () => clearInterval(t)
  }, [load])

  const restore = async (ev: StreamGuardEvent) => {
    const what = ev.action.includes('strip_model') ? `把 ${ev.model} 加回渠道 ${ev.channel_id}，` : `渠道 ${ev.channel_id} `
    if (!(await confirmDialog({ message: `${what}优先级恢复到 ${ev.old_priority}？`, confirmText: '恢复' }))) return
    setBusy(ev.id)
    try {
      const res = await api.streamGuardRestore(ev.id)
      toast.success(`已恢复，当前优先级 ${res.priority}`)
      await load()
    } catch (e) {
      toast.error(e)
    } finally {
      setBusy(null)
    }
  }

  const pending = events.filter(e => !e.restored_at).length

  return (
    <>
      <p className="text-xs text-gray-500 mb-4">
        Key 快没额度时 OpenAI 会先在流里返回 response.failed（下游看到的就是断流），之后才回 429。命中规则的 (渠道, 模型) 会被下掉该模型并降低渠道优先级，把流量提前切到健康的 Key。
      </p>
      <div className="space-y-4">
        <Card className="p-5">
          <div className="flex items-center justify-between mb-3">
            <div className="text-sm font-semibold">规则</div>
            {cfg && (
              <label className="flex items-center gap-2 text-xs">
                <input type="checkbox" checked={cfg.enabled} disabled={saving} onChange={e => void save({ enabled: e.target.checked })} />
                <span className={cfg.enabled ? 'text-green-700 font-medium' : 'text-gray-500'}>{cfg.enabled ? '已开启' : '已关闭'}</span>
              </label>
            )}
          </div>
          {cfg ? (
            <>
              <div className="grid grid-cols-2 sm:grid-cols-3 lg:grid-cols-4 gap-4">
                <NumField key={`t${rev}`} label="检查间隔 (秒)" value={cfg.tick_sec} min={5} max={3600}
                  onSave={n => void save({ tick_sec: n })} />
                <NumField key={`w${rev}`} label="统计窗口 (秒)" value={cfg.window_sec} min={30} max={21600}
                  hint="看最近这么久的流式请求" onSave={n => void save({ window_sec: n })} />
                <NumField key={`s${rev}`} label="最少流数" value={cfg.min_streams} min={1} max={100000}
                  hint="窗口内该渠道该模型至少这么多条流" onSave={n => void save({ min_streams: n })} />
                <NumField key={`f${rev}`} label="最少失败数" value={cfg.min_failed} min={1} max={100000}
                  hint="response.failed 至少这么多条" onSave={n => void save({ min_failed: n })} />
                <NumField key={`r${rev}`} label="失败率阈值 (%)" value={cfg.min_fail_rate_pct} min={1} max={100}
                  onSave={n => void save({ min_fail_rate_pct: n })} />
                <NumField key={`ws${rev}`} label="整体故障占比 (%)" value={cfg.wide_share_pct} min={1} max={100}
                  hint="同一模型这么多比例的渠道同时失败 → 不处理" onSave={n => void save({ wide_share_pct: n })} />
                <NumField key={`wc${rev}`} label="整体故障最少渠道数" value={cfg.wide_min_chans} min={1} max={1000}
                  hint="且至少这么多个渠道" onSave={n => void save({ wide_min_chans: n })} />
                <NumField key={`p${rev}`} label="降到的优先级" value={cfg.demote_priority} min={-100000} max={100000}
                  hint="newapi 优先级越高越先用" onSave={n => void save({ demote_priority: n })} />
                <NumField key={`ct${rev}`} label="冷却 Tier 门槛" value={cfg.cooldown_min_tier} min={0} max={5}
                  hint="Tier ≥ 此值的 Key 只冷却、到期自动恢复；0 = 关闭" onSave={n => void save({ cooldown_min_tier: n })} />
                <NumField key={`cs${rev}`} label="冷却时长 (分钟)" value={Math.round(cfg.cooldown_sec / 60)} min={1} max={10080}
                  hint="不短于统计窗口；24 小时内再犯翻倍" onSave={n => void save({ cooldown_sec: n * 60 })} />
                <NumField key={`cm${rev}`} label="冷却上限 (分钟)" value={Math.round(cfg.cooldown_max_sec / 60)} min={1} max={10080}
                  onSave={n => void save({ cooldown_max_sec: n * 60 })} />
              </div>
              <div className="flex items-center gap-6 mt-4 text-xs">
                <label className="flex items-center gap-2">
                  <input type="checkbox" checked={cfg.strip_model} disabled={saving} onChange={e => void save({ strip_model: e.target.checked })} />
                  <span>命中后下掉该模型（渠道只剩这一个模型时不下）</span>
                </label>
                <label className="flex items-center gap-2">
                  <input type="checkbox" checked={cfg.demote} disabled={saving} onChange={e => void save({ demote: e.target.checked })} />
                  <span>命中后降低渠道优先级</span>
                </label>
              </div>
              <p className="text-[11px] text-gray-400 mt-3">只在 leader 节点执行；改动约 60 秒内同步到 newapi。高 Tier Key 冷却到期自动恢复，其余不会自动恢复，误判时在下方点「恢复」。</p>
            </>
          ) : <div className="text-xs text-gray-400">加载中…</div>}
        </Card>

        <div className="bg-white border border-gray-200 rounded-xl overflow-hidden">
          <div className="px-4 py-2 border-b border-gray-100 text-[11px] font-medium text-gray-700 flex items-center justify-between">
            <span>处理记录（{events.length}，未恢复 {pending}）</span>
            <button className="text-[11px] text-gray-400 hover:text-gray-700" onClick={() => void load()}>刷新</button>
          </div>
          <div className="overflow-x-auto max-h-[70vh] overflow-y-auto">
            <table className="w-full text-xs whitespace-nowrap border-separate border-spacing-0">
              <thead>
                <tr>
                  {['时间', '渠道', '模型', '动作', '失败 / 流', '优先级', '渠道当前', ''].map(h => (
                    <th key={h} className="sticky top-0 z-10 bg-gray-50 px-3 py-2 text-left mono-label border-b border-gray-200">{h}</th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {events.length === 0 && (
                  <tr><td colSpan={8} className="px-3 py-6 text-center text-gray-400">暂无处理记录</td></tr>
                )}
                {events.map(ev => {
                  const st = CHANNEL_STATUS[ev.channel_status] ?? { text: `状态 ${ev.channel_status}`, cls: 'text-gray-400' }
                  return (
                    <tr key={ev.id} className={ev.restored_at ? 'text-gray-400' : 'hover:bg-gray-50'}>
                      <td className="px-3 py-1.5 border-b border-gray-50 tabular-nums">{fmtTime(ev.created_at)}</td>
                      <td className="px-3 py-1.5 border-b border-gray-50">
                        <span className="tabular-nums">{ev.channel_id}</span>
                        <span className="text-gray-500 ml-1.5">{ev.channel_name}</span>
                      </td>
                      <td className="px-3 py-1.5 border-b border-gray-50 font-mono">{ev.model}</td>
                      <td className="px-3 py-1.5 border-b border-gray-50">
                        {ACTION_LABEL[ev.action] ?? ev.action}
                        {ev.cooldown_until > 0 && (
                          <span className="ml-1.5 text-amber-600">冷却至 {fmtTime(ev.cooldown_until)}</span>
                        )}
                      </td>
                      <td className="px-3 py-1.5 border-b border-gray-50 tabular-nums">
                        <span className={ev.restored_at ? '' : 'text-rose-600 font-medium'}>{ev.failed}</span> / {ev.streams}
                        <span className="text-gray-400 ml-1">({Math.round((ev.failed / Math.max(1, ev.streams)) * 100)}%)</span>
                      </td>
                      <td className="px-3 py-1.5 border-b border-gray-50 tabular-nums">{ev.old_priority} → {ev.new_priority}</td>
                      <td className="px-3 py-1.5 border-b border-gray-50">
                        <span className={st.cls}>{st.text}</span>
                        <span className="text-gray-400 ml-1.5 tabular-nums">优先级 {ev.channel_priority}</span>
                        {ev.action.includes('strip_model') && (
                          <span className="ml-1.5 text-gray-400">{ev.model_present ? '· 模型在' : '· 模型已下'}</span>
                        )}
                      </td>
                      <td className="px-3 py-1.5 border-b border-gray-50 text-right">
                        {ev.restored_at ? (
                          <span className="text-[11px]">已恢复 {fmtTime(ev.restored_at)}</span>
                        ) : (
                          <button
                            onClick={() => void restore(ev)}
                            disabled={busy === ev.id}
                            className="rounded-md border border-gray-300 bg-white px-2 py-0.5 text-[11px] text-gray-700 hover:bg-gray-50 disabled:opacity-50"
                          >
                            {busy === ev.id ? '恢复中…' : '恢复'}
                          </button>
                        )}
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        </div>
      </div>
    </>
  )
}

// The last tick's outcome for one profile, as one short line.
function remoteRunText(r: RemoteStreamGuardRun): string {
  if (r.skipped) return `跳过：${r.skipped}`
  if (r.error) return `失败：${r.error}`
  return `${r.logs} 条日志${r.truncated ? '（已到页数上限）' : ''} · 流 ${r.streams} · 失败 ${r.failed} · 命中 ${r.hits} · 下模型 ${r.stripped}`
}

// Remote stream guard (remote_stream_guard.go): same thresholds as the local
// guard, applied to each guarded profile's /api/log/ through its own proxy;
// a hit only strips the model for a timed cooldown, priority is untouched.
function RemoteStreamGuardPanel() {
  const [cfg, setCfg] = useState<RemoteStreamGuardConfig | null>(null)
  const [status, setStatus] = useState<RemoteStreamGuardStatus | null>(null)
  const [events, setEvents] = useState<RemoteStreamGuardEvent[]>([])
  const [saving, setSaving] = useState(false)
  const [running, setRunning] = useState(false)
  const [rev, setRev] = useState(0)
  const [busy, setBusy] = useState<number | null>(null)

  const load = useCallback(async () => {
    try {
      const [st, ev] = await Promise.all([api.remoteStreamGuardStatus(), api.remoteStreamGuardEvents()])
      setStatus(st)
      setEvents(ev.events)
    } catch (e) {
      toast.error(e)
    }
  }, [])

  useEffect(() => {
    api.remoteStreamGuardConfig()
      .then(c => setCfg({ ...c, profile_ids: c.profile_ids ?? [] }))
      .catch(e => toast.error(e))
    void load()
    const t = setInterval(load, 30000)
    return () => clearInterval(t)
  }, [load])

  const save = async (patch: Partial<RemoteStreamGuardConfig>) => {
    setSaving(true)
    try {
      const c = await api.saveRemoteStreamGuardConfig(patch)
      setCfg({ ...c, profile_ids: c.profile_ids ?? [] })
      setRev(r => r + 1)
      toast.success('已保存，下一轮检查生效')
      void load()
    } catch (e) {
      toast.error(e)
    } finally {
      setSaving(false)
    }
  }

  const runNow = async () => {
    setRunning(true)
    try {
      const res = await api.remoteStreamGuardRunNow()
      const stripped = res.profiles.reduce((n, p) => n + p.stripped, 0)
      const failed = res.profiles.filter(p => p.error).length
      toast.success(`${res.dry_run ? '演练' : '执行'}完成：检查 ${res.profiles.length} 个 Profile，下模型 ${stripped}，出错 ${failed}`)
      await load()
    } catch (e) {
      toast.error(e)
    } finally {
      setRunning(false)
    }
  }

  const restore = async (ev: RemoteStreamGuardEvent) => {
    const msg = ev.dry_run
      ? `关闭这条演练记录（${ev.model} @ 渠道 ${ev.channel_id}）？`
      : `把 ${ev.model} 加回 ${ev.profile_name || `#${ev.profile_id}`} 的渠道 ${ev.channel_id}？`
    if (!(await confirmDialog({ message: msg, confirmText: '恢复' }))) return
    setBusy(ev.id)
    try {
      await api.remoteStreamGuardRestore(ev.id)
      toast.success('已恢复')
      await load()
    } catch (e) {
      toast.error(e)
    } finally {
      setBusy(null)
    }
  }

  const profiles = status?.profiles ?? []
  const pending = events.filter(e => !e.restored_at).length

  return (
    <>
      <p className="text-xs text-gray-500 mb-4">
        对选中的远程 Profile 拉 /api/log/ 消费日志（经该 Profile 配置的代理），按与本地相同的规则判定断流。命中后只把该模型从远程渠道下掉并限时冷却，不改远程优先级；到期自动加回。
      </p>
      <div className="space-y-4">
        <Card className="p-5">
          <div className="flex items-center justify-between mb-3">
            <div className="text-sm font-semibold">规则</div>
            {cfg && (
              <div className="flex items-center gap-4">
                <label className="flex items-center gap-2 text-xs">
                  <input type="checkbox" checked={cfg.dry_run} disabled={saving} onChange={e => void save({ dry_run: e.target.checked })} />
                  <span className={cfg.dry_run ? 'text-amber-700 font-medium' : 'text-gray-500'}>演练模式 (只记录不改渠道)</span>
                </label>
                <label className="flex items-center gap-2 text-xs">
                  <input type="checkbox" checked={cfg.enabled} disabled={saving} onChange={e => void save({ enabled: e.target.checked })} />
                  <span className={cfg.enabled ? 'text-green-700 font-medium' : 'text-gray-500'}>{cfg.enabled ? '已开启' : '已关闭'}</span>
                </label>
                <Button variant="outline" size="sm" onClick={runNow} disabled={running}>
                  {running ? '执行中…' : '立即执行一次'}
                </Button>
              </div>
            )}
          </div>
          {cfg ? (
            <>
              <div className="mb-4">
                <span className="mono-label block mb-1">守护的远程 Profile（不选 = 不处理任何 Profile）</span>
                <div className="flex flex-wrap gap-3">
                  {profiles.length === 0 && <span className="text-[11px] text-gray-400">没有远程 Profile</span>}
                  {profiles.map(p => (
                    <label key={p.profile_id} className="flex items-center gap-1.5 text-xs">
                      <input
                        type="checkbox"
                        checked={cfg.profile_ids.includes(p.profile_id)}
                        disabled={saving}
                        onChange={e => void save({
                          profile_ids: e.target.checked
                            ? [...cfg.profile_ids, p.profile_id]
                            : cfg.profile_ids.filter(id => id !== p.profile_id),
                        })}
                      />
                      <span className="font-mono">{p.name}</span>
                      {p.seller_skipped && <span className="text-[10px] text-gray-400">seller，会跳过</span>}
                    </label>
                  ))}
                </div>
              </div>
              <div className="grid grid-cols-2 sm:grid-cols-3 lg:grid-cols-4 gap-4">
                <NumField key={`t${rev}`} label="检查间隔 (秒)" value={cfg.tick_sec} min={30} max={3600}
                  onSave={n => void save({ tick_sec: n })} />
                <NumField key={`w${rev}`} label="统计窗口 (秒)" value={cfg.window_sec} min={60} max={21600}
                  hint="看最近这么久的流式请求" onSave={n => void save({ window_sec: n })} />
                <NumField key={`s${rev}`} label="最少流数" value={cfg.min_streams} min={1} max={100000}
                  hint="窗口内该渠道该模型至少这么多条流" onSave={n => void save({ min_streams: n })} />
                <NumField key={`f${rev}`} label="最少失败数" value={cfg.min_failed} min={1} max={100000}
                  hint="response.failed 至少这么多条" onSave={n => void save({ min_failed: n })} />
                <NumField key={`r${rev}`} label="失败率阈值 (%)" value={cfg.min_fail_rate_pct} min={1} max={100}
                  onSave={n => void save({ min_fail_rate_pct: n })} />
                <NumField key={`ws${rev}`} label="整体故障占比 (%)" value={cfg.wide_share_pct} min={1} max={100}
                  hint="同一模型这么多比例的渠道同时失败 → 不处理" onSave={n => void save({ wide_share_pct: n })} />
                <NumField key={`wc${rev}`} label="整体故障最少渠道数" value={cfg.wide_min_chans} min={1} max={1000}
                  hint="且至少这么多个渠道" onSave={n => void save({ wide_min_chans: n })} />
                <NumField key={`cs${rev}`} label="冷却时长 (分钟)" value={Math.round(cfg.cooldown_sec / 60)} min={1} max={10080}
                  hint="不短于统计窗口；24 小时内再犯翻倍" onSave={n => void save({ cooldown_sec: n * 60 })} />
                <NumField key={`cm${rev}`} label="冷却上限 (分钟)" value={Math.round(cfg.cooldown_max_sec / 60)} min={1} max={10080}
                  onSave={n => void save({ cooldown_max_sec: n * 60 })} />
                <NumField key={`mk${rev}`} label="保底渠道数" value={cfg.min_keep} min={0} max={100}
                  hint="同分组其他启用渠道少于这么多时不下" onSave={n => void save({ min_keep: n })} />
                <NumField key={`ma${rev}`} label="每轮最多动作" value={cfg.max_actions} min={1} max={500}
                  onSave={n => void save({ max_actions: n })} />
                <NumField key={`mp${rev}`} label="每 Profile 最多页数" value={cfg.max_pages} min={1} max={100}
                  hint="每页 100 条，防止打爆远端" onSave={n => void save({ max_pages: n })} />
              </div>
              <p className="text-[11px] text-gray-400 mt-3">只在 leader 节点执行。渠道只剩这一个模型时不下。冷却到期即使守护已关闭也会自动加回。代理在 Remote NewAPI 的 Profile 里改。</p>
            </>
          ) : <div className="text-xs text-gray-400">加载中…</div>}
        </Card>

        <div className="bg-white border border-gray-200 rounded-xl overflow-hidden">
          <div className="px-4 py-2 border-b border-gray-100 text-[11px] font-medium text-gray-700 flex items-center justify-between">
            <span>Profile 状态（上次检查 {fmtTime(status?.last_tick_at ?? 0)}）</span>
            <button className="text-[11px] text-gray-400 hover:text-gray-700" onClick={() => void load()}>刷新</button>
          </div>
          <div className="overflow-x-auto">
            <table className="w-full text-xs whitespace-nowrap border-separate border-spacing-0">
              <thead>
                <tr>
                  {['Profile', '模式', '通道', '代理', '守护', '上次结果'].map(h => (
                    <th key={h} className="bg-gray-50 px-3 py-2 text-left mono-label border-b border-gray-200">{h}</th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {profiles.length === 0 && (
                  <tr><td colSpan={6} className="px-3 py-6 text-center text-gray-400">没有远程 Profile</td></tr>
                )}
                {profiles.map(p => {
                  const run = p.last_run
                  return (
                    <tr key={p.profile_id} className="hover:bg-gray-50">
                      <td className="px-3 py-1.5 border-b border-gray-50">
                        <span className="font-mono">{p.name}</span>
                        <span className="text-gray-400 ml-1.5">{p.host}</span>
                      </td>
                      <td className="px-3 py-1.5 border-b border-gray-50">
                        {p.seller_skipped ? <span className="text-gray-500">seller（无日志接口，跳过）</span> : p.api_mode || 'admin'}
                      </td>
                      <td className="px-3 py-1.5 border-b border-gray-50">
                        {p.lane === 'sched' ? <span className="text-sky-700">调度通道</span> : <span className="text-gray-500">主通道</span>}
                      </td>
                      <td className="px-3 py-1.5 border-b border-gray-50">
                        {p.proxy_configured ? <span className="text-emerald-600">走代理</span> : <span className="text-gray-500">直连</span>}
                      </td>
                      <td className="px-3 py-1.5 border-b border-gray-50">
                        {p.guarded ? <span className="text-green-700">是</span> : <span className="text-gray-400">否</span>}
                      </td>
                      <td className="px-3 py-1.5 border-b border-gray-50 whitespace-normal">
                        {run ? (
                          <span className={run.error ? 'text-rose-600' : run.skipped ? 'text-gray-500' : ''}>
                            <span className="text-gray-400 tabular-nums mr-1.5">{fmtTime(run.run_at)}</span>
                            {remoteRunText(run)}
                            {run.notes && run.notes.length > 0 && (
                              <span className="block text-[11px] text-gray-400">{run.notes.join('；')}</span>
                            )}
                          </span>
                        ) : <span className="text-gray-400">—</span>}
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        </div>

        <div className="bg-white border border-gray-200 rounded-xl overflow-hidden">
          <div className="px-4 py-2 border-b border-gray-100 text-[11px] font-medium text-gray-700 flex items-center justify-between">
            <span>处理记录（{events.length}，冷却中 {pending}）</span>
            <button className="text-[11px] text-gray-400 hover:text-gray-700" onClick={() => void load()}>刷新</button>
          </div>
          <div className="overflow-x-auto max-h-[70vh] overflow-y-auto">
            <table className="w-full text-xs whitespace-nowrap border-separate border-spacing-0">
              <thead>
                <tr>
                  {['时间', 'Profile', '渠道', '模型', '失败 / 流', '冷却至', '详情', ''].map(h => (
                    <th key={h} className="sticky top-0 z-10 bg-gray-50 px-3 py-2 text-left mono-label border-b border-gray-200">{h}</th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {events.length === 0 && (
                  <tr><td colSpan={8} className="px-3 py-6 text-center text-gray-400">暂无处理记录</td></tr>
                )}
                {events.map(ev => (
                  <tr key={ev.id} className={ev.restored_at ? 'text-gray-400' : 'hover:bg-gray-50'}>
                    <td className="px-3 py-1.5 border-b border-gray-50 tabular-nums">
                      {fmtTime(ev.created_at)}
                      {ev.dry_run && <span className="ml-1 text-[10px] text-amber-700">演练</span>}
                    </td>
                    <td className="px-3 py-1.5 border-b border-gray-50">{ev.profile_name || `#${ev.profile_id}`}</td>
                    <td className="px-3 py-1.5 border-b border-gray-50">
                      <span className="tabular-nums">{ev.channel_id}</span>
                      <span className="text-gray-500 ml-1.5">{ev.channel_name}</span>
                    </td>
                    <td className="px-3 py-1.5 border-b border-gray-50 font-mono">{ev.model}</td>
                    <td className="px-3 py-1.5 border-b border-gray-50 tabular-nums">
                      <span className={ev.restored_at ? '' : 'text-rose-600 font-medium'}>{ev.failed}</span> / {ev.streams}
                      <span className="text-gray-400 ml-1">({Math.round((ev.failed / Math.max(1, ev.streams)) * 100)}%)</span>
                    </td>
                    <td className="px-3 py-1.5 border-b border-gray-50 tabular-nums">
                      <span className={ev.restored_at ? '' : 'text-amber-600'}>{fmtTime(ev.cooldown_until)}</span>
                    </td>
                    <td className="px-3 py-1.5 border-b border-gray-50 text-gray-500 whitespace-normal max-w-md">{ev.detail}</td>
                    <td className="px-3 py-1.5 border-b border-gray-50 text-right">
                      {ev.restored_at ? (
                        <span className="text-[11px]">已恢复 {fmtTime(ev.restored_at)}</span>
                      ) : (
                        <button
                          onClick={() => void restore(ev)}
                          disabled={busy === ev.id}
                          className="rounded-md border border-gray-300 bg-white px-2 py-0.5 text-[11px] text-gray-700 hover:bg-gray-50 disabled:opacity-50"
                        >
                          {busy === ev.id ? '恢复中…' : '恢复'}
                        </button>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </div>
      </div>
    </>
  )
}

// One profile's editable scheduling lane. Token is write-only: the input
// starts empty, and an empty input on save leaves the stored token alone.
function RemoteLaneRow({ lane, onSaved }: { lane: RemoteLane; onSaved: (l: RemoteLane) => void }) {
  const [proxy, setProxy] = useState(lane.sched_proxy)
  const [token, setToken] = useState('')
  const [userID, setUserID] = useState(lane.sched_user_id ? String(lane.sched_user_id) : '')
  const [busy, setBusy] = useState<'' | 'save' | 'test' | 'clear'>('')
  const [result, setResult] = useState<RemoteLaneTest | null>(null)

  const save = async (test: boolean) => {
    const uid = userID.trim() === '' ? 0 : Number(userID)
    if (!Number.isInteger(uid) || uid < 0) {
      toast.error('user id 必须是非负整数')
      return
    }
    setBusy(test ? 'test' : 'save')
    setResult(null)
    try {
      const res = await api.saveRemoteLane({
        profile_id: lane.profile_id,
        sched_proxy: proxy.trim(),
        sched_user_id: uid,
        ...(token.trim() ? { sched_token: token.trim() } : {}),
        test,
      })
      onSaved(res.lane)
      setToken('')
      if (res.test) setResult(res.test)
      else toast.success(`${lane.name} 调度通道已保存`)
    } catch (e) {
      toast.error(e)
    } finally {
      setBusy('')
    }
  }

  const test = async () => {
    setBusy('test')
    setResult(null)
    try {
      setResult(await api.testRemoteLane(lane.profile_id))
    } catch (e) {
      toast.error(e)
    } finally {
      setBusy('')
    }
  }

  const clearToken = async () => {
    if (!(await confirmDialog({ message: `清除 ${lane.name} 的调度 token？之后调度调用用主 token。`, confirmText: '清除' }))) return
    setBusy('clear')
    try {
      const res = await api.saveRemoteLane({ profile_id: lane.profile_id, sched_token: '', sched_user_id: 0 })
      onSaved(res.lane)
      setUserID('')
      toast.success('已清除调度 token')
    } catch (e) {
      toast.error(e)
    } finally {
      setBusy('')
    }
  }

  const dirty = proxy.trim() !== lane.sched_proxy || token.trim() !== '' ||
    (userID.trim() === '' ? 0 : Number(userID)) !== lane.sched_user_id
  const cell = 'px-3 py-2 border-b border-gray-50 align-top'
  const input = 'border border-gray-200 rounded-md px-2 py-1 text-xs bg-gray-50 focus:outline-none focus:border-gray-900'

  return (
    <tr className="hover:bg-gray-50">
      <td className={cell}>
        <div className="font-mono">{lane.name}</div>
        <div className="text-[11px] text-gray-400">{lane.host}{lane.api_mode === 'seller' ? ' · seller' : ''}</div>
      </td>
      <td className={cell}>
        {lane.lane === 'sched'
          ? <span className="text-sky-700 font-medium">调度通道</span>
          : <span className="text-gray-500">主通道</span>}
        <div className="text-[11px] text-gray-400">
          主通道{lane.main_proxy_configured ? '走代理' : '直连'}
        </div>
      </td>
      <td className={cell}>
        <input value={proxy} onChange={e => setProxy(e.target.value)} placeholder="空 = 用主通道代理"
          className={input + ' w-64 font-mono'} />
      </td>
      <td className={cell}>
        <input type="password" autoComplete="new-password" value={token} onChange={e => setToken(e.target.value)}
          placeholder={lane.sched_token_set ? '留空 = 不改' : '空 = 用主 token'} className={input + ' w-48 font-mono'} />
        <div className="text-[11px] text-gray-400 mt-0.5">
          {lane.sched_token_set ? (
            <>
              已设 ····{lane.sched_token_last4}
              <button className="ml-2 underline hover:text-gray-700 disabled:opacity-50" disabled={busy !== ''}
                onClick={() => void clearToken()}>清除</button>
            </>
          ) : '未设'}
        </div>
      </td>
      <td className={cell}>
        <input value={userID} onChange={e => setUserID(e.target.value)} inputMode="numeric" placeholder="token 所属用户"
          className={input + ' w-28 tabular-nums'} />
      </td>
      <td className={cell + ' whitespace-nowrap'}>
        <div className="flex items-center gap-2">
          <Button variant="outline" size="sm" disabled={busy !== '' || !dirty} onClick={() => void save(false)}>
            {busy === 'save' ? '保存中…' : '保存'}
          </Button>
          <Button variant="outline" size="sm" disabled={busy !== ''} onClick={() => void (dirty ? save(true) : test())}
            title={dirty ? '保存并用新通道试调一次' : '用当前通道试调一次'}>
            {busy === 'test' ? '测试中…' : dirty ? '保存并测试' : '测试'}
          </Button>
        </div>
        {result && (
          <div className={`text-[11px] mt-1 max-w-xs whitespace-normal ${result.ok ? 'text-emerald-600' : 'text-rose-600'}`}>
            {result.ok ? '通道可用' : `失败：${result.error ?? '未知错误'}`}
          </div>
        )}
      </td>
    </tr>
  )
}

// 远程调度通道: per remote profile, an optional proxy + access token used only
// by the schedulers (model cooldown, stream guard, error-log sync), so they do
// not share the remote's per-IP rate limit with uploads and operators.
function RemoteLanesPanel() {
  const [lanes, setLanes] = useState<RemoteLane[] | null>(null)
  const [loadError, setLoadError] = useState('')

  const load = useCallback(async () => {
    try {
      setLanes((await api.remoteLanes()).lanes)
      setLoadError('')
    } catch (e) {
      setLoadError(e instanceof Error ? e.message : String(e))
    }
  }, [])

  useEffect(() => { void load() }, [load])

  const onSaved = (l: RemoteLane) => setLanes(prev => prev?.map(x => (x.profile_id === l.profile_id ? l : x)) ?? null)

  return (
    <>
      <p className="text-xs text-gray-500 mb-4">
        给每个远程 Profile 配一条调度专用通道（单独的代理和 access token）。模型冷却、断流守护以及给冷却供数的错误日志同步走这条通道，上号、获取用量等其他调用仍走主通道。没填的项退回主通道；token 必须和它所属的 user id 一起填。调度通道遇到 429 不会改走主通道。仅超级管理员可配置。
      </p>
      <div className="bg-white border border-gray-200 rounded-xl overflow-hidden">
        <div className="px-4 py-2 border-b border-gray-100 text-[11px] font-medium text-gray-700 flex items-center justify-between">
          <span>远程 Profile（{lanes?.length ?? 0}）</span>
          <button className="text-[11px] text-gray-400 hover:text-gray-700" onClick={() => void load()}>刷新</button>
        </div>
        <div className="overflow-x-auto">
          <table className="w-full text-xs whitespace-nowrap border-separate border-spacing-0">
            <thead>
              <tr>
                {['Profile', '当前生效', '调度代理', '调度 Token', 'User ID', ''].map(h => (
                  <th key={h} className="bg-gray-50 px-3 py-2 text-left mono-label border-b border-gray-200">{h}</th>
                ))}
              </tr>
            </thead>
            <tbody>
              {loadError && (
                <tr><td colSpan={6} className="px-3 py-6 text-center text-rose-600">{loadError}</td></tr>
              )}
              {!loadError && lanes === null && (
                <tr><td colSpan={6} className="px-3 py-6 text-center text-gray-400">加载中…</td></tr>
              )}
              {lanes?.length === 0 && (
                <tr><td colSpan={6} className="px-3 py-6 text-center text-gray-400">没有远程 Profile</td></tr>
              )}
              {lanes?.map(l => <RemoteLaneRow key={l.profile_id} lane={l} onSaved={onSaved} />)}
            </tbody>
          </table>
        </div>
      </div>
    </>
  )
}

type StreamScope = 'local' | 'remote'

// 断流处理 tab: the local guard and the remote guard, picked by ?scope=.
function StreamGuardPanel() {
  const [params, setParams] = useSearchParams()
  const scope: StreamScope = params.get('scope') === 'remote' ? 'remote' : 'local'
  return (
    <>
      <div className="inline-flex rounded-lg border border-gray-200 bg-gray-50 p-0.5 mb-4 text-xs">
        {([['local', '本地 new-api'], ['remote', '远程 Profile']] as const).map(([id, label]) => (
          <button
            key={id}
            onClick={() => setParams({ tab: 'stream', scope: id }, { replace: true })}
            className={`px-3 py-1 rounded-md transition-colors ${
              scope === id ? 'bg-white shadow-sm text-gray-900 font-medium' : 'text-gray-500 hover:text-gray-800'
            }`}
          >
            {label}
          </button>
        ))}
      </div>
      {scope === 'local' ? <LocalStreamGuardPanel /> : <RemoteStreamGuardPanel />}
    </>
  )
}

function TierGuardPanel() {
  const [cfg, setCfg] = useState<{ enabled: boolean; max_tier: number } | null>(null)
  const [items, setItems] = useState<Awaited<ReturnType<typeof api.keyTierGuardDisabled>>['items']>([])

  const load = useCallback(async () => {
    try {
      setItems((await api.keyTierGuardDisabled()).items)
    } catch (e) {
      toast.error(e)
    }
  }, [])

  useEffect(() => {
    api.keyTierGuardConfig().then(setCfg).catch(e => toast.error(e))
    void load()
    const t = setInterval(load, 30000)
    return () => clearInterval(t)
  }, [load])

  const save = async (patch: { enabled?: boolean; max_tier?: number }) => {
    try {
      setCfg(await api.saveKeyTierGuardConfig(patch))
      toast.success('已保存，下一轮巡检生效')
    } catch (e) {
      toast.error(e)
    }
  }

  return (
    <>
      <p className="text-xs text-gray-500 mb-4">
        后台每 5 分钟探测 OpenAI Key 的 Tier（见 Key Capacity 的 Tier 列），Tier 不高于设定值的 Key 直接禁用（手动禁用状态，newapi 不会自动启用回来）。
      </p>
      <div className="space-y-4">
        <Card className="p-5">
          <div className="flex items-center justify-between mb-3">
            <div className="text-sm font-semibold">规则</div>
            {cfg && (
              <label className="flex items-center gap-2 text-xs">
                <input type="checkbox" checked={cfg.enabled} onChange={e => void save({ enabled: e.target.checked })} />
                <span className={cfg.enabled ? 'text-green-700 font-medium' : 'text-gray-500'}>{cfg.enabled ? '已开启' : '已关闭'}</span>
              </label>
            )}
          </div>
          {cfg ? (
            <label className="flex items-center gap-2 text-xs">
              <span>禁用 Tier ≤</span>
              <select
                value={cfg.max_tier}
                onChange={e => void save({ max_tier: Number(e.target.value) })}
                className="border border-gray-200 rounded-md px-2 py-1 bg-gray-50"
              >
                {[0, 1, 2, 3, 4].map(t => <option key={t} value={t}>{t === 0 ? 'Free' : `T${t}`}</option>)}
              </select>
              <span className="text-gray-400">的 OpenAI Key</span>
            </label>
          ) : <div className="text-xs text-gray-400">加载中…</div>}
        </Card>

        <div className="bg-white border border-gray-200 rounded-xl overflow-hidden">
          <div className="px-4 py-2 border-b border-gray-100 text-[11px] font-medium text-gray-700 flex items-center justify-between">
            <span>已禁用（{items.length}）</span>
            <button className="text-[11px] text-gray-400 hover:text-gray-700" onClick={() => void load()}>刷新</button>
          </div>
          <div className="overflow-x-auto max-h-[70vh] overflow-y-auto">
            <table className="w-full text-xs whitespace-nowrap border-separate border-spacing-0">
              <thead>
                <tr>
                  {['禁用时间', '渠道', 'Tier', 'gpt-4o-mini 限额', '渠道当前'].map(h => (
                    <th key={h} className="sticky top-0 z-10 bg-gray-50 px-3 py-2 text-left mono-label border-b border-gray-200">{h}</th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {items.length === 0 && <tr><td colSpan={5} className="px-3 py-6 text-center text-gray-400">暂无</td></tr>}
                {items.map(it => {
                  const st = CHANNEL_STATUS[it.channel_status] ?? { text: `状态 ${it.channel_status}`, cls: 'text-gray-400' }
                  return (
                    <tr key={it.channel_id} className="hover:bg-gray-50">
                      <td className="px-3 py-1.5 border-b border-gray-50 tabular-nums">{fmtTime(it.disabled_at)}</td>
                      <td className="px-3 py-1.5 border-b border-gray-50">
                        <span className="tabular-nums">{it.channel_id}</span>
                        <span className="text-gray-500 ml-1.5">{it.channel_name}</span>
                      </td>
                      <td className="px-3 py-1.5 border-b border-gray-50 font-semibold">{it.tier === 0 ? 'Free' : `T${it.tier}`}</td>
                      <td className="px-3 py-1.5 border-b border-gray-50 tabular-nums">{it.limit_rpm.toLocaleString()} RPM / {it.limit_tpm.toLocaleString()} TPM</td>
                      <td className={`px-3 py-1.5 border-b border-gray-50 ${st.cls}`}>{st.text}</td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        </div>
      </div>
    </>
  )
}

type Tab = 'cooldown' | 'priority' | 'stream' | 'tier' | 'lanes'

const TABS: { id: Tab; label: string }[] = [
  { id: 'cooldown', label: '模型限流冷却' },
  { id: 'priority', label: '渠道优先级自调' },
  { id: 'stream', label: '断流处理' },
  { id: 'tier', label: 'Tier 巡检' },
  { id: 'lanes', label: '远程调度通道' },
]

export default function Scheduling() {
  const [params, setParams] = useSearchParams()
  const tab = (TABS.some(t => t.id === params.get('tab')) ? params.get('tab') : 'cooldown') as Tab

  return (
    <Layout title="调度" subtitle="限流冷却、优先级自调、断流处理、Tier 巡检 —— 自动把流量从有问题的 Key 上挪走">
      <div className="flex items-center gap-1 border-b border-gray-200 mb-4">
        {TABS.map(t => (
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
      {tab === 'cooldown' && <ModelCooldownPanel />}
      {tab === 'priority' && <ChannelPriorityPanel />}
      {tab === 'stream' && <StreamGuardPanel />}
      {tab === 'tier' && <TierGuardPanel />}
      {tab === 'lanes' && <RemoteLanesPanel />}
    </Layout>
  )
}
