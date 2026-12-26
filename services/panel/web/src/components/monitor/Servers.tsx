import { useState, type ReactElement } from "react"
import { Link, useMatch, useNavigate, useParams } from "react-router"
import { ChevronRight, Plus } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { qs } from "@/lib/api"
import { fmtBytes, fmtDateTime, fmtUptime } from "@/lib/format"
import { currentItems, observed, reading, statusText, useMonitor, useMonitorFilters, useMonitorList, useMonitorOnline, validId, type Host, type Incident, type Page } from "@/lib/monitor"
import { ContainerList } from "./ContainerDetails"
import { Enrollment } from "./Enrollment"
import { number } from "./Graph"
import { HostActions } from "./HostActions"
import { Back, Facts, Metric } from "./Infrastructure"
import { Area, Bar, Empty, Flag, IncidentList, More, Pick, QueryStatus, Segments } from "./Shared"
import { Traffic } from "./Traffic"

const resources = [
  { field: "cpu", label: "CPU", metric: "cpu_percent" },
  { field: "ram", label: "RAM", metric: "memory_used_percent" },
  { field: "disk", label: "Диск", metric: "disk_used_percent" },
]
const sorting = { cpu: "По CPU", ram: "По RAM", disk: "По диску", name: "По имени" }

export function Servers(): ReactElement {
  const { id } = useParams()
  const containers = !!useMatch("/monitor/servers/containers")
  if (id) return validId(id) ? <HostDetails key={id} id={id} /> : <Empty>Сервер не найден</Empty>
  return <Directory key={String(containers)} containers={containers} />
}

function Directory({ containers }: { containers: boolean }) {
  const navigate = useNavigate()
  const { link, params, change } = useMonitorFilters()
  const [adding, add] = useState(false)
  const query = useMonitorList<Host>("hosts")
  const online = useMonitorOnline()
  const live = currentItems(query, online)
  const hosts = query.data?.items ?? []
  const filter = params.get("host_id") || undefined
  const q = params.get("q") ?? ""
  const search = q.toLowerCase().trim()
  const key = params.get("sort") || ""
  const sort = Object.hasOwn(sorting, key) ? key : "cpu"
  const metric = resources.find(r => r.field === sort)?.metric
  const load = (h: Host) => !metric || h.stale || !live ? -1 : reading(h.samples, metric) ?? -1
  const rows = hosts.filter(h => `${h.name} ${h.location}`.toLowerCase().includes(search))
    .sort((a, b) => load(b) - load(a) || a.name.localeCompare(b.name, "ru"))
  const count = live && live.every(h => !h.inventory_stale) ? live.reduce((n, h) => n + h.container_count, 0) : null
  return <>
    <div className="m-between">
      <Segments label="Инфраструктура" value={containers ? "containers" : "hosts"} items={{
        hosts: live ? `Серверы · ${hosts.length}` : "Серверы", containers: count == null ? "Контейнеры" : `Контейнеры · ${count}`,
      }} onChange={v => navigate(link(v === "hosts" ? "servers" : "servers/containers", { host_id: null, tab: null }))} />
      <Button disabled={!online} onClick={() => add(true)}><Plus />Добавить сервер</Button>
    </div>
    <div className="m-inline">
      <Input aria-label={containers ? "Поиск контейнеров" : "Поиск серверов"} value={q}
        placeholder={containers ? "Найти контейнер или сервер" : "Найти по названию или городу"}
        onChange={e => change({ q: e.target.value })} />
      {!containers && <Pick label="Сортировка" className="w-auto" value={sort} items={sorting} onChange={sort => change({ sort })} />}
    </div>
    <QueryStatus query={query} />
    {containers ? <>
      {filter && <More to={link("servers/containers", { host_id: null })}>Все контейнеры</More>}
      <ContainerList hosts={hosts} hostId={filter} search={search} />
    </> : <div className="m-cards">
      {rows.map(h => <Link key={h.id} to={link(`servers/${h.id}`, { tab: null })}>
        <Summary host={h} unavailable={!live} />
      </Link>)}
      {query.data && !rows.length && <Empty>Серверы не найдены</Empty>}
    </div>}
    {adding && <Enrollment onClose={() => add(false)} />}
  </>
}

