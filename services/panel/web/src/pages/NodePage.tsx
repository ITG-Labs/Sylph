import { useState } from "react"
import { Link, useParams } from "react-router"
import { useQuery } from "@tanstack/react-query"
import { ArrowLeft, KeyRound, Pencil, Plus, Power, Trash2, TriangleAlert } from "lucide-react"
import { PageHeader } from "@/components/layout/PageHeader"
import { ActionDialog } from "@/components/common/ActionDialog"
import { CopyButton } from "@/components/common/CopyButton"
import { NodeStatusBadge } from "@/components/common/NodeStatusBadge"
import { LoadError, LoadingBlock } from "@/components/common/QueryState"
import { Empty, Section } from "@/components/common/Section"
import { NodeAddressesSection } from "@/components/node/NodeAddressesSection"
import { NodeOnlineSection } from "@/components/node/NodeOnlineSection"
import { InboundFormDialog, NodeFormDialog } from "@/components/node/NodeDialogs"
import { NodeRoutingSection } from "@/components/node/NodeRoutingSection"
import { NodeTrafficSection } from "@/components/node/NodeTrafficSection"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { core } from "@/lib/api"
import { fmtDate, fmtDateTime, fmtRelative, fmtUptime } from "@/lib/format"
import { useGroups, useInvalidate } from "@/lib/queries"
import { agentKnowsSelfsteal, agentKnowsXHTTP, certLine, clientEndpoint, kindLabels, kindOf } from "@/lib/inbounds"
import type { Inbound, Node } from "@/lib/types"

type Dialog = { kind: "edit" } | { kind: "toggle" } | { kind: "newInbound" } | { kind: "editInbound"; inbound: Inbound } | { kind: "rekey"; inbound: Inbound } | { kind: "delete"; inbound: Inbound }

function KV({ label, children, mono }: { label: string; children: React.ReactNode; mono?: boolean }) {
  return (
    <div className="grid grid-cols-[7.5rem_1fr] items-start gap-3 py-1.5 text-sm">
      <span className="text-muted-foreground">{label}</span>
      <span className={mono ? "min-w-0 font-mono text-xs break-all" : "min-w-0 break-words"}>{children}</span>
    </div>
  )
}

