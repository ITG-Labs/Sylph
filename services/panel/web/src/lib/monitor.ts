import { useId, useMemo, useSyncExternalStore } from "react"
import { useSearchParams } from "react-router"
import { onlineManager, useQuery, type QueryClient, type UseQueryResult } from "@tanstack/react-query"
import { monitorRequest, qs } from "./api"
import { MonitorError } from "./errors"

export type Range = "1h" | "6h" | "24h" | "7d" | "30d"
export const periods: Record<Range, string> = { "1h": "1 ч", "6h": "6 ч", "24h": "24 ч", "7d": "7 дн", "30d": "30 дн" }
const hours: Record<Range, number> = { "1h": 1, "6h": 6, "24h": 24, "7d": 168, "30d": 720 }

export type Signal = { status: string; source: string; observed_at: string | null; reason: string }
export type Page<T> = { items: T[]; next_cursor: string; observed_at: string; stale: boolean }
export type Point = { at: string; min: number | null; avg: number | null; max: number | null }
export type Series = { label: string; points: Point[] }
export type Sample = { metric: string; value: number; device?: string; container?: string }
type Source = { at: string; container?: string; fields: { source: string; device?: string; status: string } }
export type Host = {
  id: string; name: string; location: string; status: string; collector: Signal
  samples: Sample[] | null; stale: boolean; logs_allowed: boolean; observed_at: string | null
  generation: number; bindings: { role: string; cn: string }[] | null; sources: Source[] | null
  seen_at: string | null; inventory_at: string | null; inventory_stale: boolean; container_count: number
  version?: string; os?: string; renewal?: string; expires_at?: string
}
export type Container = {
  id: string; host_id: string; container: string; fields: Record<string, string>; observed_at: string
  stale: boolean; samples?: Sample[] | null; logs_allowed: boolean
}
export type Service = {
  id: string; role: string; cert_cn: string; host_id: string; version: string; observed_at: string | null
  stale: boolean; uptime_sec?: number; cert_not_after: string | null; process: Signal; heartbeat: Signal
  request: Signal; external: Signal; check_id?: string; external_stale?: boolean; availability?: number | null; coverage?: number
}
export type Certificate = {
  id: string; host_id: string; issuer: string; expires_at: string; signal: Signal; stale: boolean
}

export const roles = ["core", "panel", "agent", "bot", "subs", "cron", "monitor", "collector"]

export function canReadLogs(c: Container, host?: Host) {
  return host?.id === c.host_id && host.status === "active" && !host.stale && !host.inventory_stale && host.logs_allowed &&
    host.inventory_at === c.observed_at && !c.stale && c.logs_allowed && c.fields.trusted === "true" && c.fields.logs === "eligible" &&
    roles.includes(c.fields.service) && c.fields.one_shot !== "true" && /^[0-9a-f]{64}$/.test(c.fields.instance)
}

export function reading(samples: Sample[] | null | undefined, metric: string) {
  const values = samples?.filter(s => s.metric === metric).map(s => s.value)
  return values?.length ? Math.max(...values) : undefined
}

export function validId(id?: string | null): id is string {
  return !!id && /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/.test(id)
}

export function observed(at?: string | null) {
  return at ? `${moscow(at, "long")} МСК` : "Нет данных"
}
export type OverviewData = {
  observed_at: string; stale: boolean; core: Signal; registry: Signal; core_observed_at: string | null
  hosts?: number; containers?: number; checks?: number; active_incidents?: number
  storage?: Record<string, { signal: Signal }> | null; history_gap?: string | null
  lost_transitions?: number; probe_history_losses?: number
}
export type Incident = {
  id: string; status: "resolved" | "open" | "working"; source: string; object: string; rule: string
  host_id?: string; check_id?: string; opened_at: string; duration_sec: number; problem: { text: string }
}
export type Check = {
  id: string; name: string; kind: string; signal: Signal; availability: number | null; coverage: number; stale: boolean
  days: { from: string; successful: number; executed: number; covered_sec: number }[]
}

const publicFilters = ["range", "resource", "host_id", "check_id", "status", "service", "level", "from", "to", "sort", "q", "tab"]
type Filters = Record<string, string | null>

export function monitorSearch(search: string, changes: Filters = {}) {
  const params = new URLSearchParams(search)
  for (const [k, v] of Object.entries(changes)) {
    if (v) params.set(k, v)
    else params.delete(k)
  }
  for (const key of [...params.keys()]) if (!publicFilters.includes(key)) params.delete(key)
  return params.size ? `?${params}` : ""
}

export function useMonitorFilters() {
  const [params, setParams] = useSearchParams()
  const candidate = params.get("range") ?? ""
  const range: Range = Object.hasOwn(periods, candidate) ? candidate as Range : "1h"
  const link = (path: string, changes?: Filters) => `/monitor${path ? `/${path}` : ""}${monitorSearch(params.toString(), changes)}`
  const change = (changes: Filters) => setParams(monitorSearch(params.toString(), changes))
  return { range, params, link, change }
}

export function chartWindow(range: Range, end = Date.now()) {
  return { from: new Date(end - hours[range] * 3600000).toISOString(), to: new Date(end).toISOString() }
}

