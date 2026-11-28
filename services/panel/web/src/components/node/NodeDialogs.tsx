import { useEffect, useState } from "react"
import { ActionDialog } from "@/components/common/ActionDialog"
import { MoveConsequences } from "@/components/group/MoveConsequences"
import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Switch } from "@/components/ui/switch"
import { Textarea } from "@/components/ui/textarea"
import { core } from "@/lib/api"
import { CheckList } from "@/components/common/CheckList"
import { accessChanges, describeChanges, isHarsh, newOldAgentLines, plansOutsidePools, withNodeGroups, type ImpactLine } from "@/lib/groups"
import { useWorld } from "@/lib/world"
import type { Group, Inbound, Node } from "@/lib/types"
import {
  agentKnowsSelfsteal,
  agentKnowsXHTTP,
  extraProblems,
  extraToForm,
  formToExtra,
  kindFrom,
  kindHints,
  kindOf,
  minXrayForXHTTP,
  olderThan,
  portProblem,
  securities,
  securityFits,
  transports,
  type ExtraForm,
  type InboundKind,
} from "@/lib/inbounds"
import { ALPNPicker, ExtraFields, Field, ModeSelect, Segmented } from "./XHTTPFields"

export const fingerprints = ["chrome", "firefox", "safari", "ios", "android", "edge", "random"]

function GroupChecks({ groups, value, onChange }: { groups: Group[]; value: number[]; onChange: (v: number[]) => void }) {
  if (groups.length === 0) return <p className="text-xs text-muted-foreground">Групп пока нет. Нода вне групп не видна ни одному тарифу.</p>
  return <CheckList label="Группы" items={groups.map((g) => ({ id: g.id, title: g.name }))} value={value} onChange={onChange} />
}

const sameIDs = (a: number[], b: number[]) => a.length === b.length && a.every((id) => b.includes(id))

export function NodeFormDialog({
  open,
  onOpenChange,
  node,
  groups,
  onDone,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  node?: Node
  groups: Group[]
  onDone: (n: Node) => void
}) {
  const [cn, setCn] = useState("")
  const [name, setName] = useState("")
  const [address, setAddress] = useState("")
  const [groupIDs, setGroupIDs] = useState<number[]>([])
  const [enabled, setEnabled] = useState(true)

  useEffect(() => {
    if (!open) return
    setCn(node?.cert_cn ?? "")
    setName(node?.name ?? "")
    setAddress(node?.address ?? "")
    setGroupIDs(node?.group_ids ?? [])
    setEnabled(node?.enabled ?? true)
  }, [open, node])

  const ok = name.trim() !== "" && address.trim() !== "" && (node || cn.trim() !== "")
  const { world } = useWorld()
  const regrouped = node && !sameIDs(groupIDs, node.group_ids) && world ? withNodeGroups(world, node.id, groupIDs) : null
  const moveLines: ImpactLine[] = regrouped && world ? [...describeChanges(world, accessChanges(world, regrouped)), ...newOldAgentLines(world, regrouped)] : []
  const disabling = !!node && node.enabled && !enabled

  return (
    <ActionDialog
      open={open}
      onOpenChange={onOpenChange}
      title={node ? `Изменить ноду «${node.name}»` : "Добавить ноду"}
      description={node ? `CN сертификата: ${node.cert_cn} (не изменяется)` : "Сертификат ноды выпускается командой sylph certs bundle на компьютере с CA"}
      consequences={
        disabling || moveLines.length > 0 ? (
          <>
            {disabling && <p>Выключенная нода исчезнет из подписок при следующем обновлении, пользователи переключатся на другие ноды.</p>}
            <MoveConsequences lines={moveLines} />
          </>
        ) : undefined
      }
      destructive={disabling || isHarsh(moveLines)}
      confirmLabel={node ? "Сохранить" : "Добавить"}
      canConfirm={!!ok}
      success={node ? "Нода сохранена" : "Нода добавлена"}
      onConfirm={async () => {
        const n = node
          ? await core.patch<Node>(`/v1/admin/nodes/${node.id}`, { name: name.trim(), address: address.trim(), group_ids: groupIDs, enabled })
          : await core.post<Node>("/v1/admin/nodes", { cert_cn: cn.trim(), name: name.trim(), address: address.trim(), group_ids: groupIDs, enabled })
        onDone(n)
      }}
    >
      {!node && (
        <Field id="cn" label="CN сертификата ноды" hint="латинские буквы, цифры, точка, дефис и подчёркивание; должен совпадать с сертификатом">
          <Input id="cn" value={cn} onChange={(e) => setCn(e.target.value)} placeholder="node-1" autoFocus />
        </Field>
      )}
      <Field id="name" label="Имя" hint="отображается у пользователей в клиенте">
        <Input id="name" value={name} onChange={(e) => setName(e.target.value)} placeholder="Нода 1" />
      </Field>
      <Field id="address" label="Адрес" hint="домен или IP-адрес, к которому подключаются клиенты">
        <Input id="address" value={address} onChange={(e) => setAddress(e.target.value)} placeholder="node1.example.com" />
      </Field>
      <Field label="Группы" hint="нода добавляется в группы целиком; нода вне групп недоступна тарифам. Отдельные входы добавляются в группы на странице группы">
        <GroupChecks groups={groups} value={groupIDs} onChange={setGroupIDs} />
      </Field>
      <div className="well flex items-center justify-between gap-3 rounded-xl p-3">
        <div>
          <div className="text-sm font-medium">Включена</div>
          <div className="text-xs text-muted-foreground">выключенная нода не попадает в подписки</div>
        </div>
        <Switch checked={enabled} onCheckedChange={setEnabled} />
      </div>
    </ActionDialog>
  )
}

