import { Link } from "react-router"
import { Box, Globe2, Server, TriangleAlert } from "lucide-react"
import { StatTile } from "@/components/common/StatTile"
import { currentItems, useMonitor, useMonitorFilters, useMonitorList, useMonitorOnline, type Check, type Host, type Incident, type OverviewData, type Page } from "@/lib/monitor"
import { Area, Availability, Bar, Empty, Flag, IncidentList, More, Pick, QueryStatus } from "./Shared"
import { Traffic } from "./Traffic"

const metrics = { cpu: "cpu_percent", ram: "memory_used_percent", disk: "disk_used_percent" }

function Top({ hosts }: { hosts: Host[] }) {
  const { params, link, change } = useMonitorFilters()
  const selected = params.get("resource")
  const resource = selected === "ram" || selected === "disk" ? selected : "cpu"
  const top = hosts.flatMap(host => {
    const samples = host.samples?.filter(s => !s.container && s.metric === metrics[resource])
    if (host.stale || !samples?.length) return []
    return [{ host, value: Math.max(...samples.map(s => s.value)) }]
  }).sort((a, b) => b.value - a.value).slice(0, 5)
  return <Area title="Нагрузка" action={<Pick value={resource} label="Ресурс" className="h-8 w-24 rounded-full"
    onChange={resource => change({ resource })} items={{ cpu: "CPU", ram: "RAM", disk: "Диск" }} />}>
    <div className="m-top">
      {!top.length && <Empty>Нет измерений</Empty>}
      {top.map(({ host, value }) => <Link className="m-host" to={link(`servers/${host.id}`)} key={host.id}>
        <Flag location={host.location} /><span title={host.name}>{host.name}</span><Bar value={value} memory={resource === "ram"} />
      </Link>)}
    </div>
    <More to={link("servers")}>Все серверы</More>
  </Area>
}

function Tiles({ data, hosts, checks }: { data: OverviewData; hosts?: Host[]; checks?: Check[] }) {
  const { link } = useMonitorFilters()
  const fresh = hosts?.filter(h => !h.stale && h.collector.status === "up").length
  const passed = checks?.filter(c => !c.stale && c.signal.status === "up").length
  const tiles = [
    { label: "Серверы", value: data.hosts, hint: fresh == null ? "В реестре" : fresh && fresh === data.hosts ? "Все на связи" : `На связи: ${fresh}`,
      Icon: Server, tone: "violet", to: link("servers"), warn: fresh == null || fresh < (data.hosts ?? 0) },
    { label: "Контейнеры", value: data.containers, hint: "В инвентаре", Icon: Box, tone: "teal", to: link("servers/containers", { host_id: null }), warn: false },
    { label: "Проверки", value: data.checks, hint: passed == null ? "Всего" : `Успешные: ${passed}`,
      Icon: Globe2, tone: "green", to: link("checks", { check_id: null }), warn: !checks || checks.some(c => c.stale || c.signal.status === "down") },
    { label: "Инциденты", value: data.active_incidents, hint: "Активные", Icon: TriangleAlert, tone: "blue",
      to: link("incidents", { status: "active", from: null, to: null, host_id: null, check_id: null }), warn: !!data.active_incidents },
  ] as const
  return <div className="m-tiles">{tiles.map(({ label, value, hint, Icon, tone, to, warn }) =>
    <Link to={to} key={label} className={value == null || warn ? "m-warn" : ""}>
      <StatTile label={label} value={value ?? "—"} hint={<><i className="m-dot" />{value == null ? "Нет данных" : hint}</>} icon={<Icon />} tone={tone} />
    </Link>)}</div>
}

export function Overview({ data }: { data?: OverviewData }) {
  const { link } = useMonitorFilters()
  const hosts = useMonitorList<Host>("hosts")
  const incidents = useMonitor<Page<Incident>>("incidents")
  const checks = useMonitorList<Check>("checks")
  const online = useMonitorOnline()
  const currentHosts = currentItems(hosts, online)
  const currentChecks = currentItems(checks, online)
  const stale = hosts.data?.items.filter(h => h.stale && h.observed_at).length
  return <>
    {data && <Tiles data={data} hosts={currentHosts} checks={currentChecks} />}
    <QueryStatus query={hosts} />
    {!!stale && <small>Данные устарели: {stale} из {hosts.data?.items.length} серверов</small>}
    {hosts.data && <div className="m-split"><Traffic hosts={hosts.data.items} stale={!currentHosts} /><Top hosts={currentHosts ?? []} /></div>}
    <Area title="Последние инциденты" action={<More to={link("incidents", { status: null, from: null, to: null, host_id: null, check_id: null })}>Все инциденты</More>}>
      <QueryStatus query={incidents} />
      {incidents.data && <IncidentList rows={incidents.data.items.slice(0, 3)} hosts={hosts.data?.items} />}
    </Area>
    <Area title="Доступность сервисов" action={<More to={link("services")}>Все сервисы</More>}>
      <small>Внешние проверки за 30 дней · МСК</small>
      <QueryStatus query={checks} />
      {checks.data && <Availability rows={checks.data.items} stale={!currentChecks} />}
    </Area>
  </>
}
