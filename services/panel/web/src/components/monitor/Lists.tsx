import { useParams } from "react-router"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { qs } from "@/lib/api"
import { currentItems, statusText, useMonitor, useMonitorFilters, useMonitorList, useMonitorOnline, type Check, type Host, type Incident, type Page } from "@/lib/monitor"
import { Area, Availability, Empty, IncidentList, More, QueryStatus } from "./Shared"
import { Traffic } from "./Traffic"

export function Hosts() {
  const { id } = useParams()
  const { link } = useMonitorFilters()
  const hosts = useMonitorList<Host>("hosts" + qs({ host_id: id }))
  const stale = !currentItems(hosts, useMonitorOnline())
  const rows = hosts.data?.items
  return <>
    <Area title="Серверы" action={<More to={link("servers/containers", { host_id: id ?? null })}>Контейнеры</More>}>
      <QueryStatus query={hosts} />
      {rows?.map(host => <div key={host.id} className="m-between">
        <More to={id ? link("servers") : link(`servers/${host.id}`)}>{host.name}</More>
        <span>Collector · {stale ? "Данные устарели" : statusText(host.collector.status)}</span>
      </div>)}
      {!rows?.length && hosts.data && <Empty>Серверы не найдены</Empty>}
    </Area>
    {id && rows?.length === 1 && <Traffic hosts={rows} stale={stale} />}
  </>
}

export function Containers() {
  const { params, link } = useMonitorFilters()
  const containers = useMonitorList<{ id: string; host_id: string; fields: Record<string, string>; stale: boolean }>(
    "containers" + qs({ host_id: params.get("host_id") }))
  return <Area title="Контейнеры" action={<More to={link("servers")}>Все серверы</More>}>
    <QueryStatus query={containers} />
    {containers.data?.items.map(c => <div className="m-between" key={c.id}>
      <More to={link(`servers/${c.host_id}`)}>{c.fields.name}</More>
      <span>{c.stale ? "Данные устарели" : statusText(c.fields.state)}</span>
    </div>)}
    {containers.data && !containers.data.items.length && <Empty>Нет контейнеров</Empty>}
  </Area>
}

export function Services() {
  const services = useMonitorList<{ id: string; role: string; cert_cn: string; version: string; stale: boolean }>("services")
  return <Area title="Сервисы">
    <QueryStatus query={services} />
    {services.data?.items.map(s => <div className="m-between" key={s.id}>
      <b>{s.role} · {s.cert_cn}</b><span>{s.version} {s.stale && "Данные устарели"}</span>
    </div>)}
    {services.data && !services.data.items.length && <Empty>Нет данных о сервисах</Empty>}
  </Area>
}

export function CheckList() {
  const { params, link } = useMonitorFilters()
  const checks = useMonitorList<Check>("checks")
  const stale = !currentItems(checks, useMonitorOnline())
  const id = params.get("check_id")
  return <Area title="Проверки за 30 дней" action={id && <More to={link("checks", { check_id: null })}>Все проверки</More>}>
    <QueryStatus query={checks} />
    {checks.data && <Availability rows={checks.data.items.filter(c => !id || c.id === id)} stale={stale} />}
  </Area>
}

export function Incidents() {
  const { params, link } = useMonitorFilters()
  const { id } = useParams()
  const filters = Object.fromEntries(["status", "host_id", "check_id", "from", "to"].map(k => [k, params.get(k)]))
  const list = useMonitor<Page<Incident>>("incidents" + qs(filters), !id)
  const one = useMonitor<Incident>(`incidents/${id}`, !!id)
  return <Area title={filters.status === "active" ? "Активные инциденты" : "Инциденты"}
    action={<More to={link("incidents", { status: null, host_id: null, check_id: null, from: null, to: null })}>Все инциденты</More>}>
    {id ? <>
      {one.error && <div role="alert">{one.error.message}</div>}
      {one.isPending && "Загрузка…"}
      {one.data && <><b>{one.data.problem.text}</b><span>{one.data.source} · {one.data.object}</span></>}
    </> : <>
      <QueryStatus query={list} />
      {list.data && <IncidentList rows={list.data.items} />}
    </>}
  </Area>
}

export function LogHosts() {
  const hosts = useMonitorList<Host>("hosts")
  const allowed = hosts.data?.items.filter(h => h.logs_allowed)
  return <Area title="Серверы с доступом к журналам">
    <QueryStatus query={hosts} />
    {allowed?.map(h => <div key={h.id}>{h.name}</div>)}
    {allowed && !allowed.length && <Empty>Нет доступных журналов</Empty>}
  </Area>
}

export function Alerts({ onClose }: { onClose: () => void }) {
  const rules = useMonitorList<{ id: string; enabled: boolean }>("rules")
  return <Dialog open onOpenChange={open => { if (!open) onClose() }}>
    <DialogContent className="m-dialog">
      <DialogHeader><DialogTitle>Оповещения</DialogTitle><DialogDescription>Правила уведомлений в Telegram</DialogDescription></DialogHeader>
      <QueryStatus query={rules} />
      {rules.data?.items.map(rule => <div className="m-between" key={rule.id}>
        <b>{rule.id}</b><span>{rule.enabled ? "Включено" : "Отключено"}</span>
      </div>)}
      {rules.data && !rules.data.items.length && <Empty>Нет правил</Empty>}
    </DialogContent>
  </Dialog>
}
