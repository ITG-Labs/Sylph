import { useEffect, useRef, useState } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Switch } from "@/components/ui/switch"
import { monitorRequest } from "@/lib/api"
import { describeError } from "@/lib/errors"
import { currentItems, roles, useMonitorList, useMonitorOnline, type Check, type Host } from "@/lib/monitor"
import { Enrollment } from "./Enrollment"
import { Area, queryMessage } from "./Shared"

const actions = { edit: "Изменить сервер", bind: "Привязать роль", unbind: "Отвязать роль", revoke: "Отозвать доступ" }
const submitLabels = { edit: "Сохранить", bind: "Подтвердить привязку", unbind: "Подтвердить отвязку", revoke: "Подтвердить отзыв" }
type Edit = { action: keyof typeof actions; role?: string; cn?: string }

export function HostActions({ host, disabled }: { host: Host; disabled: boolean }) {
  const [dialog, open] = useState<Edit | "enroll">()
  const close = () => open(undefined)
  return <Area title="Управление сервером">
    <small>UUID: {host.id} · Поколение {host.generation} · Журналы: {disabled ? "нет данных" : host.logs_allowed ? "разрешены" : "отключены"}</small>
    {host.bindings?.map(({ role, cn }) => <div key={`${role}:${cn}`} className="m-between">
      <span>{role} · CN: {cn}</span>
      <Button size="sm" variant="outline" disabled={disabled} onClick={() => open({ action: "unbind", role, cn })}>Отвязать роль</Button>
    </div>)}
    <div className="m-actions">
      <Button variant="outline" disabled={disabled} onClick={() => open({ action: "edit" })}>Изменить сервер</Button>
      <Button variant="outline" disabled={disabled} onClick={() => open({ action: "bind" })}>Привязать роль</Button>
      <Button variant="outline" disabled={disabled} onClick={() => open("enroll")}>Повторная регистрация</Button>
      {host.status !== "revoked" && <Button variant="destructive" disabled={disabled} onClick={() => open({ action: "revoke" })}>Отозвать доступ</Button>}
    </div>
    {dialog === "enroll" ? <Enrollment hostId={host.id} onClose={close} /> :
      dialog && <HostDialog host={host} disabled={disabled} edit={dialog} onClose={close} />}
  </Area>
}

function HostDialog({ host, disabled, edit, onClose }: { host: Host; disabled: boolean; edit: Edit; onClose: () => void }) {
  const { action } = edit
  const client = useQueryClient()
  const [newName, setName] = useState<string>()
  const [permission, setLogs] = useState<boolean>()
  const name = newName ?? host.name
  const logs = permission ?? host.logs_allowed
  const [role, setRole] = useState(edit.role ?? "")
  const [cn, setCN] = useState(edit.cn ?? "")
  const [check, setCheck] = useState("")
  const checks = useMonitorList<Check>("checks", action === "bind")
  const choices = currentItems(checks, useMonitorOnline())
  const [error, setError] = useState("")
  const [busy, setBusy] = useState(false)
  const request = useRef<AbortController | null>(null)
  useEffect(() => () => request.current?.abort(), [])
  const changes = {
    name: name.trim() === host.name ? undefined : name.trim(),
    logs_allowed: logs === host.logs_allowed ? undefined : logs,
  }
  const invalid = action === "edit" ? !name.trim() || (!changes.name && changes.logs_allowed == null)
    : action === "bind" && (!role || !cn.trim() || (!!check && !choices?.some(c => c.id === check)))

  async function save() {
    if (busy || disabled || invalid) return
    const controller = new AbortController()
    request.current = controller
    const { signal } = controller
    setBusy(true)
    setError("")
    try {
      if (action === "revoke") await monitorRequest("POST", `hosts/${host.id}/revoke`, undefined, signal)
      else await monitorRequest("PATCH", `hosts/${host.id}`, action === "edit" ? changes : {
        role, cn: cn.trim(), confirmed: true, check_id: check || undefined, unbind: action === "unbind" || undefined,
      }, signal)
      if (signal.aborted) return
      void client.invalidateQueries({ queryKey: ["monitor"] })
      toast.success(action === "revoke" ? "Доступ отозван" : "Изменения сохранены")
      onClose()
    } catch (e) {
      if (!signal.aborted) {
        setBusy(false)
        setError(describeError(e))
      }
    }
  }

  return <Dialog open onOpenChange={v => { if (!v) onClose() }}>
    <DialogContent className="m-dialog m-enrollment">
      <DialogHeader><DialogTitle>{actions[action]}</DialogTitle><DialogDescription>{host.name} · {host.id}</DialogDescription></DialogHeader>
      <form onSubmit={e => { e.preventDefault(); void save() }}>
        {action === "edit" && <>
          <label>Название сервера<Input value={name} onChange={e => setName(e.target.value)} maxLength={128} required /></label>
          <div className="m-between">Журналы приложений Sylph<Switch aria-label="Журналы приложений Sylph" checked={logs}
            onCheckedChange={v => setLogs(v === host.logs_allowed ? undefined : v)} /></div>
        </>}
        {action === "bind" && <>
          <label>Роль<select aria-label="Роль" required value={role} onChange={e => setRole(e.target.value)}>
            <option value="">Выбери роль</option>
            {roles.map(r => <option key={r} value={r}>{r}</option>)}
          </select></label>
          <label>CN сертификата<Input required value={cn} maxLength={128} onChange={e => setCN(e.target.value)} /></label>
          <label>Внешняя проверка<select value={check} disabled={!choices} onChange={e => setCheck(e.target.value)}>
            <option value="">Без проверки</option>
            {choices?.map(c => <option key={c.id} value={c.id}>{c.name} · {c.kind}</option>)}
          </select></label>
          {queryMessage(checks) && <p role="alert">{queryMessage(checks)}</p>}
          <p>Сверь роль и CN с установкой на этом сервере. Прежняя привязка будет заменена. «Без проверки» удалит связь с проверкой.</p>
        </>}
        {action === "unbind" && <p>Удалить привязку {role} · CN: {cn} и связь с проверкой?</p>}
        {action === "revoke" && <p>Collector потеряет доступ немедленно. Для подключения потребуется повторная регистрация. История сохранится.</p>}
        {(error || disabled) && <p role="alert" className="text-warning">{error || "Нет актуальных данных сервера."}</p>}
        <Button variant={action === "revoke" || action === "unbind" ? "destructive" : "default"}
          disabled={busy || disabled || invalid}>{submitLabels[action]}</Button>
      </form>
    </DialogContent>
  </Dialog>
}