function Summary({ host: h, unavailable, detail = false }: { host: Host; unavailable: boolean; detail?: boolean }) {
  const stale = unavailable || h.stale
  const samples = stale ? null : h.samples
  const queue = reading(samples, "collector_queue_bytes")
  const status = unavailable ? "stale" : h.status !== "active" ? h.status : h.collector.status
  const speed = (dir: string) => {
    const rates = samples?.filter(s => s.metric === `net_${dir}_bytes_per_second`)
    return rates?.length ? number(rates.reduce((sum, s) => sum + s.value, 0) * 8 / 1e6) : "—"
  }
  return <Card className="m-area m-summary">
    <div className="m-between">
      <h2><Flag location={h.location} /><span>{h.name}</span></h2>
      <Badge variant={status === "up" ? "success" : "warning"}><i className="m-dot" />{statusText(status)}</Badge>
    </div>
    <small>{[h.location, h.os, detail && fmtUptime(reading(samples, "uptime_seconds")), !h.inventory_stale && !unavailable && `Контейнеры: ${h.container_count}`].filter(Boolean).join(" · ")}</small>
    <div className="m-bars">{resources.map(({ field, label, metric }) => {
      const value = reading(samples, metric)
      return <div key={field}><span>{label}</span>{value == null ? "—" : <Bar value={value} memory={field === "ram"} />}</div>
    })}</div>
    {!detail && <small>Collector {h.version} · Сигнал: {observed(h.seen_at)}</small>}
    <div className="m-between m-small">
      <span>Очередь: {queue == null ? "—" : fmtBytes(queue)} · Потери: {reading(samples, "collector_losses_total") ?? "—"}</span>
      {!detail && <span className="m-inline">↓ {speed("rx")} · ↑ {speed("tx")} Мбит/с<ChevronRight size={16} /></span>}
    </div>
  </Card>
}

function HostDetails({ id }: { id: string }) {
  const { link, params, change } = useMonitorFilters()
  const query = useMonitor<Host>(`hosts/${id}`)
  const online = useMonitorOnline()
  const unavailable = !online || query.isPaused || query.isError
  const h = query.data
  const selected = params.get("tab")
  const tab = selected === "containers" || selected === "incidents" ? selected : "resources"
  const incidents = useMonitor<Page<Incident>>("incidents" + qs({ host_id: id }), tab === "incidents")
  if (h && h.id !== id) return <Empty>Сервер не найден</Empty>
  return <>
    <div className="m-between">
      <Back to={link("servers", { tab: null })}>Серверы</Back>
      {h && <small>Collector {h.version} · Сигнал: {observed(h.seen_at)}</small>}
    </div>
    <QueryStatus query={query} />
    {h && <>
      <Summary host={h} unavailable={unavailable} detail />
      <Segments label="Данные сервера" value={tab} onChange={tab => change({ tab })} items={{
        resources: "Ресурсы", containers: unavailable || h.inventory_stale ? "Контейнеры" : `Контейнеры · ${h.container_count}`, incidents: "Инциденты",
      }} />
      {tab === "containers" ? <>
        {h.inventory_stale && <small>Нет свежего снимка Docker · {observed(h.inventory_at)}</small>}
        <ContainerList hosts={[h]} hostId={id} />
      </> : tab === "incidents" ? <Area title="Инциденты сервера" action={
        <More to={link("incidents", { host_id: id, status: null, from: null, to: null, check_id: null })}>Все инциденты</More>}>
        <QueryStatus query={incidents} />
        {incidents.data && <IncidentList rows={incidents.data.items} hosts={[h]} />}
      </Area> : <Resources host={h} stale={unavailable || h.stale} />}
      <HostActions host={h} disabled={unavailable} />
    </>}
  </>
}

function Resources({ host: h, stale }: { host: Host; stale: boolean }) {
  const samples = stale ? null : h.samples
  const ram = reading(samples, "memory_total_bytes")
  const renewal = h.renewal === "pending" ? "Ожидается" : statusText(h.renewal ?? "unknown")
  return <>
    <div className="m-pair">
      <Metric host={h.id} title="CPU" metric="cpu_percent" value={reading(samples, "cpu_percent")} />
      <Metric host={h.id} title="Оперативная память" metric="memory_used_percent" value={reading(samples, "memory_used_percent")} />
      <Traffic hosts={[h]} stale={stale} />
      <Metric host={h.id} title="Операции с диском" metric="disk_reads_per_second" unit="IOPS" />
    </div>
    <Area title="Collector" action={<small>Измерения: {observed(h.observed_at)}</small>}>
      <Facts rows={{
        "Оперативная память": ram == null ? "—" : fmtBytes(ram),
        "Сертификат до": h.expires_at ? `${fmtDateTime(h.expires_at)} МСК` : "—",
        "Продление": stale ? "—" : renewal,
      }} />
      {samples?.filter(s => s.metric === "disk_used_percent").map(s => <div key={s.device} className="m-between">
        <span>Диск · {s.device}</span><b>{number(s.value)}%</b>
      </div>)}
      {h.sources?.filter(s => s.fields.status !== "ok").map(({ fields, at, container }, i) =>
        <small key={i}>{[fields.source, fields.device, container, statusText(fields.status), observed(at)].filter(Boolean).join(" · ")}</small>)}
    </Area>
  </>
}
