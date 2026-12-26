import { useEffect, useRef, useState, type ReactElement } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { useNavigate } from "react-router"
import { ShieldCheck } from "lucide-react"
import { toast } from "sonner"
import { CopyButton } from "@/components/common/CopyButton"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Switch } from "@/components/ui/switch"
import { monitorRequest } from "@/lib/api"
import { describeError, MonitorError } from "@/lib/errors"
import { observed, useMonitorFilters, useMonitorOnline, useVisible, validId } from "@/lib/monitor"

type RequestInfo = { id: string; host_id: string; expires_at: string; status: string; fingerprint?: string }
type Invitation = RequestInfo & { monitor_url: string; server_name: string; root_fingerprint: string; token: string }
const pin = /^(?:[0-9A-F]{2}:){31}[0-9A-F]{2}$/
const terminal: Record<string, string> = {
  rejected: "Заявка отклонена.", revoked: "Заявка отозвана.", expired: "Срок действия заявки истёк.",
  approved: "Заявка уже подтверждена.", issued: "Сертификат уже выдан.",
}

function Installation({ invitation }: { invitation: Invitation }) {
  const arg = (value: string) => /^[a-zA-Z0-9:/._-]+$/.test(value) ? value : `'${value.replaceAll("'", "'\\''")}'`
  const command = `sylph install collector --monitor ${arg(invitation.monitor_url)} --server-name ${arg(invitation.server_name)} --ca-fingerprint ${arg(invitation.root_fingerprint)}`
  return <>
    <b>1. Выполни на сервере</b>
    <div className="m-copy"><code aria-label="Команда установки">{command}</code><CopyButton value={command} label="Скопировать команду" /></div>
    <small>В команде указан отпечаток корня Sylph CA.</small>
    <b>2. Введи токен по запросу установщика</b>
    <div className="m-copy"><code aria-label="Одноразовый токен">{invitation.token}</code><CopyButton value={invitation.token} label="Скопировать токен" /></div>
    <small>Токен виден только сейчас. Оставь окно открытым до подтверждения.</small>
    <p role="status">Ожидаем запрос от Collector…</p>
  </>
}

