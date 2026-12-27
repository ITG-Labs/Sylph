import type { ReactElement } from "react"
import { ChevronRight, Layers, ShieldCheck } from "lucide-react"
import { Link, useMatch, useNavigate, useParams } from "react-router"
import { Card } from "@/components/ui/card"
import { qs } from "@/lib/api"
import { fmtDateTime, fmtUptime } from "@/lib/format"
import { canReadLogs, currentItems, observed, statusText, useMonitor, useMonitorConnection, useMonitorFilters, useMonitorList, useMonitorOnline, validId, type Certificate, type Check, type Container, type Host, type Incident, type Page, type Service, type Signal } from "@/lib/monitor"
import { number } from "./Graph"
import { Back, Facts, LogLink } from "./Infrastructure"
import { Area, Empty, IncidentList, More, QueryStatus, Segments } from "./Shared"

const sources: Record<string, string> = { core: "Core", docker: "Docker", registry: "Реестр", monitor: "Monitor", probe: "Проверка Monitor" }
const titles: Record<string, string> = { core: "Ядро", panel: "Панель", agent: "Агент", bot: "Бот", cron: "Cron", subs: "Подписки", monitor: "Monitor", collector: "Collector" }
const reasons: Record<string, string> = { stale: "Данные устарели", unbound: "Нет привязки", ambiguous: "Несколько контейнеров", no_data: "Нет данных", no_heartbeat: "Нет heartbeat" }
const percent = (value?: number | null) => value == null ? "Нет измерений" : `${number(value * 100)}%`
const deadline = (at?: string | null) => at ? `${fmtDateTime(at)} МСК` : "Нет данных"

function Indicator({ signal, stale, success }: { signal: Signal; stale: boolean; success?: string }) {
  const reason = reasons[signal.reason]
  const label = stale ? "Данные устарели" : reason || (signal.status === "up" && success) || statusText(signal.status)
  return <span><b>{label}</b>
    <small>{sources[signal.source] || signal.source} · {observed(signal.observed_at)}
      {!reason && signal.reason && signal.reason !== "none" && ` · ${signal.reason}`}</small></span>
}

export function Services(): ReactElement {
  const { id } = useParams()
  const certificates = !!useMatch("/monitor/services/certificates")
  const navigate = useNavigate()
  const { link } = useMonitorFilters()
  const current = useMonitorConnection()
  const connection = id ? current : undefined
  const hosts = useMonitorList<Host>("hosts", true, connection)
  const names = new Map(hosts.data?.items.map(h => [h.id, h.name]))
  const live = currentItems(hosts, useMonitorOnline())
  return <>
    {!id && <Segments label="Данные сервисов" value={certificates ? "certificates" : "apps"}
      items={{ apps: "Сервисы", certificates: "Сертификаты" }}
      onChange={v => navigate(link(v === "apps" ? "services" : "services/certificates"))} />}
    <QueryStatus query={hosts} />
    {certificates ? <Certificates names={names} /> : <Applications id={id} names={names} live={live} connection={connection} />}
  </>
}

function Applications({ id, names, live, connection }: { id?: string; names: Map<string, string>; live?: Host[]; connection?: string }) {
  const { link } = useMonitorFilters()
  const query = useMonitorList<Service>("services", true, connection)
  const unavailable = !useMonitorOnline() || query.isPaused || query.isError || query.isPlaceholderData
  const rows = query.data?.items
  const selected = rows?.find(s => s.id === id)
  return <>
    {id && <div className="m-between"><Back to={link("services")}>Сервисы</Back></div>}
    <QueryStatus query={{ ...query, data: rows }} />
    {query.data?.stale && <small>Данные Core устарели</small>}
    {rows && (id ? selected ? <ServiceDetails service={selected} host={live?.find(h => h.id === selected.host_id)} unavailable={unavailable} connection={connection} />
      : <Empty>Сервис не найден</Empty> : <Card className="m-area"><div className="m-list">
        {!rows.length && <Empty>Нет данных о сервисах</Empty>}
        {rows.map(s => <Link className="m-line m-service" key={s.id} to={link(`services/${s.id}`)}>
          <span className="m-chip"><Layers /></span>
          <div><b>{titles[s.role] || s.role} · {s.cert_cn}</b><small>{names.get(s.host_id) || s.host_id || "Нет привязки"}</small></div>
          <div>
            <span>{s.version || "—"}<small>Core · {observed(s.observed_at)}</small></span>
            {s.heartbeat.reason === "no_heartbeat" && s.request.status === "up" &&
              <Indicator signal={s.request} stale={unavailable || s.stale} success="Успешный запрос к Core" />}
          </div>
          <div><small>Heartbeat</small><Indicator signal={s.heartbeat} stale={unavailable || s.stale} /></div>
          <div><small>Процесс</small><Indicator signal={s.process} stale={unavailable} /></div>
          <ChevronRight size={16} />
        </Link>)}
      </div></Card>)}
  </>
}

