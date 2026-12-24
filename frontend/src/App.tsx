import { AuthenticationGate } from './components/AuthenticationGate'
import { usePeriodicRefresh } from './lib/display-preferences'
import { SERVICE_COLORS_EVENT } from '@/lib/service-color'
import {
  BrowserRouter,
  Routes,
  Route,
  NavLink,
  Link,
  Navigate,
  useLocation,
} from 'react-router-dom'
import { useTheme } from 'next-themes'
import { useQuery } from '@tanstack/react-query'
import { Moon, Sun, Search } from 'lucide-react'
import { lazy, Suspense, useEffect, useState } from 'react'
import { TooltipProvider } from '@/components/ui/tooltip'
import { SEARCH_PALETTE_EVENT } from '@/lib/shortcuts'
import NavigationGroups from './components/NavigationGroups'
import BottomBar from './components/BottomBar'
import IssueToast from './components/IssueToast'
import AlertToast from './components/AlertToast'
import StorageFullBanner from './components/StorageFullBanner'
import RouteErrorBoundary from './components/RouteErrorBoundary'
import { Toaster } from 'sonner'
import { NuqsAdapter } from 'nuqs/adapters/react-router/v7'
import { useGlobalShortcuts } from './lib/shortcuts'
import { qk, useLiveInvalidation } from './lib/query'
import { api } from './lib/api'

const TraceList = lazy(() => import('./pages/TraceList'))
const Spans = lazy(() => import('./pages/Spans'))
const TraceDetail = lazy(() => import('./pages/TraceDetail'))
const LogViewer = lazy(() => import('./pages/LogViewer'))
const Sessions = lazy(() => import('./pages/Sessions'))
const ServiceMap = lazy(() => import('./pages/ServiceMap'))
const LintPage = lazy(() => import('./pages/LintPage'))
const DiffPage = lazy(() => import('./pages/DiffPage'))
const Metrics = lazy(() => import('./pages/Metrics'))
const Coverage = lazy(() => import('./pages/Coverage'))
const Settings = lazy(() => import('./pages/Settings'))
const Alerts = lazy(() => import('./pages/Alerts'))
const Notifications = lazy(() => import('./pages/Notifications'))
const DatabaseSchema = lazy(() => import('./pages/DatabaseSchema'))
const OpenAPI = lazy(() => import('./pages/OpenAPI'))
const OpenAPIJSON = lazy(() => import('./pages/OpenAPIJSON'))
const Dashboards = lazy(() => import('./pages/Dashboards'))
const DashboardEditor = lazy(() =>
  import('./pages/Dashboards').then((module) => ({ default: module.DashboardEditor })),
)
const CommandPalette = lazy(() =>
  import('./components/CommandPalette').then((module) => ({ default: module.CommandPalette })),
)

// ── Spaniel logo SVG ──────────────────────────────────────────────────────────

function SpanielLogo({ size = 22 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 28 28" className="block shrink-0">
      <ellipse
        cx="8"
        cy="13"
        rx="6"
        ry="9"
        fill="var(--accent)"
        opacity="0.78"
        transform="rotate(-12 8 13)"
      />
      <ellipse
        cx="20"
        cy="13"
        rx="6"
        ry="9"
        fill="var(--accent)"
        opacity="0.50"
        transform="rotate(12 20 13)"
      />
      <circle
        cx="14"
        cy="14"
        r="5.4"
        fill="var(--background)"
        stroke="var(--foreground)"
        strokeWidth="1.2"
      />
      <circle cx="12.2" cy="13.5" r="0.9" fill="var(--foreground)" />
      <circle cx="15.8" cy="13.5" r="0.9" fill="var(--foreground)" />
      <path
        d="M12.6 16.6 Q14 17.6 15.4 16.6"
        stroke="var(--foreground)"
        strokeWidth="1.1"
        fill="none"
        strokeLinecap="round"
      />
    </svg>
  )
}

function NotFound() {
  return (
    <section
      className="flex flex-1 items-center justify-center px-6 text-center"
      aria-labelledby="not-found-title"
    >
      <div className="flex max-w-sm flex-col items-center">
        <div className="grid h-32 w-32 place-items-center rounded-full border border-border bg-surface shadow-[0_18px_45px_-28px_rgba(30,70,100,.55)]">
          <SpanielLogo size={96} />
        </div>
        <p className="mt-7 font-mono text-xs text-muted-foreground">404</p>
        <h1
          id="not-found-title"
          className="mt-2 font-serif text-3xl font-semibold tracking-[-.04em] text-foreground"
        >
          This trail ends here.
        </h1>
        <p className="mt-3 text-sm leading-relaxed text-muted-foreground">
          The page you requested does not exist, or it has moved somewhere new.
        </p>
        <NavLink
          to="/"
          end
          className="mt-6 rounded-md border border-border bg-surface px-4 py-2 text-sm font-medium text-foreground shadow-sm transition-colors hover:bg-muted focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          Return to traces
        </NavLink>
      </div>
    </section>
  )
}

