import type { ReactNode } from 'react'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import TencentCosts from '../TencentCosts'
import type { TencentCostsResponse, TencentProfitAmount } from '../../api'

vi.mock('../../components/Layout', () => ({
  default: (props: { title: string; children: ReactNode }) => (
    <div>
      <h1>{props.title}</h1>
      {props.children}
    </div>
  ),
}))

// gross less the 10.5% loss is the revenue.
const amount = (used: number, cost: number, gross: number): TencentProfitAmount => {
  const revenue = gross * (1 - 0.105)
  return {
    used_usd: used,
    cost_usd: cost,
    gross_revenue_usd: gross,
    loss_usd: gross * 0.105,
    revenue_usd: revenue,
    profit_usd: revenue - cost,
    profit_rate: revenue ? (revenue - cost) / revenue : 0,
  }
}

const costs: TencentCostsResponse = {
  month: '2026-12',
  fx_rate: 7,
  computing: false,
  platforms: { ccmax: 'CCMax', third_party: '账号 1', supplier2: '账号 2' },
  accounts: [
    { platform: 'ccmax', platform_label: 'CCMax', account_id: '2001', account_name: 'cc-a', vendors: 'ConfluxCC', used_usd: 6, unit_price_cny: 1.4, updated_at: 1, missing: false },
    { platform: 'third_party', platform_label: '账号 1', account_id: '1002', account_name: 'zhipu-1', vendors: 'zhipu', used_usd: 20, unit_price_cny: null, updated_at: 0, missing: true },
    { platform: 'supplier2', platform_label: '账号 2', account_id: '5001', account_name: 'zhipu-2', vendors: 'zhipu', used_usd: 5, unit_price_cny: null, updated_at: 0, missing: true },
  ],
  channels: [
    { vendor: 'ConfluxCC', used_usd: 6, current_discount: null, history: [], missing: true, missing_days: ['2026-12-01', '2026-12-02'] },
    { vendor: 'zhipu', used_usd: 25, current_discount: 0.9, history: [{ effective_date: '2026-11-01', discount: 0.9, updated_at: 1 }], missing: false, missing_days: [] },
  ],
  profit: {
    from: '2026-12-01', to: '2026-12-02', fx_rate: 7, loss_rate: 0.105, days: ['2026-12-01', '2026-12-02'], daily: [],
    total: amount(31, 1.2, 20), by_platform: [], by_account: [],
    by_channel: [{ key: 'zhipu', label: 'zhipu', vendor: 'zhipu', missing_cost: true, missing_discount: false, daily: [], ...amount(25, 0, 20) }],
    missing_cost: [], missing_discount: [], warnings: [],
  },
}

function mockApi() {
  const calls: { method: string; url: string; body: any }[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: string, init?: RequestInit) => {
      const method = init?.method ?? 'GET'
      calls.push({ method, url: input, body: init?.body ? JSON.parse(String(init.body)) : undefined })
      if (method === 'GET' && input === '/api/tencent/costs?month=2026-12') return Response.json(costs)
      if (method === 'PUT') return Response.json({ ok: true, updated: 1 })
      return new Response('no mock', { status: 500 })
    }),
  )
  return calls
}

afterEach(() => vi.unstubAllGlobals())

describe('腾讯一站 · 成本与折扣', () => {
  it('flags what is missing, sets costs for the selected accounts at once and adds a dated discount', async () => {
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(new Date('2026-12-02T04:00:00Z'))
    const user = userEvent.setup()
    const calls = mockApi()
    render(<TencentCosts />)
    vi.useRealTimers()

    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('2 个号本月有用量但未设成本')
    expect(alert).toHaveTextContent('1 个渠道有未被折扣覆盖的日期')
    const accounts = screen.getByLabelText('号成本')
    expect(within(accounts).getAllByText('缺成本')).toHaveLength(2)
    const stats = screen.getByLabelText('本月利润')
    expect(within(stats).getByText('U 31.00')).toBeInTheDocument()
    // U first: gross, the 10.5% loss, actual revenue.
    for (const [title, value] of [['毛收入', 'U 20.00'], ['磨损 10.5%', 'U 2.10'], ['实际收入', 'U 17.90']]) {
      expect(within(stats).getByText(title).nextElementSibling).toHaveTextContent(value)
    }
    expect(screen.getByText('缺折扣 2 天（自 2026-12-01）')).toBeInTheDocument()

    // Only the missing ones, all selected, one price.
    await user.click(within(accounts).getByLabelText('只看缺成本'))
    expect(within(accounts).queryByText('cc-a')).not.toBeInTheDocument()
    await user.click(within(accounts).getByLabelText('全选'))
    await user.type(within(accounts).getByLabelText('批量成本单价'), '3.5')
    await user.click(within(accounts).getByRole('button', { name: '设为选中的 2 个号' }))
    await waitFor(() => expect(calls.some((c) => c.method === 'PUT')).toBe(true))
    expect(calls.find((c) => c.method === 'PUT')!.body).toEqual({
      items: [
        { platform: 'third_party', account_id: '1002', account_name: 'zhipu-1', unit_price_cny: 3.5 },
        { platform: 'supplier2', account_id: '5001', account_name: 'zhipu-2', unit_price_cny: 3.5 },
      ],
    })

    const channels = screen.getByLabelText('渠道折扣')
    await user.type(within(channels).getByLabelText('渠道'), 'ConfluxCC')
    await user.type(within(channels).getByLabelText('折扣'), '0.5')
    await user.click(within(channels).getByRole('button', { name: '保存折扣' }))
    await waitFor(() => expect(calls.filter((c) => c.method === 'PUT')).toHaveLength(2))
    expect(calls.filter((c) => c.method === 'PUT')[1]).toEqual({
      method: 'PUT',
      url: '/api/tencent/discounts',
      body: { items: [{ vendor: 'ConfluxCC', effective_date: '2026-12-01', discount: 0.5 }] },
    })

    // The loss rate is entered as a percentage and stored as a fraction.
    const loss = screen.getByLabelText('磨损率')
    expect(loss).toHaveTextContent('当前磨损率 10.5%')
    await user.type(within(loss).getByLabelText('磨损率（%）'), '12')
    await user.click(within(loss).getByRole('button', { name: '修改磨损率' }))
    await waitFor(() => expect(calls.filter((c) => c.method === 'PUT')).toHaveLength(3))
    expect(calls.filter((c) => c.method === 'PUT')[2]).toEqual({ method: 'PUT', url: '/api/tencent/profit/settings', body: { loss_rate: 0.12 } })
  })
})
