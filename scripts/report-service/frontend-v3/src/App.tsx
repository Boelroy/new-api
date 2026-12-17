import { useEffect, useState, type ReactElement } from 'react'
import { Routes, Route, Navigate } from 'react-router-dom'
import Login from './pages/Login'
import RemoteChannels from './pages/RemoteChannels'
import KeyhubUpload from './pages/KeyhubUpload'
import KeyhubKeys from './pages/KeyhubKeys'
import KeyhubUsageOverview from './pages/KeyhubUsageOverview'
import KeyhubUsageLogs from './pages/KeyhubUsageLogs'
import CCMaxAccounts from './pages/CCMaxAccounts'
import CCMaxUsers from './pages/CCMaxUsers'
import CCMaxSettlement from './pages/CCMaxSettlement'
import GynhUpload from './pages/GynhUpload'
import GynhUsage from './pages/GynhUsage'
import MmaslUpload from './pages/MmaslUpload'
import MmaslUsage from './pages/MmaslUsage'
import TencentUsers from './pages/TencentUsers'
import TencentStatement from './pages/TencentStatement'
import TencentPush from './pages/TencentPush'
import TencentUsage from './pages/TencentUsage'
import TencentCosts from './pages/TencentCosts'
import { ROLE_ADMIN, ROLE_REMOTE_STUDIO_OPERATOR, ROLE_CCMAX_MANAGER, ROLE_SUPER_ADMIN, ROLE_SUPPLIER_02, ROLE_SUPPLIER_CCMAX, ROLE_SUPPLIER_GYNH, ROLE_SUPPLIER_MMASL, ROLE_TENCENT_VIEWER } from './api'
import { getCachedRole, loadRole } from './auth'
import { APP_BASE } from './basePath'
import { Toaster, ConfirmHost, PromptHost } from './components/feedback'

// TENCENT_USAGE_PATH is the only page of the tencent_viewer role: it lands
// there and every other route sends it back.
const TENCENT_USAGE_PATH = '/tencent-usage'

// RoleGate guards a page. While the role is being fetched it renders null so we
// don't flash protected content; on denial it renders a small no-access screen
// (v3 currently exposes a single page, so there's no better landing target),
// except for tencent_viewer and supplier_mmasl, which go back to their page.
function RoleGate({ allow, children }: { allow: (role: number) => boolean; children: ReactElement }) {
  const [role, setRole] = useState<number | null>(getCachedRole())
  useEffect(() => {
    if (role !== null) return
    void loadRole().then(setRole)
  }, [role])
  if (role === null) return null
  if (allow(role)) return children
  if (role === ROLE_TENCENT_VIEWER) return <Navigate to={TENCENT_USAGE_PATH} replace />
  if (role === ROLE_SUPPLIER_MMASL) return <Navigate to="/mmasl" replace />
  return <NoAccess />
}

// DefaultLanding picks a home route from the caller's role so a supplier_02
// (KHub) or supplier_ccmax / ccmax_manager (CC Max) user isn't bounced to the remote-channels
// NoAccess screen on login. Admin+ and remote operators keep landing on
// remote-channels.
function DefaultLanding() {
  const [role, setRole] = useState<number | null>(getCachedRole())
  useEffect(() => {
    if (role !== null) return
    void loadRole().then(setRole)
  }, [role])
  if (role === null) return null
  if (role === ROLE_SUPPLIER_02 && role < ROLE_ADMIN) {
    return <Navigate to="/keyhub-upload" replace />
  }
  if (role === ROLE_SUPPLIER_CCMAX || role === ROLE_CCMAX_MANAGER) {
    return <Navigate to="/ccmax" replace />
  }
  if (role === ROLE_SUPPLIER_GYNH) {
    return <Navigate to="/gynh" replace />
  }
  if (role === ROLE_TENCENT_VIEWER) {
    return <Navigate to={TENCENT_USAGE_PATH} replace />
  }
  if (role === ROLE_SUPPLIER_MMASL) {
    return <Navigate to="/mmasl" replace />
  }
  return <Navigate to="/remote-channels" replace />
}