// ── Nav link pill ─────────────────────────────────────────────────────────────

function NavPill({ to, end, label }: { to: string; end?: boolean; label: string }) {
  return (
    <NavLink to={to} end={end}>
      {({ isActive }) => (
        <span
          className={`inline-block px-2.5 py-[5px] rounded-md font-sans text-xs font-medium cursor-pointer select-none whitespace-nowrap transition-colors border ${
            isActive
              ? 'text-foreground bg-muted border-border'
              : 'text-muted-foreground bg-transparent border-transparent hover:bg-purple-200 hover:text-foreground dark:hover:bg-purple-900'
          }`}
        >
          {label}
        </span>
      )}
    </NavLink>
  )
}

function ThemeToggle() {
  const { resolvedTheme, setTheme } = useTheme()
  const isDark = resolvedTheme === 'dark'

  return (
    <button
      type="button"
      onClick={() => setTheme(isDark ? 'light' : 'dark')}
      title={isDark ? 'Switch to light mode' : 'Switch to dark mode'}
      aria-label={isDark ? 'Switch to light mode' : 'Switch to dark mode'}
      className="inline-flex items-center justify-center w-7 h-7 rounded-md bg-transparent border border-border text-muted-foreground cursor-pointer outline-none transition-colors shrink-0 hover:bg-muted hover:text-foreground"
    >
      {isDark ? <Sun size={14} /> : <Moon size={14} />}
    </button>
  )
}

function fmtBytes(n: number): string {
  if (!n) return '0 B'
  const u = ['B', 'KB', 'MB', 'GB']
  let i = 0,
    v = n
  while (v >= 1024 && i < u.length - 1) {
    v /= 1024
    i++
  }
  return `${v.toFixed(v >= 100 || i === 0 ? 0 : 1)} ${u[i]}`
}

// ── Forwarding status pills ───────────────────────────────────────────────────

function ForwardingPills() {
  const { data: statuses = [] } = useQuery({
    queryKey: qk.forwarders(),
    queryFn: () => api.forwarders.list().then((r) => r.data),
  })

  if (statuses.length === 0) return null

  return (
    <>
      <div className="w-px h-[18px] bg-border shrink-0" />
      <div className="flex gap-1 items-center">
        {statuses.map((s) => {
          const hasError = s.errors > 0
          const hasDropped = (s.dropped_spool ?? 0) > 0
          const pendingBytes = s.pending_bytes ?? 0
          const label = new URL(s.url).host
          const tone = hasDropped
            ? 'text-white bg-warn'
            : hasError
              ? 'text-white bg-destructive'
              : 'text-muted-foreground bg-muted'
          const titleParts = [`→ ${s.url}`, `sent: ${s.sent}`]
          if (hasError) titleParts.push(`errors: ${s.errors} — last: ${s.last_error}`)
          if (pendingBytes > 0) titleParts.push(`queued: ${fmtBytes(pendingBytes)}`)
          if (hasDropped) titleParts.push(`dropped: ${s.dropped_spool}`)
          return (
            <span
              key={s.url}
              title={titleParts.join('  ')}
              className={`inline-flex items-center gap-1 px-[7px] py-[3px] rounded-[5px] font-mono text-[10px] font-medium border border-border whitespace-nowrap cursor-default select-none ${tone}`}
            >
              <span className="opacity-60">→</span>
              {label}
              {pendingBytes > 0 && (
                <span className="opacity-85">{fmtBytes(pendingBytes)} queued</span>
              )}
              {hasDropped ? (
                <span className="opacity-85">⚠</span>
              ) : hasError ? (
                <span className="opacity-85">✗</span>
              ) : (
                <span className="opacity-55">✓</span>
              )}
            </span>
          )
        })}
      </div>
    </>
  )
}

// ── Chrome navbar ─────────────────────────────────────────────────────────────

