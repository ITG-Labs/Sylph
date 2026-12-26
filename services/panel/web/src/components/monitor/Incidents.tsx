import { useState, type ReactElement } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { Link, useLocation, useNavigate, useParams } from "react-router"
import { BellOff, Box, Check, FileText, Server } from "lucide-react"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { monitorRequest, qs } from "@/lib/api"
import { describeError } from "@/lib/errors"
import { fmtUptime } from "@/lib/format"
import {
  canReadLogs, chartWindow, incidentWindow, observed, readSeries, useMonitor, useMonitorAction, useMonitorConnection,
  useMonitorFilters, useMonitorOnline, useMonitorQuery, validId, type Container, type Host, type Incident, type IncidentDetails, type Page,
} from "@/lib/monitor"
import { Graph } from "./Graph"
import { Facts } from "./Infrastructure"
import { Area, Empty, IncidentList, incidentStatus, More, Pick, QueryStatus, queryMessage, Segments } from "./Shared"

const periods = { "24h": "За сутки", "7d": "За неделю", "30d": "За месяц" }
const events: Record<string, string> = {
  opened: "Открыт", escalated: "Повышена серьёзность", recovered: "Восстановлено", disabled: "Отключено", deleted: "Объект удалён",
}

export function Incidents(): ReactElement {
  const { id } = useParams()
  const { params, link, change } = useMonitorFilters()
  const navigate = useNavigate()
  const location = useLocation()
  const period = params.get("period") || ""
  const range = Object.hasOwn(periods, period) ? period as keyof typeof periods : "7d"
  const fixed = params.has("from") || params.has("to")
  const status = params.get("status")
  const host = params.get("host_id")
  const check = params.get("check_id")
  const filter = qs({ status, host_id: host, check_id: check, from: params.get("from"), to: params.get("to") })
  const [page, setPage] = useState<{ key: string; cursor: string; bounds: string }>()
  const key = `${range}:${filter}`
  const current = page?.key === key ? page : undefined
  const query = useMonitorQuery(["incidents", key, current?.cursor ?? "", current?.bounds ?? ""], async signal => {
    const bounds = current?.bounds ?? (fixed ? "" : qs(chartWindow(range)))
    const search = new URLSearchParams(filter)
    for (const [k, v] of new URLSearchParams(bounds)) search.set(k, v)
    if (current) search.set("cursor", current.cursor)
    const data = await monitorRequest<Page<Incident>>("GET", `incidents?${search}`, undefined, signal)
    return { ...data, bounds }
  })
  const statuses: Record<string, string> = { all: "Все", active: "Активные", resolved: "Завершённые" }
  if (status === "open" || status === "working") statuses[status] = status === "open" ? "Открытые" : "В работе"
  function close() {
    if (location.state?.incidentLink) void navigate(-1)
    else void navigate(link("incidents"), { replace: true })
  }
  return <>
    <div className="m-between">
      <Segments label="Статус инцидентов" value={status || "all"} items={statuses}
        onChange={v => change({ status: v === "all" ? null : v })} />
      <Pick className="w-auto" label="Период инцидентов" value={fixed ? "custom" : range}
        items={fixed ? { ...periods, custom: "Заданный период" } : periods}
        onChange={v => { if (v !== "custom") change({ period: v, from: null, to: null }) }} />
    </div>
    <Area title="История инцидентов" action={<span className="m-small">Время МСК</span>}>
      {(host || check || fixed) && <div className="m-between">
        <small>{host && `Сервер: ${host} `}{check && `Проверка: ${check} `}
          {fixed && `${observed(params.get("from"))} — ${observed(params.get("to"))}`}</small>
        <More to={link("incidents", { host_id: null, check_id: null, from: null, to: null })}>Все инциденты</More>
      </div>}
      <QueryStatus query={query} />
      {query.data && <IncidentList rows={query.data.items} />}
      <div className="m-between">
        {current && <Button variant="outline" onClick={() => setPage(undefined)}>К последним</Button>}
        {query.data?.next_cursor && <Button variant="outline" onClick={() => setPage({
          key, cursor: query.data!.next_cursor, bounds: query.data!.bounds,
        })}>Более ранние</Button>}
      </div>
    </Area>
    {id && <IncidentDialog key={id} id={id} close={close} />}
  </>
}

