import { useCallback, useEffect, useState } from 'react'
import Layout from '../components/Layout'
import { api, ROLE_ADMIN, ROLE_PROJECT_ADMIN, ROLE_REMOTE_STUDIO_OPERATOR, ROLE_STUDIO_OPERATOR, ROLE_SUPER_ADMIN, ROLE_SUPPLIER_01, ROLE_SUPPLIER_02, ROLE_SUPPLIER_CCMAX, ROLE_CCMAX_MANAGER, ROLE_SUPPLIER_GYNH, ROLE_TENCENT_VIEWER, ROLE_SUPPLIER_MMASL, ROLE_TESTER, ROLE_USER, type AuthMe, type AuthUser } from '../api'
import { confirmDialog, toast } from '../components/feedback'

const ROLE_OPTIONS: { value: number; label: string }[] = [
  { value: ROLE_USER, label: 'User (All Keys only)' },
  { value: ROLE_STUDIO_OPERATOR, label: 'Studio Operator (local batch-create, locked to bound studio)' },
  { value: ROLE_REMOTE_STUDIO_OPERATOR, label: 'Remote Studio Operator (remote batch upload, locked to bound studio)' },
  { value: ROLE_SUPPLIER_01, label: 'Supplier 01 (upload keys to account portal, own usage only)' },
  { value: ROLE_SUPPLIER_02, label: 'Supplier 02 (KHub key upload + usage only)' },
  { value: ROLE_SUPPLIER_CCMAX, label: 'Supplier CC Max (CC Max 上号 + own usage only, v3)' },
  { value: ROLE_CCMAX_MANAGER, label: 'CC Max Manager (view assigned CC Max suppliers\' accounts, v3)' },
  { value: ROLE_SUPPLIER_GYNH, label: 'Supplier GYNH (供给台 key upload + own accounts only, v3)' },
  { value: ROLE_TENCENT_VIEWER, label: '长河理想用量查看 (v3 长河理想用量 page only)' },
  { value: ROLE_SUPPLIER_MMASL, label: 'Supplier mm-asl (mm-asl key upload + own usage only, v3)' },
  { value: ROLE_TESTER, label: 'Tester (Key Tester + Provider Testing only)' },
  { value: ROLE_PROJECT_ADMIN, label: 'Project Admin (Key Capacity + Key Tester only)' },
  { value: ROLE_ADMIN, label: 'Admin (no Profit / Provider Testing)' },
  { value: ROLE_SUPER_ADMIN, label: 'Super Admin (all features)' },
]

function roleLabel(role: number): string {
  return ROLE_OPTIONS.find(o => o.value === role)?.label ?? `Role ${role}`
}

// roleTabLabel drops the parenthesised description, e.g. "Admin".
function roleTabLabel(role: number): string {
  return roleLabel(role).split(' (')[0]
}

// Users tab: every account, or one role.
type RoleTab = 'all' | number

function formatTime(epochSec: number): string {
  if (!epochSec) return '-'
  return new Date(epochSec * 1000).toLocaleString()
}

// generatePassword returns a random 16-character password for new accounts.
// Look-alike characters (0/O, 1/l/I) are left out so it can be read aloud.
function generatePassword(): string {
  const chars = 'ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz23456789'
  const bytes = crypto.getRandomValues(new Uint8Array(16))
  return Array.from(bytes, b => chars[b % chars.length]).join('')
}

// copyText copies to the clipboard. The dev host is plain http, where
// navigator.clipboard is unavailable, so fall back to execCommand.
async function copyText(text: string): Promise<boolean> {
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text)
      return true
    } catch {
      // fall through to the legacy path
    }
  }
  const el = document.createElement('textarea')
  el.value = text
  el.setAttribute('readonly', '')
  el.style.position = 'fixed'
  el.style.opacity = '0'
  document.body.appendChild(el)
  el.select()
  const ok = document.execCommand('copy')
  document.body.removeChild(el)
  return ok
}

// Sentinel selected value that triggers the "create new studio" prompt.
// Not a valid studio name (bracketed sentinel that can never match a tag).
const NEW_STUDIO_SENTINEL = '__new_studio__'