function Chrome() {
  return (
    <header className="relative z-50 h-[46px] px-4 border-b border-border bg-background flex items-center gap-[14px] shrink-0 overflow-visible scrollbar-thin">
      {/* brand */}
      <div className="flex items-center gap-2 shrink-0">
        <Link to="/traces" className="flex items-center gap-2" aria-label="Spaniel traces">
          <SpanielLogo size={22} />
          <span className="font-sans text-[15px] font-semibold text-foreground tracking-[-0.01em] leading-none">
            spaniel
          </span>
        </Link>
        <span className="font-mono text-[9px] text-muted-foreground tracking-[0.06em]">v0.1</span>
      </div>

      {/* divider */}
      <div className="w-px h-[18px] bg-border shrink-0" />

      {/* nav */}
      <nav className="flex gap-0.5 shrink-0 whitespace-nowrap" aria-label="Primary navigation">
        <NavigationGroups />
        <NavPill to="/services" label="Services" />
        <NavPill to="/sessions" label="Sessions" />
        <NavPill to="/notifications" label="Notifications" />
        <NavPill to="/settings" label="Settings" />
      </nav>

      <div className="flex-1 min-w-4" />

      {/* forwarding status */}
      <ForwardingPills />

      {/* search trigger */}
      <button
        type="button"
        onClick={() => window.dispatchEvent(new CustomEvent(SEARCH_PALETTE_EVENT))}
        title="Search (⌘K)"
        className="flex items-center gap-2 rounded-md border border-border bg-transparent px-2.5 py-1 font-sans text-xs text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
      >
        <Search size={12} />
        <span className="hidden sm:inline">Search</span>
        <kbd className="hidden rounded border border-border px-1 py-px font-mono text-[9px] sm:inline-block">
          ⌘K
        </kbd>
      </button>

      {/* theme toggle */}
      <ThemeToggle />
    </header>
  )
}

// ── App ───────────────────────────────────────────────────────────────────────

function AppShell() {
  const location = useLocation()
  const [, refreshColors] = useState(0)
  useEffect(() => {
    const refresh = () => refreshColors((n) => n + 1)
    window.addEventListener(SERVICE_COLORS_EVENT, refresh)
    window.addEventListener('storage', refresh)
    return () => {
      window.removeEventListener(SERVICE_COLORS_EVENT, refresh)
      window.removeEventListener('storage', refresh)
    }
  }, [])
  useGlobalShortcuts()
  useLiveInvalidation()
  usePeriodicRefresh()
  const [paletteOpen, setPaletteOpen] = useState(false)

  useEffect(() => {
    const open = () => setPaletteOpen(true)
    window.addEventListener(SEARCH_PALETTE_EVENT, open)
    return () => window.removeEventListener(SEARCH_PALETTE_EVENT, open)
  }, [])

  return (
    <div className="flex flex-col h-screen overflow-hidden bg-background">
      <AuthenticationGate />
      <Chrome />
      <StorageFullBanner />
      <main className="flex min-h-0 flex-1 flex-col overflow-hidden">
        <RouteErrorBoundary>
          <Suspense
            key={location.pathname}
            fallback={
              <div role="status" className="p-6">
                Loading…
              </div>
            }
          >
            <Routes>
              <Route path="/" element={<TraceList />} />
              <Route path="/traces" element={<TraceList />} />
              <Route path="/spans" element={<Spans />} />
              <Route path="/traces/:traceId" element={<TraceDetail />} />
              <Route path="/logs" element={<LogViewer />} />
              <Route path="/metrics" element={<Metrics />} />
              <Route path="/dashboards" element={<Dashboards />} />
              <Route path="/dashboards/new" element={<DashboardEditor />} />
              <Route path="/dashboards/:dashboardId" element={<DashboardEditor />} />
              <Route path="/alerts" element={<Alerts />} />
              <Route path="/notifications" element={<Notifications />} />
              <Route path="/docs/database" element={<DatabaseSchema />} />
              <Route path="/openapi-docs" element={<OpenAPI />} />
              <Route path="/docs/openapi-spec" element={<OpenAPIJSON />} />
              <Route path="/coverage" element={<Coverage />} />
              <Route path="/settings" element={<Navigate to="/settings/general" replace />} />
              <Route path="/settings/:section" element={<Settings />} />
              <Route path="/services" element={<ServiceMap />} />
              <Route path="/lint" element={<LintPage />} />
              <Route path="/sessions" element={<Sessions />} />
              <Route path="/diff" element={<DiffPage />} />
              <Route path="*" element={<NotFound />} />
            </Routes>
          </Suspense>
        </RouteErrorBoundary>
      </main>
      <BottomBar />
      <IssueToast />
      <AlertToast />
      <Toaster position="top-right" offset={72} visibleToasts={3} style={{ zIndex: 40 }} />
      {paletteOpen && (
        <Suspense fallback={null}>
          <CommandPalette open onClose={() => setPaletteOpen(false)} />
        </Suspense>
      )}
    </div>
  )
}

export default function App() {
  return (
    <TooltipProvider delay={300}>
      <BrowserRouter>
        <NuqsAdapter>
          <AppShell />
        </NuqsAdapter>
      </BrowserRouter>
    </TooltipProvider>
  )
}
