import type { ReactElement } from "react"
import { Link, useParams } from "react-router"
import { Box, ChevronRight } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Card } from "@/components/ui/card"
import { qs } from "@/lib/api"
import { fmtBytes } from "@/lib/format"
import { canReadLogs, currentItems, observed, reading, statusText, useMonitor, useMonitorConnection, useMonitorFilters, useMonitorList, useMonitorOnline, validId, type Container, type Host } from "@/lib/monitor"
import { number } from "./Graph"
import { Back, Facts, LogLink, Metric } from "./Infrastructure"
import { Empty, QueryStatus } from "./Shared"

function bytes(value?: number, suffix = "") {
  return value == null ? "—" : fmtBytes(value) + suffix
}

function state(c: Container, stale: boolean) {
  if (stale) return "Данные устарели"
  const f = c.fields
  if (f.one_shot === "true" && f.state === "exited" && f.exit_code === "0") return "Успешно завершён"
  return statusText(f.state)
}

export function ContainerList({ hosts, hostId, search = "" }: { hosts: Host[]; hostId?: string; search?: string }) {
  const { link } = useMonitorFilters()
  const query = useMonitorList<Container>("containers" + qs({ host_id: hostId }))
  const live = currentItems(query, useMonitorOnline())
  const names = new Map(hosts.map(h => [h.id, h.name]))
  const rows = query.data?.items.filter(c => (!hostId || c.host_id === hostId) &&
    [c.fields.name, c.container, c.fields.project, c.fields.service, names.get(c.host_id)].join(" ").toLowerCase().includes(search))
  return <Card className="m-area">
    <QueryStatus query={query} />
    {rows && !rows.length && <Empty>Нет контейнеров</Empty>}
    <div className="m-list">{rows?.map(c => {
      const stale = !live || c.stale
      const cpu = reading(c.samples, "container_cpu_percent")
      return <Link key={c.id} className="m-line" to={link(`servers/${c.host_id}/containers/${c.id}`)}>
        <span className="m-chip"><Box /></span>
        <div><b>{c.fields.name || c.container}</b><small>{names.get(c.host_id) || c.host_id}</small>
          <small>{observed(c.observed_at)}</small></div>
        <span>{stale || cpu == null ? "—" : `${number(cpu)}%`}<small>CPU</small></span>
        <span>{stale ? "—" : bytes(reading(c.samples, "container_memory_bytes"))}<small>RAM</small></span>
        <span>{state(c, stale)}</span><ChevronRight size={16} />
      </Link>
    })}</div>
  </Card>
}

export function ContainerDetails(): ReactElement {
  const { id, containerId } = useParams()
  const { link } = useMonitorFilters()
  const online = useMonitorOnline()
  const connection = useMonitorConnection()
  const valid = validId(id) && validId(containerId)
  const query = useMonitor<Container>(`containers/${containerId}` + qs({ host_id: id }), valid, connection)
  const server = useMonitor<Host>(`hosts/${id}`, valid, connection)
  const c = query.data
  if (!valid || (c && (c.id !== containerId || c.host_id !== id))) return <Empty>Контейнер не найден</Empty>
  const host = server.data
  const stale = !online || query.isPaused || query.isError || query.isPlaceholderData || c?.stale
  const authorized = !stale && !server.isError && !server.isPaused && !server.isPlaceholderData && c && canReadLogs(c, host)
  return <>
    <div className="m-between">
      <Back to={link(`servers/${id}`, { tab: "containers" })}>{host?.name ?? "Контейнеры сервера"}</Back>
      {authorized && <LogLink container={c} />}
    </div>
    <QueryStatus query={server} />
    <QueryStatus query={query} />
    {c && <DockerCard container={c} stale={!!stale} authorized={!!authorized} />}
  </>
}

function DockerCard({ container: c, stale, authorized }: { container: Container; stale: boolean; authorized: boolean }) {
  const f = c.fields
  const sample = (metric: string) => stale ? undefined : reading(c.samples, `container_${metric}`)
  const yes = (v: string) => v === "true" ? "Да" : v === "false" ? "Нет" : "—"
  const rate = (key: string) => bytes(sample(`${key}_bytes_per_second`), "/с")
  return <>
    <Card className="m-area">
      <div className="m-between"><h2><Box size={18} />{f.name || c.container}</h2>
        <Badge variant={stale || f.health === "unhealthy" ? "warning" : "secondary"}>{state(c, stale)}</Badge></div>
      <small>Docker · {observed(c.observed_at)}</small>
      <Facts rows={{
        "Образ": f.image, "ID образа": f.image_id, Compose: f.project, "Сервис": f.service, "Docker ID": f.instance,
        "Время запуска": observed(f.started_at), Healthcheck: f.health, "Код выхода": f.exit_code,
        "Перезапуски": f.restarts, OOM: yes(f.oom), "Разовый запуск": yes(f.one_shot), "Доверенный": yes(f.trusted),
        "Сбор журналов": authorized ? "Включён" : f.logs === "eligible" ? "Нет доступа" : statusText(f.logs ?? "unknown"),
        "Лимит CPU, ядер": sample("cpu_limit_cores"), "Лимит памяти": bytes(sample("memory_limit_bytes")),
        "Память": bytes(sample("memory_bytes")), "Чтение / запись": `${rate("read")} / ${rate("write")}`,
        "Сеть RX / TX": `${rate("rx")} / ${rate("tx")}`,
      }} />
    </Card>
    <div className="m-pair">
      <Metric host={c.host_id} container={c.container} title="CPU" metric="container_cpu_percent" value={sample("cpu_percent")} />
      <Metric host={c.host_id} container={c.container} title="Память" metric="container_memory_bytes" unit="МиБ" divisor={1024 ** 2} value={sample("memory_bytes")} />
    </div>
  </>
}
