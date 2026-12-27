import { useId, useState, type ReactElement } from "react"
import { Navigate } from "react-router"
import { ChevronRight, Download, Pause, Play, Search } from "lucide-react"
import { toast } from "sonner"
import { CopyButton } from "@/components/common/CopyButton"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { exportLogs, monitorRequest, qs } from "@/lib/api"
import { describeError, MonitorError } from "@/lib/errors"
import {
  chartWindow, currentItems, logWindow, moscow, observed, roles, useMonitorAction, useMonitorConnection, useMonitorFilters,
  useMonitorList, useMonitorOnline, useMonitorQuery, useVisible, utcNanos, validId, type Host, type Page,
} from "@/lib/monitor"
import { Area, Empty, Pick, QueryStatus } from "./Shared"

const periods = { "1h": "За час", "24h": "За сутки", "7d": "За неделю", "14d": "За 14 дней" }
const levels = { INFO: "info", WARN: "warning", ERROR: "destructive" } as const
const apps = { "*": "Все приложения", ...Object.fromEntries(roles.map(role => [role, role])) }
type Period = keyof typeof periods
type Entry = { id: string; at: string; level: keyof typeof levels; service: string; message: string; request_id?: string; fields?: Record<string, string> }
type Bounds = { from: string; to: string }
type SearchFields = { text: string; request_id: string }
type Filters = SearchFields & { host_id: string; level: string; service: string }
type Position = Bounds & { cursor: string }
type Result = Page<Entry> & Position

function validBounds({ from, to }: Bounds) {
  const start = utcNanos(from)
  const end = utcNanos(to)
  return start != null && end != null && start >= 1000000000000000000n && end > start && end - start <= logWindow
}

function rolling(period: Period) {
  if (period !== "14d") return chartWindow(period)
  const now = Date.now()
  return { from: new Date(now - 14 * 86400000).toISOString(), to: new Date(now).toISOString() }
}

export function Logs(): ReactElement {
  const { params, link, change } = useMonitorFilters()
  const connection = useMonitorConnection()
  const hosts = useMonitorList<Host>("hosts", true, connection)
  const current = currentItems(hosts, useMonitorOnline())
  const visible = useVisible()
  const choices = hosts.data?.items.filter(h => h.logs_allowed) ?? []
  const hostId = params.get("host_id") || ""
  const host = current?.find(h => h.id === hostId && h.logs_allowed)
  const service = params.get("service") || ""
  const level = params.get("level") || ""
  const period = params.get("log_period") || "24h"
  const range = Object.hasOwn(periods, period) ? period as Period : "24h"
  const bounds = params.has("from") || params.has("to") ? { from: params.get("from") ?? "", to: params.get("to") ?? "" } : undefined
  const invalidWindow = bounds && !validBounds(bounds)
  const invalid = (service && !roles.includes(service)) || (level && !Object.hasOwn(levels, level))
  const [draft, setDraft] = useState<SearchFields>({ text: "", request_id: "" })
  const [search, setSearch] = useState({ ...draft, revision: 0 })
  const changed = draft.text !== search.text || draft.request_id !== search.request_id
  const tooLong = new TextEncoder().encode(draft.text).length > 256
  const badId = draft.request_id && !validId(draft.request_id)
  const permitted = !!host && visible && !invalid && !invalidWindow
  const filters = { host_id: hostId, level, service, text: search.text, request_id: search.request_id }
  if (!hostId && current && choices.length) return <Navigate replace to={link("logs", { host_id: choices[0].id })} />
  const servers = Object.fromEntries(choices.map(h => [h.id, h.name]))
  if (!servers[hostId]) servers[hostId || "*"] = hostId || "Сервер"
  return <>
    <div className="m-filters">
      <Pick label="Сервер" value={hostId || "*"} items={servers} onChange={v => change({ host_id: v })} />
      <Pick label="Приложение" value={service || "*"} items={apps} onChange={v => change({ service: v === "*" ? null : v })} />
      <Pick label="Уровень" value={level || "*"} items={{ "*": "Все уровни", INFO: "INFO", WARN: "WARN", ERROR: "ERROR" }}
        onChange={v => change({ level: v === "*" ? null : v })} />
      <Pick label="Период журнала" value={bounds ? "fixed" : range} items={bounds ? { ...periods, fixed: "Заданный период" } : periods}
        onChange={v => { if (v !== "fixed") change({ log_period: v, from: null, to: null }) }} />
    </div>
    <QueryStatus query={hosts} />
    {invalidWindow && <div role="alert">Укажите период до 14 дней.</div>}
    {invalid && <div role="alert">Проверьте приложение и уровень журнала.</div>}
    {current && !host && <Empty>{hostId ? "Доступ к журналам отключён" : "Нет доступных журналов"}</Empty>}
    <div className="m-log-search">
      <form className="m-inline" autoComplete="off" onSubmit={e => {
        e.preventDefault()
        if (permitted && !tooLong && !badId) setSearch({ ...draft, revision: search.revision + 1 })
      }}>
        <Input aria-label="Поиск по журналу" placeholder="Текст сообщения" value={draft.text} aria-invalid={tooLong}
          onChange={e => setDraft({ ...draft, text: e.target.value })} />
        <Input aria-label="Request ID" placeholder="Request ID" value={draft.request_id} aria-invalid={!!badId}
          onChange={e => setDraft({ ...draft, request_id: e.target.value })} />
        <Button size="icon" aria-label="Найти" title="Найти" disabled={!permitted || tooLong || !!badId}><Search /></Button>
      </form>
      {tooLong && <small>Текст поиска не должен превышать 256 байт.</small>}
      {badId && <small>Введите Request ID в формате UUID.</small>}
      <LogPages key={`${params}:${search.revision}:${current && !host ? "denied" : ""}`} host={permitted ? host : undefined}
        filters={filters} changed={changed} bounds={bounds} range={range} />
    </div>
  </>
}