function onVisibility(change: () => void) {
  document.addEventListener("visibilitychange", change)
  return () => document.removeEventListener("visibilitychange", change)
}

export function useVisible() {
  return useSyncExternalStore(onVisibility, () => document.visibilityState === "visible")
}

function onConnection(change: () => void) {
  return onlineManager.subscribe(change)
}

export function useMonitorOnline() {
  return useSyncExternalStore(onConnection, () => onlineManager.isOnline())
}

export function useMonitorConnection() {
  const view = useId()
  const store = useMemo(() => {
    let generation = 0
    return {
      snapshot: () => generation,
      subscribe: (change: () => void) => onlineManager.subscribe(online => {
        if (online) {
          generation++
          change()
        }
      }),
    }
  }, [])
  const generation = useSyncExternalStore(store.subscribe, store.snapshot)
  return `${view}:${generation}`
}

export function currentItems<T>(query: UseQueryResult<Page<T>>, online: boolean) {
  if (!online || query.isPaused || query.isError || query.isPlaceholderData || query.data?.stale) return undefined
  return query.data?.items
}

export function useMonitorQuery<T>(key: readonly unknown[], load: (signal: AbortSignal) => Promise<T>, enabled = true, connection?: string): UseQueryResult<T, Error> {
  const visible = useVisible()
  return useQuery<T>({
    queryKey: connection ? ["monitor", ...key, connection] : ["monitor", ...key],
    queryFn: ({ signal }) => load(signal),
    placeholderData: connection ? (data, previous) => {
      if (key.every((part, i) => previous?.queryKey[i + 1] === part)) return data
    } : undefined,
    enabled: visible && enabled,
    staleTime: 10000,
    refetchInterval: 10000,
    refetchOnReconnect: connection ? false : "always",
    retry: false,
    gcTime: 0,
  })
}

function usePathKey(path: string) {
  return useMemo(() => /^\/?logs[?/]/.test(path) ? `logs:${crypto.randomUUID()}` : path, [path])
}

export function useMonitor<T>(path: string, enabled = true, connection?: string): UseQueryResult<T, Error> {
  const key = usePathKey(path)
  return useMonitorQuery([key], signal => monitorRequest<T>("GET", path, undefined, signal), enabled, connection)
}

async function collect<T>(read: (cursor: string) => Promise<Page<T>>, key: (item: T) => string, maxPages: number) {
  const items = new Map<string, T>()
  const cursors = new Set<string>()
  let stale = false
  let cursor = ""
  let page: Page<T>
  do {
    if (cursors.has(cursor) || cursors.size >= maxPages) throw new MonitorError(502, "bad_reply")
    cursors.add(cursor)
    page = await read(cursor)
    stale ||= page.stale
    for (const item of page.items) items.set(key(item), item)
    cursor = page.next_cursor
  } while (cursor)
  return { ...page, stale, items: [...items.values()] }
}

export function useMonitorList<T extends { id: string }>(path: string, enabled = true, connection?: string) {
  const key = usePathKey(path)
  return useMonitorQuery(["list", key], signal => collect<T>(cursor => {
    signal.throwIfAborted()
    const suffix = cursor ? (path.includes("?") ? "&" : "?") + new URLSearchParams({ cursor }) : ""
    return monitorRequest("GET", path + suffix, undefined, signal)
  }, item => item.id, 100), enabled, connection)
}

export type SeriesFilter = { host_id: string; metric: string; from: string; to: string; container?: string }

export function readSeries(client: QueryClient, filter: SeriesFilter, signal: AbortSignal) {
  return collect<Series>(cursor => {
    signal.throwIfAborted()
    const path = "series" + qs({ ...filter, cursor })
    return client.fetchQuery({
      queryKey: ["monitor", path],
      queryFn: () => monitorRequest<Page<Series>>("GET", path, undefined, signal),
      staleTime: 0, gcTime: 0, retry: false,
    })
  }, series => series.label, 64)
}

const statuses: Record<string, string> = {
  up: "На связи", down: "Недоступен", paused: "Пауза", unsupported: "Не поддерживается", unknown: "Неизвестно",
  stale: "Данные устарели", reenroll_required: "Требуется повторная регистрация", revoked: "Доступ отозван",
  pending: "Ожидает подключения", running: "Запущен", exited: "Завершён",
  valid: "Действителен", expired: "Истёк", created: "Создан", restarting: "Перезапуск", removing: "Удаляется",
  dead: "Остановлен с ошибкой", ok: "В норме", failed: "Ошибка", unavailable: "Недоступно",
  disabled: "Отключено", shared: "Общая сеть", reset: "Сброс счётчика", untrusted: "Нет доверия",
}

export function statusText(status: string) {
  return statuses[status] ?? status
}

export function moscow(at: string, format: "time" | "date" | "short" | "long" | "clock" = "short") {
  const date = format !== "time" && format !== "clock"
  const time = format !== "date"
  return new Date(at).toLocaleString("ru-RU", {
    timeZone: "Europe/Moscow", day: date ? "2-digit" : undefined, month: date ? "2-digit" : undefined,
    hour: time ? "2-digit" : undefined, minute: time ? "2-digit" : undefined,
    second: format === "long" || format === "clock" ? "2-digit" : undefined,
  })
}
