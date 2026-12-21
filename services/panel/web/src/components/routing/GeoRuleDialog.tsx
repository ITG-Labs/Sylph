import { useEffect, useState } from "react"
import { useNavigate } from "react-router"
import { useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { ActionDialog } from "@/components/common/ActionDialog"
import { LoadError, LoadingBlock } from "@/components/common/QueryState"
import { core } from "@/lib/api"
import { maxClientRules, putBody, type ClientRoutingView } from "@/lib/clientRouting"
import { ApiError, describeError } from "@/lib/errors"
import type { GeoScope } from "@/lib/geo"
import { useClientRouting, useGeoCatalog, useInvalidate, useNodes, useProfiles } from "@/lib/queries"
import { describeRoutingError, maxServerRules, normalizeDoc, orderRules, targets, type Profile } from "@/lib/routing"
import { ClientRuleDialog } from "./ClientRuleDialog"
import { RuleDialog } from "./RuleDialog"
import { catalogVersion } from "./RuleState"

interface Props {
  scope: GeoScope
  refs: string[]
  initialSource?: string
  onClose: () => void
}

export function GeoRuleDialog(props: Props) {
  return props.scope === "client" ? <ClientCreate {...props} /> : <ServerCreate {...props} />
}

function ServerCreate(props: Props) {
  const profiles = useProfiles()
  return <Create {...props} profiles={profiles.data} error={profiles.error} retry={profiles.refetch} />
}

function ClientCreate(props: Props) {
  const client = useClientRouting()
  return <Create {...props} client={client.data} error={client.error} retry={client.refetch} />
}

function Create({ scope, refs, initialSource, onClose, profiles, client, error, retry }: Props & {
  profiles?: Profile[]
  client?: ClientRoutingView
  error: unknown
  retry: () => void
}) {
  const geo = useGeoCatalog(scope)
  const nodes = useNodes()
  const navigate = useNavigate()
  const qc = useQueryClient()
  const invalidate = useInvalidate()
  const [conflict, setConflict] = useState(false)
  const [opened, setOpened] = useState(false)
  const eligible = profiles?.filter((p) => p.doc.rules.length < maxServerRules && targets(p.doc).length)
  const destination = scope === "client" ? "/routing/clients" : "/routing"
  const problem = profiles && !profiles.length ? "Нет серверных профилей"
    : eligible && !eligible.length ? "Нет доступных профилей: до 200 правил в профиле"
    : client && client.rules.length >= maxClientRules ? "Достигнут лимит в 64 правила" : null
  const loaded = !!geo.data && !!nodes.data && !!(eligible || client)
  useEffect(() => {
    if (loaded && !problem) setOpened(true)
  }, [loaded, problem])
  if (problem && !opened) {
    return (
      <ActionDialog open onOpenChange={onClose} title={problem}
        description={!profiles?.length && !client ? "Сначала создайте профиль маршрутизации." : undefined}
        confirmLabel={client ? "К правилам" : "К профилям"} onConfirm={async () => navigate(destination)} />
    )
  }
  if (!loaded) {
    const failure = geo.error ?? nodes.error ?? error
    return (
      <ActionDialog open onOpenChange={onClose} title="Новое правило" confirmLabel="Добавить правило" canConfirm={false} onConfirm={async () => {}}>
        {failure ? <LoadError error={failure} onRetry={() => { retry(); void nodes.refetch(); void geo.refetch() }} /> : <LoadingBlock />}
      </ActionDialog>
    )
  }
  const common = { refs, initialSource, sources: geo.data.sources, nodes: nodes.data, onClose, locked: conflict || !geo.data.ready || !!problem }
  const fail = async (err: unknown) => {
    if (err instanceof ApiError && err.status === 409) {
      setConflict(true)
      await invalidate(["profiles"], ["profile"], ["client-routing"], ["geo-catalog"])
      if (err.field !== "geo") throw new Error("Правила изменились. Закройте окно и откройте его заново, чтобы проверить актуальную версию.")
    }
    throw new Error(describeRoutingError(err) ?? describeError(err))
  }
  if (client) {
    return (
      <ClientRuleDialog {...common} version={catalogVersion(geo.data, client.geo)} revision={client.revision} otherRules={client.rules} onSave={async (rule) => {
        try {
          const next = await core.put<ClientRoutingView>("/v1/admin/client-routing", putBody([...client.rules, rule], client.revision))
          qc.setQueryData(["client-routing"], next)
          void invalidate(["geo-catalog"])
          toast.success("Правило добавлено")
          navigate(destination)
        } catch (err) {
          await fail(err)
        }
      }} />
    )
  }
  return (
    <RuleDialog {...common} profiles={eligible} doc={eligible?.[0]?.doc ?? normalizeDoc(null)} onSave={async (rule, profile) => {
      if (!profile) throw new Error("Выберите профиль заново.")
      const { id, revision, name } = profile
      const doc = { ...profile.doc, rules: orderRules([...profile.doc.rules, rule]) }
      try {
        const next = await core.put<Profile>(`/v1/admin/profiles/${id}`, { name, doc, revision })
        qc.setQueryData(["profile", String(id)], { ...next, doc: normalizeDoc(next.doc) })
        void invalidate(["profiles"], ["profile-preview", String(id)], ["nodes"], ["geo-catalog"])
        toast.success(`Правило добавлено в профиль «${name}»`)
        navigate(`/routing/${id}`)
      } catch (err) {
        await fail(err)
      }
    }} />
  )
}