export function NodePage() {
  const { id } = useParams()
  const groups = useGroups()
  const invalidate = useInvalidate()
  const [dialog, setDialog] = useState<Dialog | null>(null)
  const nodes = useQuery({ queryKey: ["nodes"], queryFn: () => core.get<Node[]>("/v1/admin/nodes"), refetchInterval: 30_000 })
  const inbounds = useQuery({ queryKey: ["inbounds", id], queryFn: () => core.get<Inbound[]>(`/v1/admin/nodes/${id}/inbounds`) })

  if (nodes.isPending) return <LoadingBlock rows={3} />
  if (nodes.isError) return <LoadError error={nodes.error} onRetry={() => nodes.refetch()} />
  const n = nodes.data.find((x) => String(x.id) === id)
  if (!n) return <Empty>Нода не найдена</Empty>
  const close = (v: boolean) => !v && setDialog(null)
  const refresh = () => invalidate(["nodes"], ["inbounds"], ["overview"])
  const nameOf = (gid: number) => groups.data?.find((g) => g.id === gid)?.name ?? `группа ${gid}`
  const byInbound = (groups.data ?? []).filter((g) => !n.group_ids.includes(g.id) && g.inbound_ids.some((iid) => inbounds.data?.some((i) => i.id === iid)))
  const group =
    n.group_ids.length === 0 && byInbound.length === 0
      ? "не входит ни в одну группу — недоступна пользователям"
      : [
          ...n.group_ids.map(nameOf),
          ...byInbound.map((g) => `${g.name} (входы ${(inbounds.data ?? []).filter((i) => g.inbound_ids.includes(i.id)).map((i) => i.label || i.tag).join(", ")})`),
        ].join(", ")

  return (
    <>
      <Link to="/nodes" className="glass-pill mb-4 inline-flex h-8 items-center gap-1.5 rounded-full pr-3.5 pl-2.5 text-sm text-muted-foreground transition-[background-color,color,scale] duration-200 hover:bg-white/16 hover:text-foreground active:scale-[0.96]">
        <ArrowLeft className="size-4" />
        Ноды
      </Link>
      <PageHeader
        title={
          <span className="flex flex-wrap items-center gap-3">
            {n.name}
            <NodeStatusBadge status={n.status} />
          </span>
        }
        description={<span className="font-mono text-xs">{n.address} · CN {n.cert_cn}</span>}
        actions={
          <>
            <Button variant="secondary" onClick={() => setDialog({ kind: "edit" })}>
              <Pencil />
              Изменить
            </Button>
            <Button variant="outline" onClick={() => setDialog({ kind: "toggle" })}>
              <Power />
              {n.enabled ? "Выключить" : "Включить"}
            </Button>
          </>
        }
      />

      {!n.agent_per_inbound && n.last_sync_at && (
        <div className="tint-rim mb-4 flex gap-3 rounded-2xl border border-warning/25 bg-warning/[0.07] p-4 text-sm">
          <TriangleAlert className="mt-0.5 size-4 shrink-0 text-warning" />
          <div className="min-w-0">
            <div className="font-medium">На ноде агент старой версии</div>
            <div className="mt-1 text-muted-foreground">
              Агент не поддерживает раздачу ключей по отдельным входам. Пользователи, которым доступна только часть входов ноды или чьи входы относятся к разным пулам,
              не смогут подключиться к ней до обновления агента.
            </div>
          </div>
        </div>
      )}

      {n.config_error && (
        <div className="tint-rim mb-4 flex gap-3 rounded-2xl border border-warning/25 bg-warning/[0.07] p-4 text-sm">
          <TriangleAlert className="mt-0.5 size-4 shrink-0 text-warning" />
          <div className="min-w-0">
            <div className="font-medium">Нода не смогла применить конфигурацию и работает на предыдущей</div>
            <div className="mt-1 font-mono text-xs break-words text-muted-foreground">{n.config_error}</div>
          </div>
        </div>
      )}

      <div className="grid grid-cols-1 gap-4 xl:grid-cols-3">
        <Section title="Состояние" className="xl:col-span-1">
          <KV label="Группы">{group}</KV>
          <KV label="С доступом">{n.active_users ?? "—"}</KV>
          <KV label="Онлайн">{n.online_users}</KV>
          <KV label="Агент">{n.agent_version ?? "—"}</KV>
          <KV label="xray">{n.xray_version ?? "—"}</KV>
          <KV label="Аптайм агента">{fmtUptime(n.agent_uptime_sec)}</KV>
          <KV label="Аптайм xray">{fmtUptime(n.xray_uptime_sec)}</KV>
          <KV label="Heartbeat">
            <span title={fmtDateTime(n.last_heartbeat)}>{fmtRelative(n.last_heartbeat)}</span>
          </KV>
          <KV label="Синхронизация">
            <span title={fmtDateTime(n.last_sync_at)}>{fmtRelative(n.last_sync_at)}</span>
          </KV>
          <KV label="Добавлена">{fmtDate(n.created_at)}</KV>
        </Section>

        <Section
          title="Входы"
          description="VLESS с REALITY и XHTTP; по ним агент формирует конфигурацию xray и Caddy, а сервис subs — ссылки подписки"
          className="xl:col-span-2"
          action={
            <Button size="sm" onClick={() => setDialog({ kind: "newInbound" })}>
              <Plus />
              Вход
            </Button>
          }
        >
          {inbounds.isPending ? (
            <LoadingBlock rows={1} />
          ) : inbounds.isError ? (
            <LoadError error={inbounds.error} />
          ) : inbounds.data.length === 0 ? (
            <Empty>Входов нет, клиенты не смогут подключиться к ноде</Empty>
          ) : (
            <div className="flex flex-col gap-3">
              {inbounds.data.map((ib) => (
                <div key={ib.id} className="well rounded-xl p-4">
                  <div className="mb-2 flex flex-wrap items-center gap-2">
                    <span className="font-mono text-sm font-medium">{ib.tag}</span>
                    {ib.label && <Badge variant="secondary">{ib.label}</Badge>}
                    <Badge variant="outline">
                      {kindLabels[kindOf(ib)]} · :{ib.port}
                    </Badge>
                    {n.group_ids.length === 0 && !(groups.data ?? []).some((g) => g.inbound_ids.includes(ib.id)) && (
                      <Badge variant="warning" title="Вход не входит ни в одну группу, поэтому ни один тариф его не видит">
                        вне групп
                      </Badge>
                    )}
                    <div className="ml-auto flex gap-1">
                      <Button variant="ghost" size="icon-sm" aria-label="Изменить вход" onClick={() => setDialog({ kind: "editInbound", inbound: ib })}>
                        <Pencil />
                      </Button>
                      {ib.reality && (
                        <Button variant="ghost" size="icon-sm" aria-label="Новые ключи" onClick={() => setDialog({ kind: "rekey", inbound: ib })}>
                          <KeyRound />
                        </Button>
                      )}
                      <Button variant="ghost" size="icon-sm" aria-label="Удалить вход" onClick={() => setDialog({ kind: "delete", inbound: ib })}>
                        <Trash2 />
                      </Button>
                    </div>
                  </div>
                  <InboundDetails ib={ib} node={n} />
                </div>
              ))}
            </div>
          )}
        </Section>
      </div>

      <div className="mt-4">
        <NodeOnlineSection nodeId={n.id} />
      </div>

      <div className="mt-4">
        <NodeRoutingSection node={n} />
      </div>

      <div className="mt-4">
        <NodeAddressesSection nodeId={n.id} />
      </div>

      <NodeTrafficSection key={n.id} nodeId={n.id} inbounds={inbounds.data ?? []} />

      <NodeFormDialog open={dialog?.kind === "edit"} onOpenChange={close} node={n} groups={groups.data ?? []} onDone={() => refresh()} />
      <ActionDialog
        open={dialog?.kind === "toggle"}
        onOpenChange={close}
        title={n.enabled ? `Выключить «${n.name}»` : `Включить «${n.name}»`}
        consequences={
          n.enabled ? (
            <p>Нода исчезнет из подписок при следующем обновлении, пользователи переключатся на другие ноды. Уже установленные подключения к ноде сохранятся.</p>
          ) : (
            <p>Нода снова появится в подписках пользователей её групп.</p>
          )
        }
        destructive={n.enabled}
        confirmLabel={n.enabled ? "Выключить" : "Включить"}
        success={n.enabled ? "Нода выключена" : "Нода включена"}
        onConfirm={async () => {
          await core.patch(`/v1/admin/nodes/${n.id}`, { enabled: !n.enabled })
          await refresh()
        }}
      />
      <InboundFormDialog open={dialog?.kind === "newInbound"} onOpenChange={close} nodeId={n.id} node={n} onDone={() => refresh()} />
      <InboundFormDialog
        open={dialog?.kind === "editInbound"}
        onOpenChange={close}
        nodeId={n.id}
        node={n}
        inbound={dialog?.kind === "editInbound" ? dialog.inbound : undefined}
        onDone={() => refresh()}
      />
      <ActionDialog
        open={dialog?.kind === "rekey"}
        onOpenChange={close}
        title="Выпустить новые ключи REALITY"
        description={dialog?.kind === "rekey" ? `Вход ${dialog.inbound.tag}` : undefined}
        consequences={
          <>
            <p>Ядро сгенерирует новую пару ключей, агент перезапустит xray, открытые соединения прервутся.</p>
            <p className="font-medium">Клиенты не смогут подключиться к этому входу, пока не обновят подписку.</p>
          </>
        }
        destructive
        confirmLabel="Новые ключи"
        success="Ключи перевыпущены"
        onConfirm={async () => {
          if (dialog?.kind !== "rekey") return
          await core.patch(`/v1/admin/inbounds/${dialog.inbound.id}`, { reality: { private_key: "" } })
          await refresh()
        }}
      />
      <ActionDialog
        open={dialog?.kind === "delete"}
        onOpenChange={close}
        title="Удалить вход"
        description={dialog?.kind === "delete" ? `${dialog.inbound.tag} · ${inboundWhere(dialog.inbound)}` : undefined}
        consequences={
          <>
            <p>Вход будет удалён из конфигурации ноды и из подписок. Если это последний вход, подключиться к ноде будет невозможно.</p>
            <p>Агент перезапустит xray, все открытые соединения ноды прервутся.</p>
          </>
        }
        destructive
        confirmLabel="Удалить"
        success="Вход удалён"
        onConfirm={async () => {
          if (dialog?.kind !== "delete") return
          await core.del(`/v1/admin/inbounds/${dialog.inbound.id}`)
          await refresh()
        }}
      />
    </>
  )
}

