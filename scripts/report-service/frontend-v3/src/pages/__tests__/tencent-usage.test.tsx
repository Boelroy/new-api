import type { ReactNode } from 'react'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import App from '../../App'
import Sidebar, { visibleNav } from '../../components/Sidebar'
import TencentUsage from '../TencentUsage'
import { resetRoleCache } from '../../auth'
import { ROLE_SUPER_ADMIN, ROLE_TENCENT_VIEWER, type TencentUsageResponse } from '../../api'

// Pages render without the app shell (the header needs the theme); the
// sidebar is tested on its own.
vi.mock('../../components/Layout', () => ({
  default: (props: { title: string; children: ReactNode }) => (
    <div>
      <h1>{props.title}</h1>
      {props.children}
    </div>
  ),
}))

const amt = (rmb: number) => ({ rmb, usd: rmb / 7 })

const usage: TencentUsageResponse = {
  report: {
    month: '2026-12',
    days: ['2026-12-01', '2026-12-02'],
    rows: [
      { day: '2026-12-01', platform: 'third_party', vendor: 'zhipu', model: 'glm-5.3', cost: 70 },
      { day: '2026-12-01', platform: 'ccmax', vendor: 'ConfluxCC', model: 'claude-opus-5', cost: 14 },
      { day: '2026-12-02', platform: 'supplier2', vendor: 'zhipu', model: 'glm-5.3', cost: 7 },
    ],
    by_platform: [
      { key: 'ccmax', label: 'CCMax', total: amt(14), daily: [amt(14), amt(0)] },
      { key: 'third_party', label: '账号 1', total: amt(70), daily: [amt(70), amt(0)] },
      { key: 'supplier2', label: '皮皮号池', total: amt(7), daily: [amt(0), amt(7)] },
    ],
    by_vendor: [
      { key: 'ConfluxCC', label: 'ConfluxCC', total: amt(14), daily: [amt(14), amt(0)] },
      { key: 'zhipu', label: 'zhipu', total: amt(77), daily: [amt(70), amt(7)] },
    ],
    daily_totals: [amt(84), amt(7)],
    total: amt(91),
    today: amt(7),
    fx_rate: 7,
  },
  warnings: [],
  computed_at: 1796000000,
  computing: false,
  cache_error: '',
}

// mockSession answers /api/auth/me with the role and the usage report for any
// month; every other request is a failure the test would see.
function mockSession(role: number) {
  const calls: string[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: string, init?: RequestInit) => {
      const key = `${init?.method ?? 'GET'} ${input}`
      calls.push(key)
      if (key === 'GET /api/auth/me') return Response.json({ role })
      if (key.startsWith('GET /api/tencent/usage?month=')) return Response.json(usage)
      if (key.startsWith('POST /api/tencent/usage/refresh')) return Response.json({ month: '2026-12', computing: true, started: true, computed_at: 0 })
      return new Response('forbidden', { status: 403 })
    }),
  )
  return calls
}