function serviceContainer({ role, process }: Service, host: Host, containers?: Container[]) {
  if (host.stale || host.inventory_stale || process.source !== "docker" || !process.observed_at ||
      process.observed_at !== host.inventory_at || ["ambiguous", "stale", "unbound", "no_data"].includes(process.reason)) return
  const matches = containers?.filter(c => c.host_id === host.id && c.fields.service === role &&
    c.fields.trusted === "true" && c.fields.one_shot !== "true")
  if (matches?.length !== 1) return
  const [candidate] = matches
  if (!candidate.stale && candidate.observed_at === process.observed_at && candidate.fields.state === process.status) return candidate
}

function ServiceDetails({ service: s, host, unavailable, connection }: { service: Service; host?: Host; unavailable: boolean; connection?: string }) {
  const { link } = useMonitorFilters()
  const online = useMonitorOnline()
  const bound = !unavailable && validId(s.host_id) && host !== undefined && host.bindings?.some(b => b.role === s.role && b.cn === s.cert_cn) === true
  const containers = useMonitorList<Container>("containers" + qs({ host_id: s.host_id }), bound, connection)
  const incidents = useMonitor<Page<Incident>>("incidents" + qs({ host_id: s.host_id }), bound)
  const checks = useMonitorList<Check>("checks", !!s.check_id)
  const check = checks.data?.items.find(c => c.id === s.check_id)
  const container = bound ? serviceContainer(s, host, currentItems(containers, online)) : undefined
  const coreStale = unavailable || s.stale
  const core = <small>Core · {observed(s.observed_at)}{coreStale && " · Данные устарели"}</small>
  return <>
    <Area title={`${titles[s.role] || s.role} · ${s.cert_cn}`} action={container && canReadLogs(container, host) && <LogLink container={container} />}>
      <Facts rows={{
        "Сервер": bound ? <More to={link(`servers/${s.host_id}`, { tab: null })}>{host.name || s.host_id}</More>
          : s.host_id ? "Привязка не подтверждена" : "Нет привязки",
        "Процесс": <Indicator signal={s.process} stale={unavailable} />,
        "Heartbeat": <Indicator signal={s.heartbeat} stale={coreStale} />,
        "Успешный запрос к Core": <Indicator signal={s.request} stale={coreStale} success="Успешно" />,
        "Внешняя проверка": <Indicator signal={s.external} stale={unavailable || !!s.external_stale} />,
        "Версия": <>{s.version || "—"}{core}</>,
        "Время работы": <>{fmtUptime(s.uptime_sec)}{core}</>,
        "Сертификат до": <>{deadline(s.cert_not_after)}{core}</>,
        ...(container && { "Контейнер": <More to={link(`servers/${s.host_id}/containers/${container.id}`)}>{container.fields.name || container.container}</More> }),
      }} />
      {bound && <QueryStatus query={containers} />}
      {s.check_id && <>
        <QueryStatus query={checks} />
        <More to={link("checks", { check_id: s.check_id })}>{check ? `${check.kind.toUpperCase()} · ${check.name}` : s.check_id}</More>
        <small>Доступность за 30 дней: {percent(s.availability)} · Покрытие: {percent(s.coverage)}</small>
      </>}
    </Area>
    {bound && <Area title="Инциденты сервера">
      <QueryStatus query={incidents} />
      {incidents.data && <IncidentList rows={incidents.data.items} />}
    </Area>}
  </>
}

function Certificates({ names }: { names: Map<string, string> }) {
  const { link } = useMonitorFilters()
  const query = useMonitorList<Certificate>("certificates")
  const unavailable = !useMonitorOnline() || query.isError || query.isPaused
  const rows = query.data?.items
  return <Card className="m-area">
    <QueryStatus query={{ ...query, data: rows }} />
    {query.data?.stale && <small>Данные Core устарели</small>}
    <div className="m-list">
      {rows && !rows.length && <Empty>Нет сертификатов</Empty>}
      {rows?.map(c => {
        const host = names.get(c.host_id) || c.host_id
        const label = c.id === `collector:${c.host_id}` ? "Collector" : c.id.replace(/^cert:/, "")
        const row = <>
          <span className="m-chip"><ShieldCheck /></span>
          <div><b>{label}</b><small>{host}</small></div>
          <span className="m-issuer">{c.issuer}</span>
          <span>{deadline(c.expires_at)}<small>до истечения</small></span>
          <Indicator signal={c.signal} stale={unavailable || c.stale} />
        </>
        return validId(c.host_id) ? <Link key={c.id} className="m-line m-cert" to={link(`servers/${c.host_id}`, { tab: null })}>{row}<ChevronRight size={16} /></Link>
          : <div key={c.id} className="m-line m-cert">{row}</div>
      })}
    </div>
  </Card>
}
