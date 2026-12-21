import { useMemo, useState } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { Link } from "react-router"
import { Server } from "lucide-react"
import { toast } from "sonner"
import { ActionDialog } from "@/components/common/ActionDialog"
import { Empty } from "@/components/common/Section"
import { Badge } from "@/components/ui/badge"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { core } from "@/lib/api"
import { ApiError } from "@/lib/errors"
import { fmtBytes, fmtDateTime } from "@/lib/format"
import {
  defaultGeoURL, geoBusy, geoError, geoFailure, geoKinds, geoSourceCaptions, geoURLValid, rulePath, ruleTitle, sourceTitle,
  type GeoAccepted, type GeoCatalog, type GeoSource,
} from "@/lib/geo"
import { trackGeoJob, useInvalidate } from "@/lib/queries"
import { sourcePattern } from "@/lib/routing"
import { Field } from "./parts"

const reserved = ["full", "domain", "keyword", "regexp", "geosite", "geoip", "ext", "ext-ip", "ext-domain", "ext-site", "dotless"]
const nodeStatus = { offline: "Нет связи", applied: "Актуальна", pending: "Ожидание", error: "Ошибка" }
const root = "/v1/admin/geo-sources"
const urlError = (url: string) => url && !geoURLValid(url) ? "Укажите публичную HTTPS-ссылку без логина и пароля, до 1024 байт" : null

function initialLinks(s?: GeoSource) {
  if (!s) return { url: "", sum: "" }
  if (s.candidate_url) return { url: s.candidate_url, sum: s.candidate_sha256_url }
  if (s.verified_url) return { url: s.verified_url, sum: s.verified_sha256_url }
  return { url: s.url, sum: s.sha256_url }
}

function SourceDetails({ source: s, close }: { source: GeoSource; close: () => void }) {
  return (
    <Dialog open onOpenChange={close}>
      <DialogContent className="grid-cols-1 [overflow-wrap:anywhere]">
        <DialogHeader>
          <DialogTitle className="break-all">{sourceTitle(s)}</DialogTitle>
          <DialogDescription>
            {s.active_id !== null ? `Версия ${s.active_id} · ${fmtBytes(s.size)}` : "Нет проверенной версии"}
            <br />Последняя проверка: {fmtDateTime(s.checked_at)}
          </DialogDescription>
        </DialogHeader>
        <Field label={`Источник · ${s.name}`}>
          <div className="well rounded-xl p-3 text-xs break-all select-all">{s.verified_url || s.url}</div>
        </Field>
        {s.sha256 && (
          <Field label="SHA-256">
            <code className="well rounded-xl p-3 text-xs break-all select-all">{s.sha256}</code>
          </Field>
        )}
        {s.candidate_url && s.candidate_url !== s.verified_url && (
          <Field label={geoBusy(s) ? "Проверяемая ссылка" : "Последняя попытка"}>
            <div className="well rounded-xl p-3 text-xs break-all select-all">{s.candidate_url}</div>
          </Field>
        )}
        {geoBusy(s) ? <p role="status">Идёт проверка…</p> : (s.last_error || s.job?.state === "failed") && (
          <p role="alert" className="text-sm text-warning">
            {geoFailure(s)} {s.active_id !== null && "Действующая версия сохранена."}
          </p>
        )}
        {s.scope === "server" && (
          <Field label="Ноды">
            {!s.nodes.length && <Empty>Нет активных правил на нодах</Empty>}
            {s.nodes.map((node) => {
              const status = !s.ready && node.state === "applied" ? "pending" : node.state
              return (
                <div key={node.node_id} className="well flex flex-wrap items-center gap-2 rounded-xl p-3 text-sm">
                  <Server className="size-4 text-muted-foreground" />
                  <Link className="min-w-0 break-all hover:underline" to={`/nodes/${node.node_id}`}>{node.name}</Link>
                  <Badge className="ml-auto" variant={status === "applied" ? "success" : status === "pending" ? "info" : "warning"}>
                    {nodeStatus[status]}
                  </Badge>
                  {node.error && <div className="w-full text-xs break-words text-warning">{node.error}</div>}
                </div>
              )
            })}
          </Field>
        )}
      </DialogContent>
    </Dialog>
  )
}