function NoAccess() {
  return (
    <div className="flex min-h-svh flex-col items-center justify-center gap-3 bg-background px-4 text-center text-foreground">
      <div className="display text-lg">无访问权限</div>
      <p className="text-sm text-muted-foreground">当前账号没有权限访问该页面。</p>
      <a href={`${APP_BASE}/login`} className="text-sm text-primary hover:underline">
        重新登录
      </a>
    </div>
  )
}

export default function App() {
  return (
    <>
      <Toaster />
      <ConfirmHost />
      <PromptHost />
      <Routes>
        <Route path="/login" element={<Login />} />
        <Route
          path="/remote-channels"
          element={
            <RoleGate allow={(r) => r >= ROLE_ADMIN || r === ROLE_REMOTE_STUDIO_OPERATOR}>
              <RemoteChannels />
            </RoleGate>
          }
        />
        <Route
          path="/keyhub-upload"
          element={
            <RoleGate allow={(r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_02}>
              <KeyhubUpload />
            </RoleGate>
          }
        />
        <Route
          path="/keyhub-keys"
          element={
            <RoleGate allow={(r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_02}>
              <KeyhubKeys />
            </RoleGate>
          }
        />
        <Route
          path="/keyhub-usage"
          element={
            <RoleGate allow={(r) => r >= ROLE_ADMIN}>
              <KeyhubUsageOverview />
            </RoleGate>
          }
        />
        <Route
          path="/keyhub-logs"
          element={
            <RoleGate allow={(r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_02}>
              <KeyhubUsageLogs />
            </RoleGate>
          }
        />
        <Route
          path="/ccmax"
          element={
            <RoleGate allow={(r) => r >= ROLE_SUPER_ADMIN || r === ROLE_SUPPLIER_CCMAX || r === ROLE_CCMAX_MANAGER}>
              <CCMaxAccounts />
            </RoleGate>
          }
        />
        <Route
          path="/ccmax-settlement"
          element={
            <RoleGate allow={(r) => r >= ROLE_SUPER_ADMIN || r === ROLE_SUPPLIER_CCMAX || r === ROLE_CCMAX_MANAGER}>
              <CCMaxSettlement />
            </RoleGate>
          }
        />
        <Route
          path="/ccmax-users"
          element={
            <RoleGate allow={(r) => r >= ROLE_SUPER_ADMIN}>
              <CCMaxUsers />
            </RoleGate>
          }
        />
        <Route
          path="/gynh"
          element={
            <RoleGate allow={(r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_GYNH}>
              <GynhUpload />
            </RoleGate>
          }
        />
        <Route
          path="/gynh-usage"
          element={
            <RoleGate allow={(r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_GYNH}>
              <GynhUsage />
            </RoleGate>
          }
        />
        <Route
          path="/mmasl"
          element={
            <RoleGate allow={(r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_MMASL}>
              <MmaslUpload />
            </RoleGate>
          }
        />
        <Route
          path="/mmasl-usage"
          element={
            <RoleGate allow={(r) => r >= ROLE_ADMIN || r === ROLE_SUPPLIER_MMASL}>
              <MmaslUsage />
            </RoleGate>
          }
        />
        <Route
          path="/tencent-users"
          element={
            <RoleGate allow={(r) => r >= ROLE_SUPER_ADMIN}>
              <TencentUsers />
            </RoleGate>
          }
        />
        <Route
          path="/tencent-statement"
          element={
            <RoleGate allow={(r) => r >= ROLE_SUPER_ADMIN}>
              <TencentStatement />
            </RoleGate>
          }
        />
        <Route
          path="/tencent-push"
          element={
            <RoleGate allow={(r) => r >= ROLE_SUPER_ADMIN}>
              <TencentPush />
            </RoleGate>
          }
        />
        <Route
          path="/tencent-costs"
          element={
            <RoleGate allow={(r) => r >= ROLE_SUPER_ADMIN}>
              <TencentCosts />
            </RoleGate>
          }
        />
        <Route
          path={TENCENT_USAGE_PATH}
          element={
            <RoleGate allow={(r) => r >= ROLE_SUPER_ADMIN || r === ROLE_TENCENT_VIEWER}>
              <TencentUsage />
            </RoleGate>
          }
        />
        <Route path="/" element={<DefaultLanding />} />
        <Route path="*" element={<DefaultLanding />} />
      </Routes>
    </>
  )
}
