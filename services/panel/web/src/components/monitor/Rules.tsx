import { useState, type ReactElement } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Switch } from "@/components/ui/switch"
import { monitorRequest, qs } from "@/lib/api"
import { describeError, MonitorError } from "@/lib/errors"
import { currentItems, observed, useMonitor, useMonitorAction, useMonitorList, useMonitorOnline, type Page } from "@/lib/monitor"
import { Empty, queryMessage, QueryStatus } from "./Shared"

type Rule = { id: string; enabled: boolean; revision: number } &
  ({ threshold: number; delay_sec: number } | { threshold_sec: number })
type Draft = { base: Rule; enabled: boolean; threshold: string; delay: string }
type Limits = { title: string; max?: number; unit?: string; minDelay?: number }
const rules: Record<string, Limits> = {
  cpu: { title: "CPU", max: 99, unit: "%", minDelay: 0 },
  memory: { title: "Оперативная память", max: 99, unit: "%", minDelay: 0 },
  disk: { title: "Диск", max: 99, unit: "%", minDelay: 0 },
  silence: { title: "Нет связи с Collector", minDelay: 1 },
  unhealthy: { title: "Контейнер unhealthy", minDelay: 1 },
  restarts: { title: "Перезапуски контейнера", max: 100, unit: "раз", minDelay: 1 },
  certificate: { title: "Срок сертификата", max: 8760, unit: "ч" },
  collector_cert: { title: "Срок сертификата Collector", max: 167, unit: "ч" },
  exit: { title: "Неожиданный выход контейнера" },
  oom: { title: "Нехватка памяти (OOM)" },
  renewal: { title: "Ошибка продления сертификата" },
  third_party: { title: "Сторонние контейнеры" },
  "core-watch": { title: "Core → Monitor", max: 86400, unit: "с" },
}

function draft(base: Rule): Draft {
  return { base, enabled: base.enabled, threshold: String("threshold_sec" in base ? base.threshold_sec : base.threshold),
    delay: String("delay_sec" in base ? base.delay_sec : 0) }
}

function payload({ base, enabled, threshold, delay }: Draft): Rule {
  const { id, revision } = base
  return "threshold_sec" in base ? { id, revision, enabled, threshold_sec: +threshold }
    : { id, revision, enabled, threshold: +threshold, delay_sec: +delay }
}

