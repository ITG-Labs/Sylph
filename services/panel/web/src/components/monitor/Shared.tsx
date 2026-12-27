import { createContext, useContext, useSyncExternalStore, type ReactNode } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { Link } from "react-router"
import { ArrowRight, ChevronRight, CircleCheck, Server, TriangleAlert } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Card } from "@/components/ui/card"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { describeError, MonitorError } from "@/lib/errors"
import { fmtUptime } from "@/lib/format"
import { moscow, statusText, useMonitorFilters, type Check, type Host, type Incident } from "@/lib/monitor"
import { blue, number, violet } from "./Graph"

type Choice = { value: string; onChange: (value: string) => void; items: Record<string, string>; label: string; className?: string }

export function Pick({ value, onChange, items, label, className }: Choice) {
  return <Select value={value} onValueChange={onChange}>
    <SelectTrigger aria-label={label} className={className}><SelectValue /></SelectTrigger>
    <SelectContent>{Object.entries(items).map(([v, n]) => <SelectItem key={v} value={v}>{n}</SelectItem>)}</SelectContent>
  </Select>
}

export function Segments({ value, onChange, items, label }: Choice) {
  return <Tabs value={value} onValueChange={onChange}>
    <TabsList aria-label={label}>{Object.entries(items).map(([v, n]) =>
      <TabsTrigger key={v} value={v} onClick={value === v ? () => onChange(v) : undefined}>{n}</TabsTrigger>)}</TabsList>
  </Tabs>
}

export function Area({ title, action, children }: { title: string; action?: ReactNode; children: ReactNode }) {
  return <Card className="m-area"><div className="m-between"><h2>{title}</h2>{action}</div>{children}</Card>
}

export function More({ to, children }: { to: string; children: ReactNode }) {
  return <Link className="m-more" to={to}>{children}<ArrowRight size={15} /></Link>
}

export function Empty({ children }: { children: ReactNode }) {
  return <div className="m-empty">{children}</div>
}

type Result = { error: Error | null; isPending: boolean; isPaused: boolean; data?: object }

export const MonitorAlert = createContext<string | null>(null)

function isOutage(error: Error | null) {
  return error instanceof MonitorError && error.status === 502 && error.code !== "bad_reply"
}

export function MonitorStatus({ summary }: { summary: Result }) {
  const cache = useQueryClient().getQueryCache()
  const message = useSyncExternalStore(cache.subscribe, () => {
    const failed = cache.find({
      queryKey: ["monitor"], exact: false, type: "active",
      predicate: q => q.state.fetchStatus !== "paused" && isOutage(q.state.error),
    })
    return failed ? describeError(failed.state.error) : null
  })
  return <>
    {message && <div className="text-warning" role="alert">{message}</div>}
    {(summary.isPaused || (summary.error && !isOutage(summary.error))) && <QueryStatus query={summary} />}
  </>
}

export function queryMessage(query: Result) {
  if (query.isPaused) return "Пауза · нет сети"
  return query.error ? describeError(query.error) : null
}

export function QueryStatus({ query }: { query: Result }) {
  const globalAlert = useContext(MonitorAlert)
  const message = queryMessage(query)
  if (message) {
    if (message === globalAlert) return query.data ? <small>Данные устарели</small> : null
    if (!query.isPaused && isOutage(query.error)) {
      return <small>{query.data ? "Данные устарели" : "Данные недоступны"}</small>
    }
    return <div className="text-warning" role={query.isPaused ? "status" : "alert"}>{message} {query.data && "Данные устарели."}</div>
  }
  if (query.isPending) return <div role="status" className="m-small">Загрузка…</div>
  return query.data && "stale" in query.data && query.data.stale ? <div className="text-warning">Данные устарели</div> : null
}

export function Flag({ location }: { location: string }) {
  if (!/^[a-z]{2}$/i.test(location)) return <Server className="text-muted-foreground" size={17} aria-hidden />
  const code = [...location.toUpperCase()].map(c => c.charCodeAt(0) + 127397)
  return <span aria-hidden className="m-flag">{String.fromCodePoint(...code)}</span>
}

export function Bar({ value, memory }: { value: number; memory?: boolean }) {
  const color = value >= 90 ? "#ffbd60" : undefined
  return <div className="m-bar">
    <div><i style={{ width: `${Math.min(100, value)}%`, background: color ?? (memory ? blue : violet) }} /></div>
    <span style={{ color }}>{number(value)}%</span>
  </div>
}

export function IncidentList({ rows, hosts = [] }: { rows: Incident[]; hosts?: Host[] }) {
  const { link } = useMonitorFilters()
  if (!rows.length) return <Empty>Нет инцидентов за этот период</Empty>
  return <div className="m-list">{rows.map(item => {
    const resolved = item.status === "resolved"
    const host = hosts.find(h => h.id === item.host_id)
    return <Link key={item.id} to={link(`incidents/${item.id}`)} className="m-incident" state={{ incidentLink: true }}>
      <span className={`m-chip ${resolved ? "good" : "warn"}`}>{resolved ? <CircleCheck /> : <TriangleAlert />}</span>
      <div><b>{item.problem.text}</b><small>{host?.name ?? item.source} · {item.object}</small></div>
      <Badge variant={resolved ? "success" : "warning"}>{incidentStatus(item)}</Badge>
      <span className="m-small">{moscow(item.opened_at)}<small>{fmtUptime(item.duration_sec)}</small></span><ChevronRight size={17} />
    </Link>
  })}</div>
}

export function incidentStatus(item: Incident) {
  if (item.status === "working") return "В работе"
  if (item.status === "open") return "Активно"
  if (item.reason === "disabled" || item.reason === "deleted") return "Завершено"
  return "Восстановлено"
}

export function Beats({ days }: { days: Check["days"] }) {
  return <span className="m-beats">{days.map(day => {
    const status = !day.executed ? "Нет измерений" : `${day.successful} из ${day.executed}`
    const color = day.successful === day.executed ? "var(--success)" : "var(--warning)"
    return <i key={day.from} title={`${moscow(day.from, "date")} · ${status}`} style={{ background: day.executed ? color : "var(--hairline)" }} />
  })}</span>
}

export function Availability({ rows, stale = false }: { rows: Check[]; stale?: boolean }) {
  const { link } = useMonitorFilters()
  if (!rows.length) return <Empty>Нет проверок</Empty>
  return <div className="m-uptime">{rows.map(check =>
    <Link key={check.id} to={link("checks", { check_id: check.id })}>
      <span>{check.name}<small>{check.kind.toUpperCase()} · {stale || check.stale ? "Данные устарели" : statusText(check.signal.status)}</small></span>
      <Beats days={check.days} />
      <span>{check.availability == null ? "Нет измерений" : `${number(check.availability * 100)}%`}
        <small>Покрытие {number(check.coverage * 100)}%</small></span>
    </Link>)}</div>
}