function IncidentDialog({ id, close }: { id: string; close: () => void }) {
  const online = useMonitorOnline()
  const connection = useMonitorConnection()
  const valid = validId(id)
  const query = useMonitor<IncidentDetails>(`incidents/${id}`, valid, connection)
  const item = query.data
  const disabled = !online || query.isPaused || query.isPlaceholderData || query.isError
  return <Dialog open onOpenChange={v => { if (!v) close() }}>
    <DialogContent className="m-dialog m-incident-detail">
      <DialogHeader>
        <DialogTitle>{item?.problem.text ?? "Инцидент"}</DialogTitle>
        <DialogDescription>Инцидент №{id}</DialogDescription>
      </DialogHeader>
      {!valid || (item && item.id !== id) ? <Empty>Инцидент не найден</Empty> : <>
        {queryMessage(query) ? <div role="alert" className="text-warning">{queryMessage(query)}</div> : <QueryStatus query={query} />}
        {item && <>
          <div>{item.source} · {item.object}</div>
          <IncidentChart item={item} />
          {disabled && <small>Данные устарели</small>}
          <Facts rows={{
            "Обнаружено": observed(item.opened_at),
            "Состояние": `${incidentStatus(item)}${item.owner ? ` · ${item.owner}` : ""}`,
            "Длительность": fmtUptime(item.duration_sec),
            ...(item.closed_at && { "Завершено": observed(item.closed_at) }),
          }} />
          {item.host_id && <IncidentLinks item={item} hostId={item.host_id} connection={connection} disabled={disabled} />}
          {item.check_id && <CheckLink check={item.check_id} />}
          <IncidentActions item={item} disabled={disabled} />
        </>}
      </>}
    </DialogContent>
  </Dialog>
}

function CheckLink({ check }: { check: string }) {
  const { link } = useMonitorFilters()
  return <More to={link("checks", { check_id: check })}>Открыть проверку</More>
}

function IncidentLinks({ item, hostId, connection, disabled }: { item: Incident; hostId: string; connection: string; disabled: boolean }) {
  const { link } = useMonitorFilters()
  const host = useMonitor<Host>(`hosts/${hostId}`, validId(hostId), connection)
  const docker = useMonitor<Container>(`containers/${item.container_id}` + qs({ host_id: hostId }), validId(item.container_id), connection)
  const c = docker.data
  const current = !disabled && !host.isError && !host.isPaused && !host.isPlaceholderData && host.data?.id === hostId
  const allowed = current && (item.container_id
    ? !docker.isPaused && !docker.isError && !docker.isPlaceholderData && c?.id === item.container_id && c.container === item.container && canReadLogs(c, host.data)
    : host.data?.logs_allowed)
  return <>
    <div className="m-actions">
      <Button variant="outline" asChild><Link to={link(`servers/${hostId}`)}><Server />{host.data?.name ?? "Сервер"}</Link></Button>
      {item.container_id && <Button variant="outline" asChild><Link to={link(`servers/${hostId}/containers/${item.container_id}`)}>
        <Box />{item.container}</Link></Button>}
      {allowed && <Button variant="outline" asChild><Link to={link("logs", {
        host_id: hostId, service: item.container_id ? c!.fields.service : null, level: null, ...incidentWindow(item),
      })}><FileText />Журналы</Link></Button>}
    </div>
    <QueryStatus query={host} />
    {item.container_id && <QueryStatus query={docker} />}
  </>
}

const metrics: Record<string, [string, string, string]> = {
  cpu: ["cpu_percent", "CPU", "%"], memory: ["memory_used_percent", "RAM", "%"], disk: ["disk_used_percent", "Диск", "%"],
  oom: ["container_memory_bytes", "Память контейнера", "МиБ"], restarts: ["container_restarts_total", "Перезапуски", "раз"],
}

