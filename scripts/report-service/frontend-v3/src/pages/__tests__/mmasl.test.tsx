import { render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, describe, expect, it, vi } from 'vitest'
import App from '../../App'
import { visibleNav } from '../../components/Sidebar'
import { resetRoleCache } from '../../auth'
import { ROLE_ADMIN, ROLE_SUPPLIER_GYNH, ROLE_SUPPLIER_MMASL } from '../../api'

vi.mock('../MmaslUpload', () => ({ default: () => <h1>mm-asl 上号页</h1> }))

afterEach(() => {
  vi.unstubAllGlobals()
  resetRoleCache()
})

function mockSession(role: number) {
  vi.stubGlobal(
    'fetch',
    vi.fn(async () => new Response(JSON.stringify({ role }), { status: 200, headers: { 'Content-Type': 'application/json' } })),
  )
}

describe('supplier_mmasl only reaches the mm-asl pages', () => {
  it('sees only the mm-asl group; admins see it too, other suppliers do not', () => {
    expect(visibleNav(ROLE_SUPPLIER_MMASL).map((g) => [g.title, g.items.map((it) => it.to)])).toEqual([
      ['mm-asl', ['/mmasl', '/mmasl-usage']],
    ])
    expect(visibleNav(ROLE_ADMIN).some((g) => g.title === 'mm-asl')).toBe(true)
    expect(visibleNav(ROLE_SUPPLIER_GYNH).some((g) => g.title === 'mm-asl')).toBe(false)
  })

  it.each(['/', '/remote-channels'])('lands on /mmasl from %s', async (path) => {
    mockSession(ROLE_SUPPLIER_MMASL)
    render(
      <MemoryRouter initialEntries={[path]}>
        <App />
      </MemoryRouter>,
    )
    expect(await screen.findByRole('heading', { name: 'mm-asl 上号页' })).toBeTruthy()
  })
})
