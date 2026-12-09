import { useCallback, useEffect, useState } from 'react'
import { ApiError, errorMessage, request } from '@/lib/api'

interface Snapshot<T> {
  path: string
  data?: T
  errorStatus?: number
  error?: string
  time?: Date
  loading: boolean
}
export function useResource<T>(path: string | null, interval = 0, refreshToken = 0) {
  const [version, setVersion] = useState(0)
  const [snapshot, setSnapshot] = useState<Snapshot<T>>({ path: '', loading: true })
  const refresh = useCallback(() => setVersion((v) => v + 1), [])
  useEffect(() => {
    if (!path) return
    const key = path
    const controller = new AbortController()
    let active = true,
      pending = false
    async function load() {
      if (pending || !active) return
      pending = true
      setSnapshot((prev) => ({
        ...(prev.path === key ? prev : {}),
        path: key,
        loading: true,
        errorStatus: undefined,
        error: undefined,
      }))
      try {
        const data = await request<T>(key, 'GET', undefined, controller.signal)
        if (active) setSnapshot({ path: key, data, time: new Date(), loading: false })
      } catch (error) {
        if (active)
          setSnapshot((prev) => ({
            ...prev,
            path: key,
            loading: false,
            errorStatus: error instanceof ApiError ? error.status : undefined,
            error: errorMessage(error),
          }))
      } finally {
        pending = false
      }
    }
    void load()
    const timer =
      interval &&
      window.setInterval(() => {
        if (!document.hidden) void load()
      }, interval)
    return () => {
      active = false
      controller.abort()
      if (timer) window.clearInterval(timer)
    }
  }, [path, version, interval, refreshToken])
  return {
    ...(snapshot.path === path
      ? snapshot
      : {
          loading: !!path,
          data: undefined,
          errorStatus: undefined,
          error: undefined,
          time: undefined,
        }),
    refresh,
  }
}
