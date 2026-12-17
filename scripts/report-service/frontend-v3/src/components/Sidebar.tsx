import { useEffect, useState, type ReactNode } from 'react'
import { NavLink } from 'react-router-dom'
import { Radio, Upload, BarChart3, ScrollText, KeyRound, BadgeCheck, Users, CalendarDays, PackagePlus, UserPlus, FileSpreadsheet, Send, ChartLine, Coins, type LucideIcon } from 'lucide-react'
import { ROLE_ADMIN, ROLE_REMOTE_STUDIO_OPERATOR, ROLE_CCMAX_MANAGER, ROLE_SUPER_ADMIN, ROLE_SUPPLIER_02, ROLE_SUPPLIER_CCMAX, ROLE_SUPPLIER_GYNH, ROLE_SUPPLIER_MMASL, ROLE_TENCENT_VIEWER } from '../api'
import { getCachedRole, loadRole } from '../auth'
import { cx } from './ui'

type NavItem = {
  to: string
  label: string
  icon: LucideIcon
  end?: boolean
  allow: (role: number) => boolean
}
type NavGroup = { title: string; items: NavItem[] }

// First migration wave: only the Remote NewAPI page lives in v3. New groups /
// items slot in here as pages are ported over from the v1 frontend.
export const GROUPS: NavGroup[] = [
  {
    title: '渠道',
    items: [
      {
        to: '/remote-channels',
        label: 'NewAPI',
        icon: Radio,
        allow: (r) => r >= ROLE_ADMIN || r === ROLE_REMOTE_STUDIO_OPERATOR,
      },
    ],
  },
  {
    title: 'KHub',
    items: [
      {
        to: '/keyhub-upload',
        label: '上传 Key',
        icon: Upload,
        allow: (r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_02,
      },
      {
        to: '/keyhub-keys',
        label: 'Key 列表',
        icon: KeyRound,
        allow: (r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_02,
      },
      {
        // 用量概览 (overview) can't be filtered per-supplier upstream, so it's
        // admin-only; suppliers use 使用日志 (group-scoped) for their own usage.
        to: '/keyhub-usage',
        label: '用量概览',
        icon: BarChart3,
        allow: (r) => r >= ROLE_ADMIN,
      },
      {
        to: '/keyhub-logs',
        label: '使用日志',
        icon: ScrollText,
        allow: (r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_02,
      },
    ],
  },
  {
    title: 'CC Max',
    items: [
      {
        to: '/ccmax',
        label: 'CC Max 上号',
        icon: BadgeCheck,
        allow: (r) => r >= ROLE_SUPER_ADMIN || r === ROLE_SUPPLIER_CCMAX || r === ROLE_CCMAX_MANAGER,
      },
      {
        to: '/ccmax-settlement',
        label: 'CC Max 结算',
        icon: CalendarDays,
        allow: (r) => r >= ROLE_SUPER_ADMIN || r === ROLE_SUPPLIER_CCMAX || r === ROLE_CCMAX_MANAGER,
      },
      {
        to: '/ccmax-users',
        label: 'CC Max 用户',
        icon: Users,
        allow: (r) => r >= ROLE_SUPER_ADMIN,
      },
    ],
  },
  {
    // tencent_viewer's only page, in a group of its own so nothing it sees
    // says 腾讯; super admins open the same page under 腾讯一站.
    title: '用量',
    items: [{ to: '/tencent-usage', label: '长河理想用量', icon: ChartLine, allow: (r) => r === ROLE_TENCENT_VIEWER }],
  },
  {
    // 腾讯一站: unified accounts, monthly statements and their pushes across
    // 账号 1 / 账号 2 / CC Max. Every /api/tencent/* route is super admin,
    // except the usage report, which tencent_viewer reads too.
    title: '长河理想',
    items: [
      { to: '/tencent-usage', label: '长河理想用量', icon: ChartLine, allow: (r) => r >= ROLE_SUPER_ADMIN },
      { to: '/tencent-users', label: '用户', icon: UserPlus, allow: (r) => r >= ROLE_SUPER_ADMIN },
      { to: '/tencent-statement', label: '月对账', icon: FileSpreadsheet, allow: (r) => r >= ROLE_SUPER_ADMIN },
      { to: '/tencent-push', label: '推送', icon: Send, allow: (r) => r >= ROLE_SUPER_ADMIN },
      { to: '/tencent-costs', label: '成本与折扣', icon: Coins, allow: (r) => r >= ROLE_SUPER_ADMIN },
    ],
  },
  {
    title: '供给台',
    items: [
      {
        to: '/gynh',
        label: '供给台上号',
        icon: PackagePlus,
        allow: (r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_GYNH,
      },
      {
        to: '/gynh-usage',
        label: '供给台用量',
        icon: BarChart3,
        allow: (r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_GYNH,
      },
    ],
  },
  {
    title: 'mm-asl',
    items: [
      {
        to: '/mmasl',
        label: 'mm-asl 上号',
        icon: PackagePlus,
        allow: (r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_MMASL,
      },
      {
        to: '/mmasl-usage',
        label: 'mm-asl 用量',
        icon: BarChart3,
        allow: (r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_MMASL,
      },
    ],
  },
]

// visibleNav is the nav a role sees: the items it may open, in groups that
// keep at least one.
export function visibleNav(role: number): NavGroup[] {
  return GROUPS.map((g) => ({ ...g, items: g.items.filter((it) => it.allow(role)) })).filter((g) => g.items.length > 0)
}

type Props = {
  collapsed: boolean
  mobileOpen: boolean
  onClose: () => void
}

export default function Sidebar(props: Props) {
  const [role, setRole] = useState<number | null>(getCachedRole())
  useEffect(() => {
    if (role !== null) return
    void loadRole().then(setRole)
  }, [role])

  const visibleGroups = role === null ? [] : visibleNav(role)

  // Desktop: floating card that collapses to an icon rail. Mobile: always the
  // full expanded nav inside an off-canvas drawer.
  return (
    <>
      <aside className={cx('hidden shrink-0 p-2 lg:block', props.collapsed ? 'w-[4.25rem]' : 'w-56')}>
        <SidebarSurface>
          <Nav groups={visibleGroups} collapsed={props.collapsed} onNavigate={() => {}} />
        </SidebarSurface>
      </aside>

      {props.mobileOpen && (
        <div className="fixed inset-0 z-40 lg:hidden">
          <div className="absolute inset-0 bg-black/50" onClick={props.onClose} />
          <div className="absolute left-0 top-0 h-full w-64 p-2">
            <SidebarSurface>
              <Nav groups={visibleGroups} collapsed={false} onNavigate={props.onClose} />
            </SidebarSurface>
          </div>
        </div>
      )}
    </>
  )
}

function SidebarSurface({ children }: { children: ReactNode }) {
  return (
    <div className="h-full rounded-lg bg-sidebar text-sidebar-foreground shadow-sm ring-1 ring-sidebar-border">
      {children}
    </div>
  )
}

function Nav({ groups, collapsed, onNavigate }: { groups: NavGroup[]; collapsed: boolean; onNavigate: () => void }) {
  return (
    <nav className="flex h-full flex-col gap-4 overflow-y-auto p-2">
      {groups.map((g) => (
        <div key={g.title} className="px-0.5">
          {!collapsed && (
            <div className="px-2 pb-1 text-[11px] font-medium uppercase tracking-wider text-muted-foreground/70">
              {g.title}
            </div>
          )}
          <ul className="flex flex-col gap-0.5">
            {g.items.map((it) => (
              <li key={it.to}>
                <NavLink
                  to={it.to}
                  end={it.end}
                  onClick={onNavigate}
                  title={collapsed ? it.label : undefined}
                  className={({ isActive }) =>
                    cx(
                      'flex w-full items-center gap-2 rounded-md p-2 text-sm outline-none transition-colors',
                      collapsed && 'justify-center',
                      isActive
                        ? 'bg-sidebar-accent font-medium text-sidebar-accent-foreground'
                        : 'text-sidebar-foreground hover:bg-muted hover:text-foreground',
                    )
                  }
                >
                  <it.icon className="size-4 shrink-0" />
                  {!collapsed && <span className="min-w-0 flex-1 truncate">{it.label}</span>}
                </NavLink>
              </li>
            ))}
          </ul>
        </div>
      ))}
    </nav>
  )
}
