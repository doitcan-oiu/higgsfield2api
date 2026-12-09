import { useEffect, useState } from 'react'
import { createRoot } from 'react-dom/client'
import {
  lazyRouteComponent,
  createHashHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
  redirect,
  useLocation,
} from '@tanstack/react-router'
import { pages } from '@/business/navigation'
import { SessionActions } from '@/business/sidebar-slots'
import { ErrorBox, Loading } from '@/components/common'
import { AuthenticatedLayout } from '@/components/layout/authenticated-layout'
import { Header } from '@/components/layout/header'
import { Main } from '@/components/layout/main'
import { Search } from '@/components/search'
import { ThemeSwitch } from '@/components/theme-switch'
import { FontProvider } from '@/context/font-provider'
import { ThemeProvider } from '@/context/theme-provider'
import { AuthLayout } from '@/features/auth/auth-layout'
import { SignIn } from '@/features/login'
import { ApiError, errorMessage, request } from '@/lib/api'
import './business/local-font.css'
import './styles/index.css'

function App() {
  const [auth, setAuth] = useState<boolean | null>(null)
  const [error, setError] = useState('')
  const [nonce, setNonce] = useState(0)
  const [expired, setExpired] = useState(false)
  const path = useLocation({ select: (location) => location.pathname })
  useEffect(() => {
    function invalidate() {
      setExpired(true)
      setAuth(false)
    }
    function skipToMain(e: MouseEvent) {
      if (e.target instanceof Element && e.target.closest('a[href="#content"]')) {
        e.preventDefault()
        document.getElementById('content')?.focus()
      }
    }
    window.addEventListener('admin-session-expired', invalidate)
    document.addEventListener('click', skipToMain)
    return () => {
      window.removeEventListener('admin-session-expired', invalidate)
      document.removeEventListener('click', skipToMain)
    }
  }, [])
  useEffect(() => {
    window.scrollTo(0, 0)
  }, [path])
  useEffect(() => {
    const controller = new AbortController()
    setError('')
    request<{ authenticated: boolean }>('/session', 'GET', undefined, controller.signal)
      .then((r) => setAuth(r.authenticated))
      .catch((err) => {
        if (!controller.signal.aborted) {
          if (err instanceof ApiError && err.status === 401) setAuth(false)
          else setError(errorMessage(err))
        }
      })
    return () => controller.abort()
  }, [nonce])
  async function logout() {
    try {
      await request('/session', 'DELETE')
      setAuth(false)
      setExpired(false)
      setError('')
    } catch (err) {
      setError(errorMessage(err))
    }
  }
  if (auth === null)
    return (
      <AuthLayout>
        {error ? <ErrorBox message={error} retry={() => setNonce((n) => n + 1)} /> : <Loading />}
      </AuthLayout>
    )
  if (!auth)
    return (
      <SignIn
        expired={expired}
        onSuccess={() => {
          setAuth(true)
          setExpired(false)
          setError('')
        }}
      />
    )
  return (
    <SessionActions.Provider value={logout}>
      <AuthenticatedLayout>
        <Header>
          <div className="ms-auto flex min-w-0 items-center gap-2">
            <Search placeholder="搜索页面" />
            <ThemeSwitch />
          </div>
        </Header>
        <Main id="content" tabIndex={-1} className="space-y-4">
          {error && <ErrorBox message={error} />}
          <Outlet />
        </Main>
      </AuthenticatedLayout>
    </SessionActions.Provider>
  )
}
const legacy = /^#(overview|accounts|jobs|logs|settings)$/.exec(window.location.hash)
if (legacy) history.replaceState(null, '', '#/' + (legacy[1] === 'overview' ? '' : legacy[1]))
const root = createRootRoute({ component: App })
const views = [
  lazyRouteComponent(() => import('@/features/overview'), 'Overview'),
  lazyRouteComponent(() => import('@/features/accounts'), 'Accounts'),
  lazyRouteComponent(() => import('@/features/jobs'), 'ImageJobs'),
  lazyRouteComponent(() => import('@/features/jobs'), 'VideoJobs'),
  lazyRouteComponent(() => import('@/features/logs'), 'Logs'),
  lazyRouteComponent(() => import('@/features/settings'), 'Settings'),
]
const routes = pages.map((p, i) =>
  createRoute({ getParentRoute: () => root, path: p.url, component: views[i] }),
)
const legacyJobs = createRoute({
  getParentRoute: () => root,
  path: '/jobs',
  beforeLoad: () => {
    throw redirect({ to: '/jobs/videos', replace: true })
  },
})
const router = createRouter({
  routeTree: root.addChildren([...routes, legacyJobs]),
  history: createHashHistory(),
})
createRoot(document.getElementById('root')!).render(
  <ThemeProvider defaultTheme="dark">
    <FontProvider>
      <RouterProvider router={router} />
    </FontProvider>
  </ThemeProvider>,
)