function lines(s: string) {
  return s
    .split(/[\s,]+/)
    .map((x) => x.trim())
    .filter(Boolean)
}

export function InboundFormDialog({
  open,
  onOpenChange,
  nodeId,
  node,
  inbound,
  onDone,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  nodeId: number
  node?: Node
  inbound?: Inbound
  onDone: () => void
}) {
  const { world } = useWorld()
  const unpooled = !inbound && world ? plansOutsidePools(world, nodeId) : []
  const [kind, setKind] = useState<InboundKind>("reality-tcp")
  const [tag, setTag] = useState("")
  const [label, setLabel] = useState("")
  const [localSite, setLocalSite] = useState(false)
  const [dest, setDest] = useState("")
  const [sni, setSni] = useState("")
  const [sids, setSids] = useState("")
  const [fp, setFp] = useState("chrome")
  const [path, setPath] = useState("")
  const [mode, setMode] = useState("auto")
  const [clientMode, setClientMode] = useState("auto")
  const [extra, setExtra] = useState<ExtraForm>(extraToForm({}))
  const [domain, setDomain] = useState("")
  const [decoy, setDecoy] = useState("")
  const [address, setAddress] = useState("")
  const [port, setPort] = useState("443")
  const [clientSNI, setClientSNI] = useState("")
  const [host, setHost] = useState("")
  const [alpn, setAlpn] = useState<string[]>([])
  const [tlsFp, setTlsFp] = useState("chrome")

  useEffect(() => {
    if (!open) return
    const k = inbound ? kindOf(inbound) : "reality-tcp"
    setKind(k)
    setTag(inbound?.tag ?? "reality-tcp")
    setLabel(inbound?.label ?? "")
    setLocalSite(inbound?.reality?.dest === "selfsteal")
    setDest(inbound?.reality?.dest === "selfsteal" ? "" : inbound?.reality?.dest ?? "")
    setSni(inbound?.reality?.server_names.join("\n") ?? "")
    setSids(inbound?.reality?.short_ids.join("\n") ?? "")
    setFp(inbound?.reality?.fingerprint ?? "chrome")
    setPath(inbound?.xhttp?.path ?? "")
    setMode(inbound?.xhttp?.mode ?? "auto")
    setClientMode(inbound?.xhttp?.client_mode ?? "auto")
    setExtra(extraToForm(inbound?.xhttp?.extra))
    setDomain(inbound?.tls?.domain ?? "")
    setDecoy(inbound?.tls?.decoy ?? "")
    setAddress(inbound?.tls?.address ?? "")
    setPort(String(inbound?.tls?.port ?? 443))
    setClientSNI(inbound?.tls?.sni ?? "")
    setHost(inbound?.tls?.host ?? "")
    setAlpn(inbound?.tls?.alpn ?? [])
    setTlsFp(inbound?.tls?.fingerprint ?? "chrome")
  }, [open, inbound])

  const pickKind = (k: InboundKind) => {
    setKind(k)
    if (!inbound && Object.values(defaultTags).includes(tag)) setTag(defaultTags[k])
  }

  const reality = kind !== "tls-xhttp"
  const xhttp = kind !== "reality-tcp"
  const selfsteal = reality && localSite
  const tls = kind === "tls-xhttp"
  const agentBehind = xhttp && !!node && !agentKnowsXHTTP(node)
  const keepsSelfsteal = !!inbound && inbound.reality?.dest === "selfsteal" && inbound.transport === (xhttp ? "xhttp" : "tcp")
  const selfstealBehind = selfsteal && !!node && !keepsSelfsteal && !agentKnowsSelfsteal(node, xhttp ? "xhttp" : "tcp")
  const xrayBehind = xhttp && !!node && olderThan(node.xray_version, minXrayForXHTTP)
  const problems = [...(xhttp ? extraProblems(extra) : []), ...(tls && portProblem(port) ? ["Порт"] : [])]
  const ok =
    tag.trim() !== "" &&
    (!reality || (selfsteal ? lines(sni).length === 1 : dest.trim() !== "" && lines(sni).length > 0)) &&
    (!xhttp || path.trim().startsWith("/")) &&
    (!tls || domain.trim() !== "") &&
    problems.length === 0 &&
    !(agentBehind && !inbound) &&
    !selfstealBehind

  const consequences = (
    <>
      {agentBehind && (
        <p className="font-medium">
          {inbound
            ? "Агент этой ноды не поддерживает XHTTP: вход сохранится, но начнёт работать после обновления агента (sylph update на ноде)."
            : "Агент этой ноды не поддерживает XHTTP. Обновите агента (sylph update на ноде)."}
        </p>
      )}
      {selfstealBehind && <p className="font-medium">Агент этой ноды не поддерживает локальный сайт для этого транспорта. Обновите агента (sylph update на ноде).</p>}
      {xrayBehind && (
        <p>
          Версия xray на ноде ({node?.xray_version}) ниже {minXrayForXHTTP}: новые поля XHTTP могут быть проигнорированы, и клиенты не подключатся. Обновите XRAY_VERSION в файле .env ноды.
        </p>
      )}
      {tls && !inbound && (
        <p>
          Направьте DNS-запись домена {domain.trim() || "…"} на ноду{node?.address ? ` (${node.address})` : ""}. Сертификат Let's Encrypt нода выпустит автоматически через порт 443. При использовании CDN укажите этот домен как origin.
        </p>
      )}
      {unpooled.length > 0 && (
        <p>
          Вход сразу станет доступен {unpooled.length === 1 ? "тарифу" : "тарифам"} {unpooled.map((p) => `«${p.name}»`).join(", ")}, но не войдёт в их пулы: трафик через него не будет ограничен. Добавьте вход в
          пулы на странице тарифа.
        </p>
      )}
      {inbound && <p>Агент пересоберёт конфигурацию xray и перезапустит его, открытые соединения ноды прервутся. Пользователи получат новые параметры при следующем обновлении подписки.</p>}
    </>
  )
  const hasConsequences = agentBehind || selfstealBehind || xrayBehind || (tls && !inbound) || !!inbound || unpooled.length > 0

  return (
    <ActionDialog
      open={open}
      onOpenChange={onOpenChange}
      wide={xhttp}
      title={inbound ? `Изменить вход ${inbound.tag}` : "Новый вход"}
      description={kindHints[kind]}
      consequences={hasConsequences ? consequences : undefined}
      consequencesBelow
      confirmLabel={inbound ? "Сохранить" : "Создать вход"}
      canConfirm={ok}
      success={inbound ? "Вход сохранён" : "Вход создан"}
      onConfirm={async () => {
        const body: Record<string, unknown> = { tag: tag.trim(), label: label.trim() }
        if (reality) {
          const r: Record<string, unknown> = { dest: selfsteal ? "selfsteal" : dest.trim(), server_names: lines(sni), fingerprint: fp }
          if (lines(sids).length > 0) r.short_ids = lines(sids)
          body.reality = r
        }
        if (xhttp) body.xhttp = { path: path.trim(), mode, client_mode: clientMode, extra: formToExtra(extra) }
        if (tls) {
          body.tls = {
            domain: domain.trim(),
            decoy: decoy.trim(),
            address: address.trim(),
            port: Number(port),
            sni: clientSNI.trim(),
            host: host.trim(),
            alpn,
            fingerprint: tlsFp,
          }
        }
        if (inbound) await core.patch(`/v1/admin/inbounds/${inbound.id}`, body)
        else await core.post(`/v1/admin/nodes/${nodeId}/inbounds`, { ...body, port: 443, transport: xhttp ? "xhttp" : "tcp", security: tls ? "tls" : "reality" })
        onDone()
      }}
    >
      {!inbound && (
        <div className="grid gap-4 sm:grid-cols-2">
          <Field label="Транспорт" hint="способ передачи данных: TCP напрямую или XHTTP поверх HTTP">
            <Segmented label="Транспорт" value={transportOf(kind)} options={transports} onChange={(t) => pickKind(kindFrom(t, securityOf(kind)))} />
          </Field>
          <Field label="Шифрование" hint={transportOf(kind) === "tcp" ? "для TCP доступен только REALITY" : "REALITY не требует домена; TLS использует домен ноды и допускает CDN"}>
            <Segmented
              label="Шифрование"
              value={securityOf(kind)}
              options={securities.map((o) => ({ ...o, disabled: !securityFits(transportOf(kind), o.value) }))}
              onChange={(sec) => pickKind(kindFrom(transportOf(kind), sec))}
            />
          </Field>
        </div>
      )}
      <div className="grid gap-4 sm:grid-cols-2">
        <Field id="tag" label="Тег" hint="a-z, 0-9 и дефис; уникален в пределах ноды">
          <Input id="tag" value={tag} onChange={(e) => setTag(e.target.value)} />
        </Field>
        <Field id="label" label="Подпись для пользователя" hint="добавляется к имени ноды в клиенте, если у ноды несколько входов">
          <Input id="label" value={label} onChange={(e) => setLabel(e.target.value)} placeholder={tls ? "CDN" : "REALITY"} />
        </Field>
      </div>
      {reality && (
        <>
          <label className="flex items-center gap-3">
            <Switch checked={localSite} onCheckedChange={setLocalSite} />
            Локальный сайт (selfsteal)
          </label>
          {selfsteal ? (
            <Field id="site-domain" label="Домен сайта" hint="Направьте домен на IP ноды. Caddy выпустит сертификат. Файлы сайта лежат в каталоге site/ ноды.">
              <Input id="site-domain" value={sni} onChange={(e) => setSni(e.target.value)} placeholder="site.example.com" />
            </Field>
          ) : (
            <>
              <Field id="dest" label="Сайт для маскировки (dest)" hint="host:port реального сайта; не допускаются localhost, внутренние адреса и адреса нод">
                <Input id="dest" value={dest} onChange={(e) => setDest(e.target.value)} placeholder="www.example.com:443" />
              </Field>
              <Field id="sni" label="SNI (server names)" hint="по одному в строке; не повторяются среди входов ноды">
                <Textarea id="sni" value={sni} onChange={(e) => setSni(e.target.value)} placeholder="www.example.com" rows={2} />
              </Field>
            </>
          )}
          <div className="grid gap-4 sm:grid-cols-2">
            <Field id="sids" label="shortId" hint={inbound ? "hex, от 2 до 16 символов; если не заполнено, значение не изменится" : "hex, от 2 до 16 символов; если не заполнено, значение сгенерирует ядро"}>
              <Textarea id="sids" value={sids} onChange={(e) => setSids(e.target.value)} rows={2} className="font-mono" />
            </Field>
            <Field label="Отпечаток TLS-клиента" hint="отпечаток uTLS, который клиент передаёт при подключении">
              <FingerprintSelect value={fp} onChange={setFp} />
            </Field>
          </div>
        </>
      )}
      {tls && (
        <div className="grid gap-4 sm:grid-cols-2">
          <Field id="domain" label="Домен ноды" hint="домен, указывающий на ноду; используется как origin в CDN, на него нода выпускает сертификат">
            <Input id="domain" value={domain} onChange={(e) => setDomain(e.target.value)} placeholder="node.example.com" />
          </Field>
          <Field id="decoy" label="Маскировка" hint="сайт, который отдаётся на неизвестных путях и при ошибках; если не заполнено, используется встроенная заглушка">
            <Input id="decoy" value={decoy} onChange={(e) => setDecoy(e.target.value)} placeholder="https://example.com" />
          </Field>
        </div>
      )}
      {xhttp && (
        <>
          <div className="grid gap-4 sm:grid-cols-3">
            <div className="sm:col-span-3">
              <Field id="path" label="Путь" hint="совпадает у сервера и клиента; пути входов на одном домене не должны пересекаться">
                <Input id="path" value={path} onChange={(e) => setPath(e.target.value)} placeholder="/example" className="font-mono" />
              </Field>
            </div>
            <Field id="mode" label="mode сервера" hint="auto принимает все режимы">
              <ModeSelect id="mode" value={mode} onChange={setMode} />
            </Field>
            <Field id="client-mode" label="mode клиента" hint="режим, который используют клиенты">
              <ModeSelect id="client-mode" value={clientMode} onChange={setClientMode} />
            </Field>
          </div>
          <ExtraFields form={extra} onChange={setExtra} />
        </>
      )}
      {tls && (
        <div className="well flex flex-col gap-4 rounded-xl p-3">
          <div>
            <div className="text-sm font-medium">Как подключаются клиенты</div>
            <div className="text-xs text-muted-foreground">при использовании CDN укажите адрес edge-сервера и домен ресурса CDN; без CDN оставьте поля пустыми</div>
          </div>
          <div className="grid gap-4 sm:grid-cols-2">
            <Field id="address" label="Адрес" hint="если не заполнено, используется домен ноды">
              <Input id="address" value={address} onChange={(e) => setAddress(e.target.value)} placeholder="203.0.113.10" className="font-mono" />
            </Field>
            <Field id="client-port" label="Порт">
              <Input id="client-port" value={port} onChange={(e) => setPort(e.target.value)} inputMode="numeric" className="font-mono" />
            </Field>
            <Field id="client-sni" label="SNI" hint="если не заполнено, используется адрес (если это домен) или домен ноды">
              <Input id="client-sni" value={clientSNI} onChange={(e) => setClientSNI(e.target.value)} placeholder="cdn.example.net" className="font-mono" />
            </Field>
            <Field id="client-host" label="Host" hint="если не заполнено, совпадает с SNI">
              <Input id="client-host" value={host} onChange={(e) => setHost(e.target.value)} className="font-mono" />
            </Field>
            <Field label="ALPN" hint="если не выбрано, протокол определяет клиент; h3 доступен только через CDN">
              <ALPNPicker value={alpn} onChange={setAlpn} />
            </Field>
            <Field label="Отпечаток TLS-клиента">
              <FingerprintSelect value={tlsFp} onChange={setTlsFp} />
            </Field>
          </div>
        </div>
      )}
      {problems.length > 0 && <p className="text-xs text-destructive">Проверьте поля: {problems.join(", ")}. Допускаются целые числа; диапазон указывается в формате 100-1000.</p>}
    </ActionDialog>
  )
}

const transportOf = (k: InboundKind) => (k === "reality-tcp" ? "tcp" : "xhttp")
const securityOf = (k: InboundKind) => (k === "tls-xhttp" ? "tls" : "reality")

const defaultTags: Record<InboundKind, string> = { "reality-tcp": "reality-tcp", "reality-xhttp": "reality-xhttp", "tls-xhttp": "cdn" }

function FingerprintSelect({ value, onChange }: { value: string; onChange: (v: string) => void }) {
  return (
    <Select value={value} onValueChange={onChange}>
      <SelectTrigger>
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        {fingerprints.map((f) => (
          <SelectItem key={f} value={f}>
            {f}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  )
}
