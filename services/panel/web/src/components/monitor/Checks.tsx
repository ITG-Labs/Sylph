import { useState, type ReactElement } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { Plus, Settings2, Trash2 } from "lucide-react"
import { toast } from "sonner"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Switch } from "@/components/ui/switch"
import { monitorRequest } from "@/lib/api"
import { describeError, MonitorError } from "@/lib/errors"
import { currentItems, observed, statusText, useMonitorAction, useMonitorFilters, useMonitorList, useMonitorOnline, type Check, type Probe } from "@/lib/monitor"
import { number } from "./Graph"
import { Area, Beats, Empty, More, QueryStatus } from "./Shared"

const initial: Probe = {
  name: "", kind: "https", target: "", expected: "200", enabled: true, interval_sec: 30, timeout_sec: 5, failures: 3, max_ms: 0,
}
const http = (kind: string) => kind === "http" || kind === "https"

function hostname(value: string) {
  const name = value.toLowerCase().replace(/\.$/, "")
  return name.length <= 253 && name.includes(".") && !/\.(localhost|internal|local|home\.arpa|onion|invalid)$/.test(name) &&
    /[a-z]/.test(name.split(".").at(-1)!) && name.split(".").every(label => /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(label))
}

function publicIP(value: string) {
  if (value.includes(":")) {
    try {
      const ip = new URL(`https://[${value}]`).hostname.slice(1, -1)
      return /^[23][\da-f]{3}:/.test(ip) && !/^(?:2001:(?:[\da-f]{1,2}|1[\da-f]{2}|db8|):|2002:|2620:4f:8000:|3fff:(?:[\da-f]{1,3}|):)/.test(ip)
    } catch {
      return false
    }
  }
  const parts = value.split(".")
  if (parts.length !== 4 || !parts.every(v => /^(?:0|[1-9]\d{0,2})$/.test(v) && +v < 256)) return false
  const [a, b] = parts.map(Number)
  return a > 0 && a < 224 && a !== 10 && a !== 127 && !(a === 100 && b >= 64 && b < 128) &&
    !(a === 172 && b >= 16 && b <= 31) && !/^(?:169\.254|192\.168|198\.1[89]|192\.0\.[02]|192\.31\.196|192\.52\.193|192\.88\.99|192\.175\.48|198\.51\.100|203\.0\.113)\./.test(value) &&
    value !== "168.63.129.16"
}