beforeEach(() => resetRoleCache())
afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('tencent_viewer only reaches 长河理想用量', () => {
  it('sees one nav item, 长河理想用量, outside 腾讯一站; super admins see it under 腾讯一站 with the rest', () => {
    const viewer = visibleNav(ROLE_TENCENT_VIEWER)
    expect(viewer.map((g) => [g.title, g.items.map((it) => it.to)])).toEqual([['用量', ['/tencent-usage']]])
    const admin = visibleNav(ROLE_SUPER_ADMIN).find((g) => g.title === '腾讯一站')!
    expect(admin.items.map((it) => it.to)).toEqual(['/tencent-usage', '/tencent-users', '/tencent-statement', '/tencent-push', '/tencent-costs'])
  })

  it('renders only the 长河理想用量 link in the sidebar, with no 腾讯 in it', async () => {
    mockSession(ROLE_TENCENT_VIEWER)
    render(
      <MemoryRouter>
        <Sidebar collapsed={false} mobileOpen={false} onClose={() => {}} />
      </MemoryRouter>,
    )
    await screen.findByRole('link', { name: '长河理想用量' })
    expect(screen.getAllByRole('link').map((a) => a.getAttribute('href'))).toEqual(['/tencent-usage'])
    expect(document.body.textContent).not.toContain('腾讯')
  })

  it.each(['/', '/tencent-statement', '/tencent-users', '/remote-channels', '/ccmax', '/no-such-page'])(
    'lands on 长河理想用量 from %s, with no 腾讯 on the page or in the tab title',
    async (path) => {
      const calls = mockSession(ROLE_TENCENT_VIEWER)
      render(
        <MemoryRouter initialEntries={[path]}>
          <App />
        </MemoryRouter>,
      )
      expect(await screen.findByRole('heading', { name: '长河理想用量' })).toBeInTheDocument()
      await screen.findByLabelText('汇总')
      expect(document.body.textContent).not.toContain('腾讯')
      expect(document.title).toBe('长河理想用量')
      expect(screen.queryByText('无访问权限')).not.toBeInTheDocument()
      // Only the session and the report are asked for; no refresh button.
      await waitFor(() => expect(calls.some((c) => c.startsWith('GET /api/tencent/usage'))).toBe(true))
      expect(calls.every((c) => c === 'GET /api/auth/me' || c.startsWith('GET /api/tencent/usage?month='))).toBe(true)
      expect(screen.queryByRole('button', { name: '立即重算' })).not.toBeInTheDocument()
    },
  )

  it('lets super admins open it and recompute a month', async () => {
    const user = userEvent.setup()
    const calls = mockSession(ROLE_SUPER_ADMIN)
    render(
      <MemoryRouter initialEntries={['/tencent-usage']}>
        <App />
      </MemoryRouter>,
    )
    await user.click(await screen.findByRole('button', { name: '立即重算' }))
    await waitFor(() => expect(calls.some((c) => c.startsWith('POST /api/tencent/usage/refresh?month='))).toBe(true))
  })
})

describe('长河理想用量 page', () => {
  it('shows U before ¥, switches grouping, expands a day to its models and exports CSV', async () => {
    const user = userEvent.setup()
    mockSession(ROLE_TENCENT_VIEWER)
    const created: Blob[] = []
    vi.stubGlobal('URL', { ...URL, createObjectURL: (b: Blob) => (created.push(b), 'blob:x'), revokeObjectURL: () => {} })
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
    render(<TencentUsage />)

    const summary = await screen.findByLabelText('汇总')
    const card = (title: string) => within(summary).getByText(title).parentElement!.textContent
    expect(card('本月合计')).toBe('本月合计U 13.00¥91.00')
    expect(card('今日')).toBe('今日U 1.00¥7.00')
    expect(card('皮皮号池')).toBe('皮皮号池U 1.00¥7.00')

    const table = screen.getByRole('table')
    expect(within(table).getAllByRole('columnheader').map((h) => h.textContent)).toEqual(['日期', 'CCMax', '账号 1', '皮皮号池', '当日合计'])
    await user.selectOptions(screen.getByLabelText('分组'), 'vendor')
    expect(within(table).getAllByRole('columnheader').map((h) => h.textContent)).toEqual(['日期', 'ConfluxCC', 'zhipu', '当日合计'])
    expect(within(summary).getByText('zhipu').parentElement!.textContent).toBe('zhipuU 11.00¥77.00')

    await user.click(within(table).getByRole('button', { name: '2026-12-01' }))
    expect(within(table).getByText('glm-5.3')).toBeInTheDocument()
    expect(within(table).getByText('claude-opus-5')).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: /导出 CSV/ }))
    expect(created).toHaveLength(1)
    expect(click).toHaveBeenCalledOnce()
    expect((click.mock.contexts[0] as HTMLAnchorElement).download).toBe('长河理想用量_2026-12.csv')
    expect(document.body.textContent).not.toContain('腾讯')
    const csv = await new Promise<string>((resolve) => {
      const reader = new FileReader()
      reader.onload = () => resolve(String(reader.result))
      reader.readAsText(created[0])
    })
    expect(csv.replace(/^\ufeff/, '').split('\n')).toEqual([
      '日期,来源平台,模型厂商,模型,原始费用 USD,原始费用 RMB',
      '2026-12-01,账号 1,zhipu,glm-5.3,10.0000,70.0000',
      '2026-12-01,CCMax,ConfluxCC,claude-opus-5,2.0000,14.0000',
      '2026-12-02,皮皮号池,zhipu,glm-5.3,1.0000,7.0000',
    ])
  })
})