// Prompt for a fresh studio name. Returns the trimmed name, or null when
// the user cancelled / entered something invalid.
function askForNewStudio(existing: string[]): string | null {
  const raw = window.prompt('New studio name (letters / digits / . _ -):')
  if (raw === null) return null
  const name = raw.trim()
  if (!name) return null
  if (!/^[A-Za-z0-9._-]+$/.test(name)) {
    alert('Studio name may only contain letters, digits, dot, underscore, or dash.')
    return null
  }
  if (existing.includes(name)) return name // idempotent — already in list
  return name
}

export default function Users() {
  const [me, setMe] = useState<AuthMe | null>(null)
  const [users, setUsers] = useState<AuthUser[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [busyId, setBusyId] = useState<number | null>(null)
  const [roleTab, setRoleTab] = useState<RoleTab>('all')

  // Super admin gets full CRUD including role/studio edits and PATCH.
  // Admin+ can create/delete/disable/reset users strictly below their tier
  // (anti-escalation enforced server-side, mirrored in the UI).
  const isSuperAdmin = (me?.role ?? 0) >= ROLE_SUPER_ADMIN
  const canManageUsers = (me?.role ?? 0) >= ROLE_ADMIN
  const myRole = me?.role ?? 0

  const [newUsername, setNewUsername] = useState('')
  const [newPassword, setNewPassword] = useState(generatePassword)
  const [newRole, setNewRole] = useState<number>(ROLE_USER)
  const [newStudio, setNewStudio] = useState('')
  const [creating, setCreating] = useState(false)
  // Credentials of the account just created, shown until dismissed so the
  // operator can copy them for the new user.
  const [created, setCreated] = useState<{ username: string; password: string; studio: string } | null>(null)

  const [studios, setStudios] = useState<string[]>([])

  const reload = useCallback(async () => {
    setLoading(true)
    setError(null)
    try {
      const [usersRes, studiosRes] = await Promise.all([
        api.listUsers(),
        api.listStudios().catch(() => ({ studios: [] as string[] })),
      ])
      setUsers(usersRes.users)
      setStudios(studiosRes.studios)
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : 'failed to load users')
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    void (async () => {
      try {
        setMe(await api.getAuthMe())
      } catch {
        setMe(null)
      }
    })()
    void reload()
  }, [reload])

  const handleCreate = async () => {
    setError(null)
    if (!newUsername.trim() || !newPassword) {
      setError('username and password are required')
      return
    }
    setCreating(true)
    try {
      const user = await api.createUser({
        username: newUsername.trim(),
        password: newPassword,
        role: newRole,
        studio: newStudio.trim(),
      })
      setCreated({ username: user.username, password: newPassword, studio: user.studio })
      setNewUsername('')
      setNewPassword(generatePassword())
      setNewRole(ROLE_USER)
      setNewStudio('')
      await reload()
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : 'create failed')
    } finally {
      setCreating(false)
    }
  }

  const handleChangeRole = async (u: AuthUser, role: number) => {
    if (role === u.role) return
    setBusyId(u.id)
    setError(null)
    try {
      await api.updateUser(u.id, { role })
      await reload()
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : 'update failed')
    } finally {
      setBusyId(null)
    }
  }

  const handleChangeStudio = async (u: AuthUser, studio: string) => {
    if (studio === NEW_STUDIO_SENTINEL) {
      const name = askForNewStudio(studios)
      if (!name) return
      // Optimistically add to the local list so subsequent renders show
      // the new studio even before reload() finishes. The backend already
      // accepts arbitrary studio strings; listStudios() returns the union
      // of channel tags + rs_auth_user.studio values so once we save, it
      // will persist across reloads.
      setStudios(prev => Array.from(new Set([...prev, name])).sort())
      setBusyId(u.id)
      setError(null)
      try {
        await api.updateUser(u.id, { studio: name })
        await reload()
      } catch (e: unknown) {
        setError(e instanceof Error ? e.message : 'update failed')
      } finally {
        setBusyId(null)
      }
      return
    }
    if (studio === u.studio) return
    setBusyId(u.id)
    setError(null)
    try {
      await api.updateUser(u.id, { studio })
      await reload()
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : 'update failed')
    } finally {
      setBusyId(null)
    }
  }

  const handleSelectNewStudio = (v: string) => {
    if (v === NEW_STUDIO_SENTINEL) {
      const name = askForNewStudio(studios)
      if (name) {
        setStudios(prev => Array.from(new Set([...prev, name])).sort())
        setNewStudio(name)
      }
      return
    }
    setNewStudio(v)
  }

  const handleResetPassword = async (u: AuthUser) => {
    const next = window.prompt(`Enter new password for ${u.username}:`)
    if (!next) return
    if (next.length < 6) {
      setError('password must be at least 6 characters')
      return
    }
    setBusyId(u.id)
    setError(null)
    try {
      // Admin uses the dedicated endpoint (no role/studio side-effect,
      // enforces anti-escalation server-side). Super admin can still
      // reset any password via the generic PATCH — kept as a fallback
      // when API responses want to be uniform, but the dedicated call
      // works for both tiers so we just always use it.
      await api.resetUserPassword(u.id, next)
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : 'reset failed')
    } finally {
      setBusyId(null)
    }
  }

  const handleToggleStatus = async (u: AuthUser) => {
    const disable = u.status === 1
    const verb = disable ? '禁用' : '重新启用'
    if (!(await confirmDialog({ message: `${verb}用户 "${u.username}"？${disable ? '\n\n他现有的登录 token 会立即失效，需要重新登录（如果重新启用他）。' : ''}`, danger: disable, confirmText: verb }))) return
    setBusyId(u.id)
    setError(null)
    try {
      if (disable) await api.disableUser(u.id)
      else await api.enableUser(u.id)
      await reload()
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : `${verb}失败`)
    } finally {
      setBusyId(null)
    }
  }

  const handleDelete = async (u: AuthUser) => {
    if (!(await confirmDialog({ message: `Delete user "${u.username}"? This cannot be undone.`, danger: true, confirmText: '删除' }))) return
    setBusyId(u.id)
    setError(null)
    try {
      await api.deleteUser(u.id)
      await reload()
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : 'delete failed')
    } finally {
      setBusyId(null)
    }
  }

  // One tab per role that has accounts, highest tier first; a role left
  // empty by an edit keeps its tab while selected.
  const roleCounts = new Map<number, number>()
  for (const u of users) roleCounts.set(u.role, (roleCounts.get(u.role) ?? 0) + 1)
  const tabRoles = [...roleCounts.keys()]
  if (roleTab !== 'all' && !roleCounts.has(roleTab)) tabRoles.push(roleTab)
  tabRoles.sort((a, b) => b - a)
  const visibleUsers = roleTab === 'all' ? users : users.filter(u => u.role === roleTab)

  return (
    <Layout
      title="Users"
      subtitle="Manage report-service login accounts. user → All Keys only; admin → no Profit/Testing; super admin → full access."
    >
      <div className="space-y-6">
        {error && (
          <div className="rounded-md border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700">
            {error}
          </div>
        )}

        {canManageUsers && (
        <section className="rounded-lg border border-gray-200 bg-white p-4">
          <h2 className="text-sm font-medium text-gray-900 mb-3">Create user</h2>
          <div className="grid grid-cols-1 md:grid-cols-5 gap-3">
            <input
              className="rounded-md border border-gray-300 px-3 py-2 text-sm"
              placeholder="Username"
              value={newUsername}
              onChange={e => setNewUsername(e.target.value)}
              autoComplete="off"
            />
            <div className="flex gap-1">
              <input
                className="min-w-0 flex-1 rounded-md border border-gray-300 px-3 py-2 text-sm font-mono"
                placeholder="Password"
                value={newPassword}
                onChange={e => setNewPassword(e.target.value)}
                autoComplete="off"
                spellCheck={false}
              />
              <button
                type="button"
                title="Generate a new password"
                onClick={() => setNewPassword(generatePassword())}
                className="rounded-md border border-gray-300 px-2 text-xs text-gray-600 hover:bg-gray-50"
              >
                ↻
              </button>
            </div>
            <select
              className="rounded-md border border-gray-300 px-3 py-2 text-sm bg-white"
              value={newRole}
              onChange={e => setNewRole(Number(e.target.value))}
            >
              {/* Anti-escalation on create: non-super admins can only mint
                  users strictly below their own tier, mirroring the
                  server-side check. Super admin sees every tier. */}
              {ROLE_OPTIONS.filter(o => isSuperAdmin || o.value < myRole).map(o => (
                <option key={o.value} value={o.value}>{o.label}</option>
              ))}
            </select>
            <select
              className="rounded-md border border-gray-300 bg-white px-3 py-2 text-sm"
              value={newStudio}
              onChange={e => handleSelectNewStudio(e.target.value)}
            >
              <option value="">Studio: (same as username)</option>
              {studios.map(s => <option key={s} value={s}>{s}</option>)}
              <option value={NEW_STUDIO_SENTINEL}>+ Create new studio…</option>
            </select>
            <button
              type="button"
              onClick={handleCreate}
              disabled={creating}
              className="rounded-md bg-brand text-white px-3 py-2 text-sm font-medium hover:bg-brand-700 disabled:opacity-50"
            >
              {creating ? 'Creating…' : 'Create'}
            </button>
          </div>
          <p className="text-xs text-gray-400 mt-2">
            Studio binds a User-role or Studio Operator account to channels
            whose tag matches it. Left empty, a non-admin account gets its
            username as its studio. Admin / super admin ignore studio. Add new
            studios by creating channels with that tag in Key Capacity → Batch
            create. The password is generated; edit it or press ↻ for another.
          </p>
          {created && (
            <div className="mt-3 flex flex-wrap items-center gap-3 rounded-md border border-green-200 bg-green-50 px-3 py-2 text-sm">
              <span className="text-green-800">Created</span>
              <span>
                Username <span className="font-mono">{created.username}</span>
              </span>
              <span>
                Password <span className="font-mono">{created.password}</span>
              </span>
              {created.studio && (
                <span>
                  Studio <span className="font-mono">{created.studio}</span>
                </span>
              )}
              <button
                type="button"
                onClick={async () => {
                  const ok = await copyText(`用户名：${created.username}\n密码：${created.password}`)
                  if (ok) toast.success('已复制用户名和密码')
                  else toast.error('复制失败，请手动复制')
                }}
                className="rounded-md bg-brand px-3 py-1 text-xs font-medium text-white hover:bg-brand-700"
              >
                Copy username &amp; password
              </button>
              <button
                type="button"
                onClick={() => setCreated(null)}
                className="ml-auto text-xs text-gray-500 hover:text-gray-700"
              >
                Dismiss
              </button>
            </div>
          )}
        </section>
        )}

        <section className="rounded-lg border border-gray-200 bg-white">
          <div className="border-b border-gray-100 px-4 py-3 flex items-center justify-between">
            <h2 className="text-sm font-medium text-gray-900">
              {roleTab === 'all' ? 'All users' : roleTabLabel(roleTab)}
            </h2>
            <button
              type="button"
              onClick={reload}
              className="text-xs text-gray-500 hover:text-gray-900"
            >
              Refresh
            </button>
          </div>
          <div className="flex flex-wrap border-b border-gray-200 px-2">
            {(['all', ...tabRoles] as RoleTab[]).map(t => (
              <button
                key={t}
                type="button"
                onClick={() => setRoleTab(t)}
                className={`px-3 py-2 text-sm border-b-2 -mb-px transition-colors ${roleTab === t ? 'border-brand text-brand font-semibold' : 'border-transparent text-gray-500 hover:text-gray-900'}`}
              >
                {t === 'all' ? 'All' : roleTabLabel(t)}
                <span className="ml-1 text-xs text-gray-400">{t === 'all' ? users.length : roleCounts.get(t) ?? 0}</span>
              </button>
            ))}
          </div>
          <div className="overflow-x-auto">
            <table className="min-w-full text-sm">
              <thead className="bg-gray-50 text-gray-600">
                <tr>
                  <th className="px-4 py-2 text-left font-medium">ID</th>
                  <th className="px-4 py-2 text-left font-medium">Username</th>
                  <th className="px-4 py-2 text-left font-medium">Role</th>
                  <th className="px-4 py-2 text-left font-medium">Studio</th>
                  <th className="px-4 py-2 text-left font-medium">Status</th>
                  <th className="px-4 py-2 text-left font-medium">Created</th>
                  <th className="px-4 py-2 text-left font-medium">Updated</th>
                  <th className="px-4 py-2 text-right font-medium">Actions</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-gray-100">
                {loading ? (
                  <tr><td colSpan={8} className="px-4 py-6 text-center text-gray-400">Loading…</td></tr>
                ) : visibleUsers.length === 0 ? (
                  <tr><td colSpan={8} className="px-4 py-6 text-center text-gray-400">No users yet.</td></tr>
                ) : visibleUsers.map(u => {
                  const isSelf = me?.user_id === u.id
                  const disabled = busyId === u.id
                  return (
                    <tr key={u.id} className={disabled ? 'opacity-50' : ''}>
                      <td className="px-4 py-2 text-gray-500">{u.id}</td>
                      <td className="px-4 py-2 font-medium text-gray-900">
                        {u.username}{isSelf && <span className="ml-2 text-xs text-gray-400">(you)</span>}
                      </td>
                      <td className="px-4 py-2">
                        {isSuperAdmin ? (
                          <select
                            className="rounded-md border border-gray-300 bg-white px-2 py-1 text-xs"
                            value={u.role}
                            disabled={disabled}
                            onChange={e => void handleChangeRole(u, Number(e.target.value))}
                            title={roleLabel(u.role)}
                          >
                            {ROLE_OPTIONS.map(o => (
                              <option key={o.value} value={o.value}>{o.label}</option>
                            ))}
                          </select>
                        ) : (
                          <span className="text-xs text-gray-600" title={roleLabel(u.role)}>
                            {roleLabel(u.role)}
                          </span>
                        )}
                      </td>
                      <td className="px-4 py-2">
                        {isSuperAdmin ? (
                          <select
                            className="rounded-md border border-gray-300 bg-white px-2 py-1 text-xs w-full min-w-[8rem]"
                            value={u.studio}
                            disabled={disabled}
                            onChange={e => void handleChangeStudio(u, e.target.value)}
                          >
                            <option value="">(no access)</option>
                            {u.studio && !studios.includes(u.studio) && (
                              <option value={u.studio}>{u.studio}</option>
                            )}
                            {studios.map(s => <option key={s} value={s}>{s}</option>)}
                            <option value={NEW_STUDIO_SENTINEL}>+ Create new studio…</option>
                          </select>
                        ) : (
                          <span className="text-xs text-gray-500">{u.studio || '—'}</span>
                        )}
                      </td>
                      <td className="px-4 py-2">
                        {u.status === 1 ? (
                          <span className="inline-block px-2 py-0.5 rounded-full text-[10px] bg-emerald-100 text-emerald-800">
                            Enabled
                          </span>
                        ) : (
                          <span
                            className="inline-block px-2 py-0.5 rounded-full text-[10px] bg-red-100 text-red-700"
                            title={u.disabled_at ? `since ${formatTime(u.disabled_at)}` : undefined}
                          >
                            Disabled
                          </span>
                        )}
                      </td>
                      <td className="px-4 py-2 text-gray-500">{formatTime(u.created_at)}</td>
                      <td className="px-4 py-2 text-gray-500">{formatTime(u.updated_at)}</td>
                      <td className="px-4 py-2 text-right whitespace-nowrap">
                        {/* Anti-escalation: admin+ can only touch users with a
                            strictly lower role. Super admin bypasses. */}
                        {(isSuperAdmin || myRole > u.role) && (
                          <button
                            type="button"
                            onClick={() => void handleResetPassword(u)}
                            disabled={disabled}
                            className="text-xs text-gray-600 hover:text-gray-900 px-2"
                          >
                            Reset password
                          </button>
                        )}
                        {(isSuperAdmin || myRole > u.role) && !isSelf && (
                          <button
                            type="button"
                            onClick={() => void handleToggleStatus(u)}
                            disabled={disabled}
                            className={`text-xs px-2 ${u.status === 1 ? 'text-amber-600 hover:text-amber-800' : 'text-emerald-600 hover:text-emerald-800'}`}
                          >
                            {u.status === 1 ? 'Disable' : 'Enable'}
                          </button>
                        )}
                        {(isSuperAdmin || myRole > u.role) && (
                          <button
                            type="button"
                            onClick={() => void handleDelete(u)}
                            disabled={disabled || isSelf}
                            className="text-xs text-red-600 hover:text-red-700 disabled:text-gray-300 px-2"
                            title={isSelf ? 'Cannot delete yourself' : undefined}
                          >
                            Delete
                          </button>
                        )}
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        </section>
      </div>
    </Layout>
  )
}