function IncidentChart({ item }: { item: IncidentDetails }) {
  const client = useQueryClient()
  const [metric, title, unit] = metrics[item.rule] ?? []
  const available = !!item.host_id && !!metric && (!metric.startsWith("container_") || !!item.container)
  const trigger = item.history.find(event => event.kind === "opened")?.at ?? item.opened_at
  const query = useMonitorQuery(["incident-chart", item.id, metric, trigger], signal => readSeries(client, {
    host_id: item.host_id!, metric, container: item.container, ...chartWindow("1h", Date.parse(trigger) + 1800000),
  }, signal), available)
  const label = item.rule === "disk" ? item.object : item.container || item.host_id
  const series = query.data?.items.filter(s => s.label === label).map(s => ({
    label: item.rule === "disk" ? `${title} · ${s.label}` : title,
    points: unit !== "МиБ" ? s.points : s.points.map(({ at, min, avg, max }) => ({
      at, min: min == null ? null : min / 1048576, avg: avg == null ? null : avg / 1048576, max: max == null ? null : max / 1048576,
    })),
  }))
  return <>
    {available && <>
      <b>{title} · 30 мин до и после срабатывания</b>
      {query.error ? <div role="alert">{queryMessage(query)}</div> : <QueryStatus query={query} />}
      {series && <Graph range="1h" unit={unit} series={series} />}
    </>}
    {item.history.length ? <ol aria-label="История инцидента" className="m-timeline">
      {item.history.map(({ at, kind, problem, level }, i) => <li key={`${at}:${i}`} data-level={level}>
        <small>{observed(at)}</small>{events[kind] ?? kind}
        {problem?.text && problem.text !== item.problem.text && ` · ${problem.text}`}
      </li>)}
    </ol> : <small>Нет истории событий</small>}
  </>
}

function IncidentActions({ item, disabled }: { item: IncidentDetails; disabled: boolean }) {
  const client = useQueryClient()
  const [text, setText] = useState("")
  const [error, setError] = useState("")
  const { busy, run } = useMonitorAction()
  const muted = item.muted_until && Date.parse(item.muted_until) > Date.now()
  const blocked = disabled || busy
  const invalid = !text.trim() || [...text.trim()].length > 1024 || /[\p{Cc}\u2028\u2029]/u.test(text)
  function send(action: "comments" | "take" | "mute") {
    if (blocked || (action === "comments" && invalid)) return
    setError("")
    void run(async signal => {
      await monitorRequest("POST", `incidents/${item.id}/${action}`, action === "comments" ? { body: text.trim() } : undefined, signal)
      signal.throwIfAborted()
      if (action === "comments") setText("")
      toast.success(action === "take" ? "Инцидент в работе" : action === "mute" ? "Уведомления отключены на час" : "Комментарий добавлен")
      await client.invalidateQueries({ queryKey: ["monitor"] })
    }, e => {
      setError(describeError(e))
      void client.invalidateQueries({ queryKey: ["monitor", `incidents/${item.id}`] })
    })
  }
  return <>
    {item.comments.map((comment, i) => <div key={i} className="well rounded-xl p-3">
      <small>{comment.actor} · {observed(comment.at)}</small><span>{comment.body}</span>
    </div>)}
    <form className="m-inline" onSubmit={e => { e.preventDefault(); send("comments") }}>
      <Input aria-label="Комментарий" placeholder="Комментарий" disabled={blocked} value={text} onChange={e => setText(e.target.value)} />
      <Button variant="outline" disabled={blocked || invalid}>Добавить</Button>
    </form>
    {item.status !== "resolved" && <div className="m-actions">
      {muted ? <span>Без звука до <time dateTime={item.muted_until!}>{observed(item.muted_until)}</time></span> :
        <Button variant="outline" disabled={blocked} onClick={() => send("mute")}><BellOff />Без звука на час</Button>}
      {item.status === "open" && <Button disabled={blocked} onClick={() => send("take")}><Check />Взять в работу</Button>}
    </div>}
    {error && <div role="alert" className="text-warning">{error}</div>}
  </>
}