export type SourceAction = { kind: "add"; source?: never } | { kind: "info" | "edit" | "refresh" | "delete"; source: GeoSource }

export function GeoSourceDialog({ action, catalog, close, onSaved, onDeleted }: {
  action: SourceAction
  catalog: GeoCatalog
  close: () => void
  onSaved: (id: number) => void
  onDeleted: (name: string) => void
}) {
  const qc = useQueryClient()
  const invalidate = useInvalidate()
  const base = action.source
  const live = catalog.sources.find((s) => s.id === base?.id)
  const caption = useMemo(() => geoSourceCaptions(catalog.sources), [catalog.sources])
  const [label, setLabel] = useState(base?.label ?? "")
  const [key, setKey] = useState(base?.name)
  const [kind, setKind] = useState(base?.kind ?? "ip")
  const initial = initialLinks(base)
  const [url, setURL] = useState(initial.url)
  const [sum, setSum] = useState(initial.sum)
  const [conflict, setConflict] = useState(false)
  const frozen = !catalog.ready || (live && !live.ready)
  const busy = conflict || (base && (!live || geoBusy(live) || live.revision !== base.revision))
  const save = async (send: () => Promise<GeoAccepted | { ok: true }>) => {
    try {
      const result = await send()
      if ("job_id" in result) {
        trackGeoJob(qc, result)
        onSaved(result.id)
      } else if (action.kind === "delete") {
        onDeleted(action.source.name)
        toast.success("Геобаза удалена")
      } else if (base) {
        onSaved(base.id)
        toast.success("Источник сохранён")
      }
      await invalidate(["geo-catalog"], ["geo-sources"], ["audit"])
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        if (err.field === "revision") setConflict(true)
        void invalidate(["geo-catalog"])
      }
      throw new Error(geoError(err))
    }
  }
  const nodes = live?.nodes.map((n) => n.name) ?? []
  const restart = nodes.length ? (
    <span className="[overflow-wrap:anywhere]">Если файл изменится, Xray перезапустится на нодах: {nodes.join(", ")}. Активные соединения прервутся.</span>
  ) : undefined
  const changed = base && (!live || live.revision !== base.revision) && !conflict
  const notice = changed && <p role="alert" className="text-sm text-warning">Источник изменён. Откройте его заново, чтобы сверить данные.</p>

  if (action.kind === "info") return <SourceDetails source={live ?? action.source} close={close} />
  if (action.kind === "refresh") {
    const s = action.source
    return (
      <ActionDialog open onOpenChange={close} title={`Обновить ${geoKinds[s.kind]}?`} description={<span className="break-all">{caption(s).label}</span>}
        consequences={restart} confirmLabel="Обновить" canConfirm={!busy}
        onConfirm={() => save(() => core.post(`${root}/${s.id}/refresh`, { revision: s.revision }))}>
        {notice}
        {s.candidate_url && s.verified_url && (
          <p className="text-sm">Будет проверена действующая ссылка. Для повтора замены откройте «Изменить».</p>
        )}
      </ActionDialog>
    )
  }
  if (action.kind === "delete") {
    const s = action.source
    const dependencies = live?.dependencies ?? s.dependencies
    return (
      <ActionDialog open onOpenChange={close} title={`Удалить ${geoKinds[s.kind]}?`} description={<span className="break-all">{caption(s).label}</span>} destructive confirmLabel="Удалить"
        canConfirm={!busy && !frozen && !s.protected && !dependencies.length}
        consequences={dependencies.length ? "Сначала измените правила, в которых используется база, включая отключённые." : undefined}
        onConfirm={() => save(() => core.del(`${root}/${s.id}?revision=${s.revision}`))}>
        {notice}
        {dependencies.map((rule) => (
          <Link className="text-sm break-all text-primary hover:underline" key={rulePath(rule)} to={rulePath(rule)}>
            {ruleTitle(rule)}{rule.disabled && " · отключено"}
          </Link>
        ))}
      </ActionDialog>
    )
  }

  const name = key ?? label.trim().toLowerCase()
  const nameError = !base && name && (!sourcePattern.test(name) || reserved.includes(name)
    ? "Латинские буквы a–z, цифры и дефис, до 32 символов. Служебные ключи недоступны."
    : catalog.sources.some((s) => s.name === name) ? "Этот ключ занят" : null)
  const rename = base && label.trim() !== base.label
  const urlsChanged = url !== initial.url || sum !== initial.sum
  const valid = label.trim() && name && !nameError && url && !urlError(url) && !urlError(sum)
  const submit = () => {
    const urls = { url, sha256_url: sum }
    if (!base) return save(() => core.post(root, { scope: "server", name, label: label.trim(), kind, ...urls }))
    const patch = { revision: base.revision, ...(rename && { label: label.trim() }), ...((urlsChanged || !rename) && urls) }
    return save(() => core.patch(`${root}/${base.id}`, patch))
  }
  return (
    <ActionDialog open onOpenChange={close} title={base ? "Изменить источник" : "Добавить геобазу"}
      confirmLabel={base ? "Сохранить" : "Добавить"} canConfirm={!!valid && !busy && !(frozen && (!base || rename))}
      consequences={base?.scope === "client" ? (
        <>
          Ссылки будут доступны подписчикам.
          {url !== defaultGeoURL(base.name) && <p>ITG Ray использует runetfreedom. Категории могут отличаться.</p>}
        </>
      ) : (urlsChanged || (base?.candidate_url && !rename)) ? restart : undefined}
      consequencesBelow onConfirm={submit}>
      {notice}
      <div className="grid min-w-0 grid-cols-1 gap-4 sm:grid-cols-2">
        <Field label="Название" id="source-name" hint={base && <span className="break-all">Ключ: {base.name}</span>}>
          <Input id="source-name" value={label} disabled={frozen} maxLength={64} placeholder="my-sites" onChange={(e) => setLabel(e.target.value)} />
        </Field>
        <Field label="Тип базы" id="source-kind">
          {base ? <Input id="source-kind" value={geoKinds[kind]} disabled /> : (
            <Select value={kind} onValueChange={(v) => setKind(v as GeoSource["kind"])}>
              <SelectTrigger id="source-kind" aria-label="Тип базы"><SelectValue /></SelectTrigger>
              <SelectContent collisionPadding={12}>
                <SelectItem value="ip">GeoIP</SelectItem>
                <SelectItem value="domain">GeoSite</SelectItem>
              </SelectContent>
            </Select>
          )}
        </Field>
      </div>
      {!base && (
        <Field id="source-key" label="Ключ" error={nameError || null} hint="Используется в правилах. После создания ключ изменить нельзя.">
          <Input id="source-key" value={name} maxLength={32} placeholder="my-sites" onChange={(e) => setKey(e.target.value.toLowerCase())} />
        </Field>
      )}
      <Field id="source-url" label="Ссылка на .dat" error={urlError(url)}>
        <Input id="source-url" type="url" value={url} onChange={(e) => setURL(e.target.value.trim())} placeholder={`https://example.org/${geoKinds[kind].toLowerCase()}.dat`} />
      </Field>
      <Field id="source-sum" label="Ссылка на SHA-256" error={urlError(sum)}>
        <Input id="source-sum" type="url" value={sum} onChange={(e) => setSum(e.target.value.trim())} placeholder="Необязательно" />
      </Field>
    </ActionDialog>
  )
}