function validTarget(kind: string, value: string) {
  if (!value || [...value].length > 2048 || /[\s\\#\p{Cc}]/u.test(value)) return false
  if (http(kind)) {
    try {
      const url = new URL(value)
      if (!value.toLowerCase().startsWith(`${kind}://`) || url.protocol !== `${kind}:` || url.username || url.password) return false
      value = value.split(/[/?]/)[2]
      if (!value || value.includes("@")) return false
    } catch {
      return false
    }
  }
  if (kind === "dns") return hostname(value)
  if (kind !== "icmp") {
    const parts = value.match(/^(?:\[([\da-f:]+)\]|([^:]+)):(\d+)$/i)
    if (parts) {
      if (+parts[3] < 1 || +parts[3] > 65535) return false
      value = parts[1] || parts[2]
    } else if (kind === "tcp") return false
    else if (http(kind) && value.startsWith("[") && value.endsWith("]")) value = value.slice(1, -1)
  }
  return hostname(value) || publicIP(value)
}

export function Checks(): ReactElement {
  const { params, link } = useMonitorFilters()
  const checks = useMonitorList<Check>("checks")
  const online = useMonitorOnline()
  const live = currentItems(checks, online)
  const id = params.get("check_id")
  const [editing, edit] = useState<Check | "new">()
  const rows = checks.data?.items.filter(c => !id || c.id === id)
  return <>
    <div className="m-between">
      <span className="m-small">Проверяет Monitor · за 30 дней</span>
      {id && <More to={link("checks", { check_id: null })}>Все проверки</More>}
      <Button disabled={!online} onClick={() => edit("new")}><Plus />Добавить проверку</Button>
    </div>
    <QueryStatus query={checks} />
    {rows && !rows.length && <Empty>Нет проверок</Empty>}
    <div className="m-pair">{rows?.map(c => {
      const status = !live || c.stale ? "stale" : c.signal.status
      const measured = status === "up" || status === "down"
      return <button key={c.id} className="text-left m-summary" aria-label={`Изменить проверку ${c.name}`} disabled={!live} onClick={() => edit(c)}>
        <Area title={c.name} action={<Badge variant={status === "up" ? "success" : status === "down" ? "destructive" : "warning"}>
          {statusText(status)}{measured && c.last?.duration_ms != null && ` · ${c.last.duration_ms} мс`}
        </Badge>}>
          <small>{c.kind.toUpperCase()} · {c.target} · каждые {c.interval_sec} с</small>
          <Beats days={c.days} />
          <div className="m-between">
            <span>{c.availability == null ? "Нет измерений" : `Доступность ${number(c.availability * 100)}%`}
              <small>Покрытие {number(c.coverage * 100)}%</small></span><Settings2 size={16} />
          </div>
          <small>{observed(c.last?.at)}{c.last?.reason && ` · ${c.last.reason}`}</small>
        </Area>
      </button>
    })}</div>
    {editing && <CheckEditor check={editing === "new" ? undefined : editing} disabled={!online || (editing !== "new" && !live)}
      onClose={() => edit(undefined)} />}
  </>
}

function CheckEditor({ check, disabled, onClose }: { check?: Check; disabled: boolean; onClose: () => void }) {
  const client = useQueryClient()
  const { busy, run } = useMonitorAction()
  const [remove, confirm] = useState(false)
  const [error, setError] = useState("")
  const [draft, setDraft] = useState<Probe>(check ?? initial)
  const { name, kind, target, expected, enabled } = draft
  const [interval, setInterval] = useState(String(draft.interval_sec))
  const isHTTP = http(kind)
  const valid = validTarget(kind, target)
  const validExpectation = isHTTP ? /^[2-5]\d{2}$/.test(expected) : kind !== "dns" || publicIP(expected)
  const validName = !!name && name.trim() === name && [...name].length <= 60 && !/[\p{Cc}\u2028\u2029]/u.test(name)
  const blocked = disabled || busy || (!remove && (!valid || !validExpectation || !validName))
  function save(form: HTMLFormElement) {
    if (blocked) return
    const values = new FormData(form)
    const payload = { name, kind, target, expected, enabled, interval_sec: +interval, timeout_sec: Number(values.get("timeout")),
      failures: Number(values.get("failures")), max_ms: Number(values.get("latency")) }
    const changes = Object.fromEntries(Object.entries(payload).filter(([key, value]) => check?.[key as keyof Probe] !== value))
    setError("")
    void run(async signal => {
      if (!check) await monitorRequest("POST", "checks", payload, signal)
      else await monitorRequest(remove ? "DELETE" : "PATCH", `checks/${check.id}`, { revision: check.revision, ...(!remove && changes) }, signal)
      signal.throwIfAborted()
      void client.invalidateQueries({ queryKey: ["monitor"] })
      toast.success(remove ? "Проверка удалена" : check ? "Изменения сохранены" : "Проверка добавлена")
      onClose()
    }, e => {
      if (e instanceof MonitorError && e.status === 409) void client.invalidateQueries({ queryKey: ["monitor", "list", "checks"] })
      setError(describeError(e))
    })
  }
  return <Dialog open onOpenChange={v => { if (!v) onClose() }}>
    <DialogContent className="m-dialog m-enrollment">
      <DialogHeader><DialogTitle>{check?.name ?? "Новая проверка"}</DialogTitle>
        <DialogDescription>Выполняется с сервера Monitor</DialogDescription></DialogHeader>
      <form onSubmit={e => { e.preventDefault(); save(e.currentTarget) }} noValidate={remove}>
        <div className="m-fields" hidden={remove}>
          <label>Название<Input required value={name} onChange={e => setDraft({ ...draft, name: e.target.value })} /></label>
          <div className="m-fields-pair">
            <label>Тип проверки<select value={kind} onChange={e => {
              const next = e.target.value
              setDraft({ ...draft, kind: next, expected: http(next) ? "200" : "" })
            }}>
              {["https", "http", "tcp", "dns", "tls", "icmp"].map(k => <option key={k} value={k}>{k.toUpperCase()}</option>)}
            </select></label>
            <label>Интервал, с<Input type="number" min={15} max={9223372036} required value={interval} onChange={e => setInterval(e.target.value)} /></label>
          </div>
          <label>{isHTTP ? "URL" : kind === "tcp" ? "Хост и порт" : "Хост"}
            <Input required value={target} onChange={e => setDraft({ ...draft, target: e.target.value })} autoComplete="off"
              placeholder={isHTTP ? `${kind}://example.com` : kind === "tcp" ? "example.com:443" : "example.com"} /></label>
          <small>Только публичные адреса. Не указывайте пароли и токены.</small>
          {(isHTTP || kind === "dns") && <label>{isHTTP ? "Код ответа" : "Ожидаемый IP"}
            <Input type={isHTTP ? "number" : "text"} min={200} max={599} required value={expected}
              onChange={e => setDraft({ ...draft, expected: e.target.value })} /></label>}
          <div className="m-fields-pair">
            <label>Таймаут, с<Input name="timeout" type="number" min={1} max={Math.min(+interval - 1, 30)} required defaultValue={draft.timeout_sec} /></label>
            <label>Ошибок подряд<Input name="failures" type="number" min={1} max={10} required defaultValue={draft.failures} /></label>
          </div>
          <label>Порог задержки, мс (0 — отключён)<Input name="latency" type="number" min={0} max={9223372036854} required defaultValue={draft.max_ms} /></label>
          <div className="m-between">Проверка включена<Switch aria-label="Проверка включена" checked={enabled}
            onCheckedChange={enabled => setDraft({ ...draft, enabled })} /></div>
          {name && !validName && <small>Укажите название до 60 символов без пробелов по краям.</small>}
          {target && !valid && <small>Проверьте публичный адрес и формат цели.</small>}
          {expected && !validExpectation && <small>{isHTTP ? "Укажите код от 200 до 599." : "Укажите публичный IPv4 или IPv6."}</small>}
        </div>
        {remove && <p>Удалить проверку «{check?.name}» и её расписание?</p>}
        {error && <div role="alert" className="text-warning">{error}</div>}
        <div className="m-between">
          {check && <Button type="button" variant="ghost" disabled={busy} onClick={() => confirm(!remove)}>
            {!remove && <Trash2 />}{remove ? "Отмена" : "Удалить"}</Button>}
          <Button variant={remove ? "destructive" : "default"} disabled={blocked}>
            {remove ? "Подтвердить удаление" : check ? "Сохранить" : "Добавить"}</Button>
        </div>
      </form>
    </DialogContent>
  </Dialog>
}