export function Rules({ onClose }: { onClose: () => void }): ReactElement {
  const client = useQueryClient()
  const query = useMonitorList<Rule>("rules")
  const current = currentItems(query, useMonitorOnline())
  const [edits, setEdits] = useState<Record<string, Draft>>({})
  const [error, setError] = useState("")
  const [conflict, setConflict] = useState("")
  const [audit, showAudit] = useState(false)
  const { busy, run } = useMonitorAction()
  const changes = Object.values(edits)
  const outdated = (edit: Draft) => edit.base.id === conflict || query.data?.items.find(r => r.id === edit.base.id)?.revision !== edit.base.revision
  const blocked = busy || !current || !changes.length || changes.some(outdated)
  const message = queryMessage(query)
  function reset(id: string) {
    setEdits(old => {
      const next = { ...old }
      delete next[id]
      return next
    })
    if (conflict === id) setConflict("")
  }
  function edit(value: Draft) {
    const original = draft(value.base)
    if (original.enabled === value.enabled && original.threshold === value.threshold && original.delay === value.delay) reset(value.base.id)
    else setEdits({ ...edits, [value.base.id]: value })
  }
  function save() {
    if (blocked) return
    setError("")
    let active = ""
    void run(async signal => {
      for (const change of changes) {
        active = change.base.id
        const row = await monitorRequest<Rule>("PUT", "rules", payload(change), signal)
        signal.throwIfAborted()
        if (row.id !== active || row.revision < change.base.revision) throw new MonitorError(502, "bad_reply")
        reset(active)
      }
      void client.invalidateQueries({ queryKey: ["monitor"] })
      toast.success("Правила оповещений сохранены")
      onClose()
    }, e => {
      if (e instanceof MonitorError && e.status === 409) setConflict(active)
      else setError(describeError(e))
      void client.invalidateQueries({ queryKey: ["monitor"] })
    })
  }
  return <Dialog open onOpenChange={v => { if (!v) onClose() }}>
    <DialogContent className="m-dialog m-rules">
      <DialogHeader><DialogTitle>Оповещения</DialogTitle>
        <DialogDescription>Правила уведомлений в Telegram</DialogDescription></DialogHeader>
      {message ? <div role="alert" className="text-warning">{message}</div> : <QueryStatus query={query} />}
      {query.data && !query.data.items.length && <Empty>Нет правил</Empty>}
      {query.data && !!query.data.items.length && <form className="m-fields" onSubmit={e => { e.preventDefault(); save() }}>
        {query.data.items.map(rule => {
          const { id } = rule
          const config = rules[id]
          if (!config) return <small key={id}>{id} · Не поддерживается</small>
          const { title, max, unit, minDelay } = config
          const value = edits[id] ?? draft(rule)
          return <fieldset className="m-rule" key={id} disabled={busy}>
            <div className="m-between"><b>{title}</b><div className="m-inline">
              <small>{value.enabled ? "Включено" : "Отключено"}</small>
              <Switch aria-label={title} checked={value.enabled} onCheckedChange={enabled => edit({ ...value, enabled })} />
            </div></div>
            <div className="m-actions">
              {max != null && <label className="m-inline">{unit === "%" ? "Выше" : unit === "ч" ? "Менее" : "Порог"}
                <Input type="number" aria-label={`Порог · ${title}`} min={1} max={max} required value={value.threshold}
                  onChange={e => edit({ ...value, threshold: e.target.value })} />{unit}</label>}
              {minDelay != null && <label className="m-inline">{id === "restarts" ? "За" : "Длительность"}
                <Input type="number" aria-label={`Длительность · ${title}`} min={minDelay} max={86400} required value={value.delay}
                  onChange={e => edit({ ...value, delay: e.target.value })} />с</label>}
            </div>
            {!busy && outdated(value) && <div role="alert" className="text-warning">Правило изменилось. Проверьте новую версию.
              <Button type="button" size="sm" variant="outline" aria-label={`Загрузить актуальное правило · ${title}`}
                disabled={!current || rule.revision === value.base.revision} onClick={() => reset(id)}>Загрузить актуальное правило</Button>
            </div>}
          </fieldset>
        })}
        {error && !message && <div role="alert" className="text-warning">{error}</div>}
        <div className="m-between">
          <Button type="button" variant="outline" aria-expanded={audit} onClick={() => showAudit(!audit)}>Аудит</Button>
          <Button disabled={blocked}>Сохранить правила</Button>
        </div>
      </form>}
      {audit && !message && <Audit />}
    </DialogContent>
  </Dialog>
}

type Event = { id: string; action: string; target: string; actor: string; outcome: string; at: string }

function Audit() {
  const [cursor, setCursor] = useState("")
  const query = useMonitor<Page<Event>>("audit" + qs({ cursor }))
  const events = query.data?.items.filter(item => item.action === "rule" || item.action === "watch_rule")
  return <>
    <b>Аудит правил</b>
    {query.error ? <div role="alert">{queryMessage(query)}</div> : <QueryStatus query={query} />}
    {events?.map(event => <div key={event.id}>
      {event.actor} · {event.action === "watch_rule" ? rules["core-watch"].title : rules[event.target]?.title || event.target || "Правило"} · {event.outcome === "ok" ? "Сохранено" : "Отказ"}
      <small>{observed(event.at)}</small>
    </div>)}
    {events && !events.length && <small>На этой странице нет изменений правил</small>}
    <div className="m-between">
      {cursor && <Button variant="ghost" onClick={() => setCursor("")}>К последним</Button>}
      {query.data?.next_cursor && <Button variant="ghost" onClick={() => setCursor(query.data!.next_cursor)}>Ранее</Button>}
    </div>
  </>
}