function LogPages({ host, filters, changed, bounds, range }: {
  host?: Host; filters: Filters; changed: boolean; bounds?: Bounds; range: Period
}) {
  const [position, setPosition] = useState<Position>()
  const [paused, pause] = useState<Result>()
  const [denied, deny] = useState(false)
  const [revision, reset] = useState(0)
  const view = useId()
  const query = useMonitorQuery(["log-page", view, revision], async signal => {
    const window = position ?? { ...(bounds ?? rolling(range)), cursor: "" }
    const data = await monitorRequest<Page<Entry>>("GET", "logs" + qs({ ...filters, ...window }), undefined, signal)
    return { ...data, ...window }
  }, !!host && !paused && !denied)
  const result = host && !denied && !query.isError && !query.isPaused ? paused ?? query.data : undefined
  const available = !!result && !result.stale && !changed
  const standalone = !!bounds || !!position
  const label = paused ? "Продолжить" : "Пауза"
  function move(next?: Position) {
    setPosition(next)
    pause(undefined)
    reset(revision + 1)
  }
  function toggle() {
    if (paused) move(position)
    else if (available) {
      pause(result)
      reset(revision + 1)
    }
  }
  const page = result && { from: result.from, to: result.to, cursor: result.cursor }
  return <>
    <div className="m-inline m-log-tools">
      <Button variant="outline" aria-label={label} title={label} disabled={!available} onClick={toggle}>
        {paused ? <Play /> : <Pause />}<span className="hidden sm:inline">{label}</span>
      </Button>
      {available && page && result.items.length
        ? <DownloadLogs filters={new URLSearchParams(qs({ ...filters, ...page }))} onDenied={() => deny(true)} />
        : <Button size="icon" variant="outline" aria-label="Скачать журнал" disabled><Download /></Button>}
    </div>
    {denied && <div role="alert">Доступ к журналам отключён</div>}
    {!paused && host && !denied && <QueryStatus query={query} />}
    {host && result && <Area title={`Записи · ${result.items.length}`} action={
      <Badge variant={paused || result.stale ? "warning" : "success"}>
        {paused ? "На паузе" : result.stale ? "Данные устарели" : standalone ? "История" : "В эфире"}
      </Badge>}>
      <small>{observed(result.from)} — {observed(result.to)}</small>
      {changed && <small>Нажмите «Найти», чтобы применить поиск.</small>}
      <LogRows entries={result.items} host={host.name} />
      {(position || result.next_cursor) && <div className="m-between">
        {position && <Button variant="outline" disabled={!available || !!paused} onClick={() => move()}>К последним</Button>}
        {result.next_cursor && <Button variant="outline" disabled={!available || !!paused} onClick={() => move({
          from: result.from, to: result.to, cursor: result.next_cursor,
        })}>Более ранние</Button>}
      </div>}
    </Area>}
  </>
}

function DownloadLogs({ filters, onDenied }: { filters: URLSearchParams; onDenied: () => void }) {
  const { run, busy } = useMonitorAction()
  const [notice, setNotice] = useState("")
  function download() {
    setNotice("")
    void run(async signal => {
      let truncated = false
      const blob = await exportLogs(filters, signal, () => { truncated = true })
      signal.throwIfAborted()
      const url = URL.createObjectURL(blob)
      try {
        const anchor = document.createElement("a")
        anchor.href = url
        anchor.download = "logs.jsonl"
        anchor.click()
      } finally {
        URL.revokeObjectURL(url)
      }
      if (truncated) setNotice("Экспорт ограничен. Уточните фильтры или сократите период.")
      else toast.success("Журнал скачан")
    }, error => {
      if (error instanceof MonitorError && error.status === 403) onDenied()
      else setNotice(error instanceof MonitorError && error.status === 413 ? "Размер экспорта превышает 10 МиБ." : describeError(error))
    })
  }
  return <>
    <Button size="icon" variant="outline" aria-label="Скачать журнал" title="Скачать журнал · JSONL до 10 МиБ" disabled={busy} onClick={download}>
      <Download />
    </Button>
    {notice && <span role="alert" className="text-warning">{notice}</span>}
  </>
}

function LogRows({ entries, host }: { entries: Entry[]; host: string }) {
  const [entry, open] = useState<Entry>()
  const json = JSON.stringify(entry, null, 2)
  return <>
    <div className="m-list">{entries.map(row =>
      <button key={`${row.at}:${row.id}`} className="m-log" onClick={() => open(row)}>
        <time dateTime={row.at}>{moscow(row.at, "clock")}<small>{moscow(row.at, "date")}</small></time>
        <Badge variant={levels[row.level]}>{row.level}</Badge>
        <span>{row.service}<small>{host}</small></span><code>{row.message}</code><ChevronRight size={15} />
      </button>)}
      {!entries.length && <Empty>По заданным фильтрам записей нет</Empty>}
    </div>
    {entry && <Dialog open onOpenChange={v => { if (!v) open(undefined) }}>
      <DialogContent className="m-dialog">
        <DialogHeader><DialogTitle>{entry.service}</DialogTitle>
          <DialogDescription>{observed(entry.at)} · {host}</DialogDescription></DialogHeader>
        <div className="m-between"><Badge variant={levels[entry.level]}>{entry.level}</Badge><CopyButton value={json} /></div>
        <pre className="well rounded-xl p-3">{json}</pre>
      </DialogContent>
    </Dialog>}
  </>
}
