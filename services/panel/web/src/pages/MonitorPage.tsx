import { useEffect, useState, type ReactElement } from "react"
import { onlineManager, useQueryClient } from "@tanstack/react-query"
import { Bell, RefreshCw } from "lucide-react"
import { Navigate, Route, Routes, useLocation, useNavigate } from "react-router"
import { toast } from "sonner"
import { PageHeader } from "@/components/layout/PageHeader"
import { Overview } from "@/components/monitor/Overview"
import { Checks } from "@/components/monitor/Checks"
import { Rules } from "@/components/monitor/Rules"
import { Incidents } from "@/components/monitor/Incidents"
import { Logs } from "@/components/monitor/Logs"
import { Servers } from "@/components/monitor/Servers"
import { ContainerDetails } from "@/components/monitor/ContainerDetails"
import { Services } from "@/components/monitor/Services"
import { MonitorAlert, MonitorStatus, Pick, queryMessage, Segments } from "@/components/monitor/Shared"
import { Button } from "@/components/ui/button"
import { monitorSearch, moscow, periods, statusText, useMonitor, useMonitorFilters, useMonitorOnline, useVisible, type OverviewData } from "@/lib/monitor"
import { useMe } from "@/lib/session"
import { PlaceholderPage } from "./PlaceholderPage"
import "@/components/monitor/monitor.css"
import "@/components/monitor/infrastructure.css"
import "@/components/monitor/operations.css"

const pages = { home: "Обзор", servers: "Серверы", services: "Сервисы", checks: "Проверки", incidents: "Инциденты", logs: "Журналы" }

export function MonitorPage(): ReactElement {
  const me = useMe()
  const { pathname, search } = useLocation()
  if (!me.data?.monitor_enabled) return <PlaceholderPage title="Страница не найдена" />
  const safe = monitorSearch(search)
  if (safe !== search) return <Navigate to={pathname + safe} replace />
  const section = pathname.split("/")[2] || "home"
  if (!Object.hasOwn(pages, section)) return <PlaceholderPage title="Страница не найдена" />
  return <Monitor section={section} />
}

function Health({ data }: { data: OverviewData }) {
  const offline = data.registry?.status === "down"
  const coreTime = data.core_observed_at && `${moscow(data.core_observed_at)} МСК`
  return <div className="m-health text-warning">
    {offline && <div>Реестр недоступен</div>}
    {data.stale && <div>Core: {statusText(data.core.status)} · {coreTime
      ? `${offline && data.core.status === "up" ? "последние данные" : "данные устарели"}, ${coreTime}` : "нет данных"}</div>}
    {Object.entries(data.storage ?? {}).map(([key, { signal }]) => signal.status !== "up" &&
      <div key={key}>Хранилище {key === "metrics" ? "метрик" : "журналов"}: {signal.status === "warning" ? "отклоняет записи" : "недоступно"}</div>)}
    {data.history_gap && <div>Пропуск в истории · {moscow(data.history_gap)} МСК</div>}
    {!!data.lost_transitions && <div>Потерянные события: {data.lost_transitions}</div>}
    {!!data.probe_history_losses && <div>Потери истории проверок: {data.probe_history_losses}</div>}
  </div>
}

function Monitor({ section }: { section: string }) {
  const { link, range, change } = useMonitorFilters()
  const navigate = useNavigate()
  const client = useQueryClient()
  const visible = useVisible()
  const online = useMonitorOnline()
  const summary = useMonitor<OverviewData>("overview")
  const paused = !visible || !online || summary.isPaused
  const [alerts, setAlerts] = useState(false)
  const [busy, setBusy] = useState(false)
  useEffect(() => {
    if (!visible) void client.cancelQueries({ queryKey: ["monitor"] })
  }, [client, visible])
  const go = (key: string) => navigate(link(key === "home" ? "" : key))
  const refresh = async () => {
    setBusy(true)
    try {
      const filters = { queryKey: ["monitor"], type: "active" } as const
      await client.refetchQueries(filters, { cancelRefetch: false })
      const queries = client.getQueryCache().findAll(filters)
      if (onlineManager.isOnline() && client.getQueryData(["me"]) && queries.length &&
          queries.every(q => q.state.status === "success" && q.state.fetchStatus === "idle")) {
        toast.success("Данные обновлены")
      }
    } finally {
      setBusy(false)
    }
  }
  const time = summary.data && `${moscow(summary.data.observed_at, "clock")} МСК`
  return <div className="m-root">
    <PageHeader title="Мониторинг" description={<span className="m-live">
      <i className="m-dot" data-error={paused || summary.isError || !time} />
      {paused ? "Пауза" : time ? `${summary.error ? "Устарело" : "Обновлено в"} ${time}` : summary.error ? "Ошибка обновления" : "Загрузка…"}
    </span>} actions={<>
      {(section === "home" || section === "servers") && <Pick label="Период графиков" value={range}
        onChange={range => change({ range })} items={periods} className="w-auto rounded-full" />}
      <Button size="icon" variant="outline" aria-label="Обновить" title="Обновить" disabled={busy || paused} onClick={refresh}>
        <RefreshCw className={busy ? "animate-spin" : ""} />
      </Button>
      <Button variant="outline" aria-label="Оповещения" title="Оповещения" onClick={() => setAlerts(true)}>
        <Bell /><span>Оповещения</span>
      </Button>
    </>} />
    <div className="m-nav"><Segments label="Раздел мониторинга" value={section} onChange={go} items={pages} /></div>
    <div className="m-mobile-nav"><Pick label="Раздел мониторинга" value={section} onChange={go} items={pages} /></div>
    <div className="m-stack">
      <MonitorStatus summary={summary} />
      {summary.data && !paused && !summary.isError && <Health data={summary.data} />}
      <MonitorAlert value={queryMessage(summary)}>
        <Routes>
          <Route index element={<Overview data={paused || summary.isError ? undefined : summary.data} />} />
          <Route path="servers" element={<Servers />} />
          <Route path="servers/:id" element={<Servers />} />
          <Route path="servers/containers" element={<Servers />} />
          <Route path="servers/:id/containers/:containerId" element={<ContainerDetails />} />
          <Route path="services" element={<Services />} />
          <Route path="services/:id" element={<Services />} />
          <Route path="services/certificates" element={<Services />} />
          <Route path="checks" element={<Checks />} />
          <Route path="incidents" element={<Incidents />} />
          <Route path="incidents/:id" element={<Incidents />} />
          <Route path="logs" element={<Logs />} />
          <Route path="*" element={<PlaceholderPage title="Страница не найдена" />} />
        </Routes>
      </MonitorAlert>
    </div>
    {alerts && <Rules onClose={() => setAlerts(false)} />}
  </div>
}
