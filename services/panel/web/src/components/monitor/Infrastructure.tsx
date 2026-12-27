import { useQueryClient } from "@tanstack/react-query"
import type { ReactNode } from "react"
import { Link } from "react-router"
import { ArrowLeft, FileText } from "lucide-react"
import { Button } from "@/components/ui/button"
import { chartWindow, readSeries, useMonitorFilters, useMonitorOnline, useMonitorQuery, type Container, type Series } from "@/lib/monitor"
import { Graph, number } from "./Graph"
import { Area, QueryStatus } from "./Shared"

export function Back({ to, children }: { to: string; children: ReactNode }) {
  return <Button asChild variant="ghost" className="m-back"><Link to={to}><ArrowLeft />{children}</Link></Button>
}

export function LogLink({ container }: { container: Container }) {
  const { link } = useMonitorFilters()
  return <Button asChild><Link to={link("logs", { host_id: container.host_id, service: container.fields.service })}>
    <FileText />Открыть журнал
  </Link></Button>
}

export function Facts({ rows }: { rows: Record<string, ReactNode> }) {
  return <dl className="m-facts">{Object.entries(rows).map(([label, value]) =>
    <div key={label}><dt>{label}</dt><dd>{value ?? "—"}</dd></div>)}</dl>
}

type MetricProps = {
  host: string; container?: string; title: string; metric: string; value?: number; unit?: string; divisor?: number
}

export function Metric({ host, container, title, metric, value, unit = "%", divisor = 1 }: MetricProps) {
  const { range } = useMonitorFilters()
  const online = useMonitorOnline()
  const client = useQueryClient()
  const disk = metric === "disk_reads_per_second"
  const query = useMonitorQuery(["metric", host, container ?? "", metric, range, divisor], async signal => {
    const filter = { host_id: host, container, ...chartWindow(range) }
    const series: Series[] = []
    let stale = false
    for (const key of disk ? [metric, "disk_writes_per_second"] : [metric]) {
      const page = await readSeries(client, { ...filter, metric: key }, signal)
      stale ||= page.stale
      for (const item of page.items) {
        const label = disk ? `${key === metric ? "Чтение" : "Запись"} · ${item.label}` : title
        const points = divisor === 1 ? item.points : item.points.map(({ at, min, avg, max }) => ({
          at, min: min == null ? null : min / divisor, avg: avg == null ? null : avg / divisor, max: max == null ? null : max / divisor,
        }))
        series.push({ label, points })
      }
    }
    return { stale, series }
  })
  return <Area title={title} action={<b className="text-primary">{value == null ? unit : `${number(value / divisor)}${unit === "%" ? "" : " "}${unit}`}</b>}>
    <QueryStatus query={query} />
    {!online && query.data && !query.isPaused && <small>Данные устарели</small>}
    {query.data && <Graph series={query.data.series} range={range} unit={unit} />}
  </Area>
}
