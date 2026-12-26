import { useQueryClient, type QueryClient } from "@tanstack/react-query"
import { ArrowDownLeft, ArrowUpRight } from "lucide-react"
import { chartWindow, readSeries, useMonitorFilters, useMonitorQuery, type Host, type Point } from "@/lib/monitor"
import { blue, Graph, number, violet } from "./Graph"
import { Area, Empty, QueryStatus } from "./Shared"

const directions = [
  { metric: "net_rx_bytes_per_second", label: "Входящий", color: blue, Icon: ArrowDownLeft },
  { metric: "net_tx_bytes_per_second", label: "Исходящий", color: violet, Icon: ArrowUpRight },
]
const mbps = (bytes: number) => bytes * 8 / 1e6

function current(hosts: Host[], metric: string) {
  let total = 0, measured = 0
  for (const host of hosts) {
    const samples = host.samples?.filter(s => !s.container && s.metric === metric)
    if (host.stale || !samples?.length) continue
    measured++
    for (const s of samples) total += s.value
  }
  return { measured, value: measured ? number(mbps(total)) : "—" }
}

async function traffic(client: QueryClient, ids: string[], window: ReturnType<typeof chartWindow>, signal: AbortSignal) {
  let stale = false, partial = false
  const series = []
  for (const { metric, label, color } of directions) {
    let count = 0
    const totals = new Map<number, Point>()
    for (const host_id of ids) {
      const page = await readSeries(client, { host_id, metric, ...window }, signal)
      stale ||= page.stale
      if (!page.items.length) partial = true
      for (const device of page.items) {
        count++
        for (const p of device.points) {
          const time = Date.parse(p.at)
          const sum = totals.get(time) ?? { at: p.at, min: 0, avg: 0, max: 0 }
          for (const key of ["min", "avg", "max"] as const) {
            sum[key] = sum[key] == null || p[key] == null ? null : sum[key] + mbps(p[key])
          }
          totals.set(time, sum)
        }
      }
    }
    series.push({ label, color, bounds: count > 1, points: [...totals.values()] })
  }
  return { series, stale, partial }
}

export function Traffic({ hosts, stale = false }: { hosts: Host[]; stale?: boolean }) {
  const { range } = useMonitorFilters()
  const ids = hosts.map(h => h.id)
  const client = useQueryClient()
  const query = useMonitorQuery(["traffic", ids, range], signal => traffic(client, ids, chartWindow(range), signal), !!ids.length)
  return <Area title="Сетевой трафик" action={<span className="m-small">Мбит/с</span>}>
    <div className="m-legend">{directions.map(({ metric, label, color, Icon }) => {
      const { value, measured } = current(stale ? [] : hosts, metric)
      return <span key={metric}><Icon color={color} size={17} />{label} <b>{value}</b>
        {!stale && measured < hosts.length && ` (${measured} из ${hosts.length})`}</span>
    })}</div>
    {!ids.length ? <Empty>Нет измерений</Empty> : <>
      <QueryStatus query={query} />
      {query.data?.partial && query.data.series.some(s => s.points.length) && <small>График только по серверам с измерениями</small>}
      {query.data && <Graph series={query.data.series} range={range} unit="Мбит/с" />}
    </>}
  </Area>
}