export function Enrollment({ hostId, onClose }: { hostId?: string; onClose: () => void }): ReactElement {
  const client = useQueryClient()
  const navigate = useNavigate()
  const { link } = useMonitorFilters()
  const visible = useVisible()
  const online = useMonitorOnline()
  const [name, setName] = useState("")
  const [location, setLocation] = useState("")
  const [logs, setLogs] = useState(false)
  const [attempt, setAttempt] = useState<Invitation | RequestInfo>()
  const [confirmed, setConfirmed] = useState(false)
  const [code, setCode] = useState("")
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState("")
  const [end, setEnd] = useState("")
  const [now, setNow] = useState(Date.now)
  const write = useRef<AbortController | null>(null)
  const retryAt = useRef(0)
  const expires = attempt ? Date.parse(attempt.expires_at) : 0
  const remaining = Math.ceil((expires - now) / 1000)
  const waiting = attempt?.status === "pending"

  useEffect(() => () => write.current?.abort(), [])

  function finish(message: string) {
    setAttempt(undefined)
    setConfirmed(false)
    setCode("")
    setError("")
    setEnd(message)
  }

  useEffect(() => {
    if (!expires) return
    const tick = () => {
      setNow(Date.now())
      if (Date.now() >= expires && !write.current) finish(terminal.expired)
    }
    tick()
    const timer = setInterval(tick, 1000)
    return () => clearInterval(timer)
  }, [expires, visible])

  useEffect(() => {
    if (!attempt || !waiting || !visible || !online || busy) return
    const controller = new AbortController()
    const { signal } = controller
    let active = false
    const poll = async () => {
      if (active || Date.now() >= expires || Date.now() < retryAt.current) return
      active = true
      try {
        const reply = await monitorRequest<RequestInfo>("GET", `requests/${attempt.id}`, undefined, signal)
        if (signal.aborted) return
        if (reply.id !== attempt.id || reply.host_id !== attempt.host_id || Date.parse(reply.expires_at) !== expires) {
          finish("Данные заявки не совпадают.")
        } else if (Date.now() >= expires) {
          finish(terminal.expired)
        } else if (reply.status === "pending") {
          setError("")
        } else if (reply.status === "claimed" && pin.test(reply.fingerprint ?? "")) {
          setError("")
          setAttempt(reply)
        } else {
          finish(Object.hasOwn(terminal, reply.status) ? terminal[reply.status] : "Некорректный ответ мониторинга.")
        }
      } catch (e) {
        if (signal.aborted) return
        if (e instanceof MonitorError && e.status === 429) retryAt.current = Date.now() + 60000
        if (e instanceof MonitorError && [404, 410].includes(e.status)) finish(describeError(e))
        else setError(describeError(e))
      } finally {
        active = false
      }
    }
    void poll()
    const timer = setInterval(poll, 3000)
    return () => { controller.abort(); clearInterval(timer) }
  }, [attempt, waiting, expires, visible, online, busy])

  const canApprove = attempt?.status === "claimed" && confirmed && /^\d{6}$/.test(code) && remaining > 0
  async function submit(action: "create" | "approve" | "reject") {
    if (write.current || !online || !visible || (action === "approve" && !canApprove)) return
    if (attempt && Date.now() >= expires) return finish(terminal.expired)
    const controller = new AbortController()
    write.current = controller
    const { signal } = controller
    setBusy(true)
    setError("")
    setCode("")
    try {
      if (action === "create") {
        const invitation = await monitorRequest<Invitation>("POST", hostId ? `hosts/${hostId}/enroll` : "hosts",
          hostId ? undefined : { name: name.trim(), location: location.trim(), logs_allowed: logs }, signal)
        if (signal.aborted) return
        if (!validId(invitation.id) || !validId(invitation.host_id) || (hostId && invitation.host_id !== hostId) ||
            invitation.status !== "pending" || !pin.test(invitation.root_fingerprint) || !Number.isFinite(Date.parse(invitation.expires_at))) {
          return finish("Некорректный ответ мониторинга.")
        }
        if (Date.parse(invitation.expires_at) <= Date.now()) return finish(terminal.expired)
        setNow(Date.now())
        setAttempt(invitation)
      } else if (attempt) {
        await monitorRequest("POST", `requests/${attempt.id}/${action}`,
          action === "approve" ? { fingerprint: attempt.fingerprint, code } : undefined, signal)
        if (signal.aborted) return
        toast.success(action === "approve" ? "Регистрация подтверждена" : "Запрос отклонён")
        onClose()
        if (action === "approve" && !hostId) void navigate(link(`servers/${attempt.host_id}`, { tab: null }))
      }
      void client.invalidateQueries({ queryKey: ["monitor"] })
    } catch (e) {
      if (signal.aborted) return
      if (e instanceof MonitorError && [409, 410].includes(e.status)) finish(describeError(e))
      else setError(describeError(e))
    } finally {
      write.current = null
      if (!signal.aborted) setBusy(false)
    }
  }

  return <Dialog open onOpenChange={open => { if (!open) onClose() }}>
    <DialogContent className="m-dialog m-enrollment">
      <DialogHeader>
        <DialogTitle>{hostId ? "Повторная регистрация" : "Добавление сервера"}</DialogTitle>
        <DialogDescription>Подключение Sylph Collector{attempt && name && ` · ${name}`}</DialogDescription>
      </DialogHeader>
      {!online && <p role="alert">Нет сети. Проверь подключение.</p>}
      {(end || error) && <p role="alert" className="text-warning">{end || error}</p>}
      {!end && (!attempt ? <form onSubmit={e => { e.preventDefault(); void submit("create") }}>
        {hostId ? <>
          <p>UUID сервера и история сохранятся: {hostId}</p>
          <p>Доступ старого ключа и текущие заявки будут отозваны сразу. Пакеты из старой очереди могут быть потеряны.</p>
        </> : <>
          <label>Название сервера<Input placeholder="Frankfurt-02" autoComplete="off" maxLength={128} required value={name} onChange={e => setName(e.target.value)} /></label>
          <label>Расположение<Input autoComplete="off" maxLength={128} value={location} onChange={e => setLocation(e.target.value)} /></label>
          <div className="m-between">Журналы приложений Sylph<Switch aria-label="Журналы приложений Sylph" checked={logs} onCheckedChange={setLogs} /></div>
        </>}
        <Button disabled={!online || busy || (!hostId && !name.trim())}>{hostId ? "Подтвердить повторную регистрацию" : "Создать одноразовый токен"}</Button>
      </form> : <>
        {waiting && "token" in attempt ? <Installation invitation={attempt} /> : <>
          <p role="status">Сверь отпечаток ключа Collector (SHA-256 DER SPKI) с отпечатком в терминале сервера.</p>
          <code className="m-copy" aria-label="Отпечаток ключа Collector">{attempt.fingerprint}</code>
          <label className="m-inline"><input type="checkbox" checked={confirmed} onChange={e => setConfirmed(e.target.checked)} />Отпечатки совпадают</label>
          <label>Новый код TOTP<Input inputMode="numeric" autoComplete="off" maxLength={6} value={code}
            onChange={e => setCode(e.target.value.replace(/\D/g, ""))} disabled={busy} /></label>
          <small>Дождись нового кода после входа. При несовпадении отпечатков отклони заявку.</small>
        </>}
        <small>Заявка до {observed(attempt.expires_at)} · осталось {Math.floor(remaining / 60)}:{String(remaining % 60).padStart(2, "0")}</small>
        <div className="m-between">
          <Button variant="outline" disabled={!online || busy} onClick={() => submit("reject")}>Отклонить</Button>
          {!waiting && <Button disabled={!online || busy || !canApprove} onClick={() => submit("approve")}><ShieldCheck />Подтвердить</Button>}
        </div>
      </>)}
    </DialogContent>
  </Dialog>
}