function inboundWhere(ib: Inbound) {
  if (ib.tls) return `${ib.tls.domain}${ib.xhttp?.path ?? ""}`
  return ib.reality?.server_names.join(", ") ?? ""
}

function InboundDetails({ ib, node }: { ib: Inbound; node: Node }) {
  const extra = Object.keys(ib.xhttp?.extra ?? {}).length
  const ep = ib.tls ? clientEndpoint(ib.tls) : null
  const domain = ib.tls?.domain ?? (ib.reality?.dest === "selfsteal" ? ib.reality.server_names[0] : null)
  const cert = domain ? certLine(node, domain) : null
  return (
    <>
      {ib.xhttp && !agentKnowsXHTTP(node) && (
        <p className="mb-2 text-xs text-warning">Агент ноды не поддерживает XHTTP: вход не применён и скрыт из подписок до обновления агента.</p>
      )}
      {ib.reality?.dest === "selfsteal" && !agentKnowsSelfsteal(node, ib.transport) && (
        <p className="mb-2 text-xs text-warning">Агент ноды не поддерживает локальный сайт: вход не применён и скрыт из подписок до обновления агента.</p>
      )}
      {ib.tls && ep && cert && (
        <>
          <KV label="Домен" mono>
            {ib.tls.domain}
          </KV>
          <KV label="Сертификат">
            <span className={cert.ok ? "text-success" : "text-warning"}>{cert.text}</span>
          </KV>
          <KV label="Клиенты" mono>
            {ep.address}:{ep.port} · SNI {ep.sni}
            {ep.host !== ep.sni && ` · Host ${ep.host}`}
          </KV>
          <KV label="Маскировка" mono>
            {ib.tls.decoy || "встроенная заглушка"}
          </KV>
        </>
      )}
      {ib.reality?.dest === "selfsteal" && cert && <KV label="Сертификат">{cert.text}</KV>}
      {ib.xhttp && (
        <>
          <KV label="Путь" mono>
            {ib.xhttp.path}
          </KV>
          <KV label="mode">
            сервер {ib.xhttp.mode}, клиент {ib.xhttp.client_mode}
          </KV>
          <KV label="extra">{extra > 0 ? `задано полей: ${extra}` : "по умолчанию xray"}</KV>
        </>
      )}
      {ib.reality && (
        <>
          <KV label="dest" mono>
            {ib.reality.dest}
          </KV>
          <KV label="SNI" mono>
            {ib.reality.server_names.join(", ")}
          </KV>
          <KV label="shortId" mono>
            {ib.reality.short_ids.join(", ")}
          </KV>
          <KV label="Отпечаток">{ib.reality.fingerprint}</KV>
          {ib.flow && (
            <KV label="flow" mono>
              {ib.flow}
            </KV>
          )}
          <KV label="Публичный ключ" mono>
            <span className="inline-flex items-center gap-1">
              {ib.reality.public_key}
              <CopyButton value={ib.reality.public_key} label="Скопировать публичный ключ" />
            </span>
          </KV>
        </>
      )}
    </>
  )
}
