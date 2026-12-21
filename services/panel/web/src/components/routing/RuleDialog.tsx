import { useState } from "react"
import { ActionDialog } from "@/components/common/ActionDialog"
import { Input } from "@/components/ui/input"
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs"
import type { GeoSource } from "@/lib/geo"
import { sniffProtocols, targets, type Profile, type Rule, type RoutingDoc } from "@/lib/routing"
import type { Node, Plan } from "@/lib/types"
import { Choice, RuleConditions, useConditions } from "./RuleConditions"
import { CheckChip, Field, splitList } from "./parts"

export function RuleDialog({ doc, profiles, nodes, rule, plans = [], sources, refs, initialSource, missing, locked, onClose, onSave }: {
  doc: RoutingDoc
  profiles?: Profile[]
  nodes?: Node[]
  rule?: Rule
  plans?: Plan[]
  sources: GeoSource[]
  refs?: string[]
  initialSource?: string
  missing?: string[]
  locked?: boolean
  onClose: () => void
  onSave: (rule: Rule, profile?: Profile) => void | Promise<void>
}) {
  const [selected, select] = useState(profiles?.[0])
  const profile = profiles?.find((p) => p.id === selected?.id)
  const changed = selected && selected.revision !== profile?.revision
  const [byPlan, mode] = useState(!!rule?.plans?.length)
  const [name, setName] = useState(rule?.name ?? "")
  const [to, setTo] = useState(rule?.to ?? doc.default)
  const [protocol, setProtocol] = useState(rule?.protocol ?? [])
  const [inbound, setInbound] = useState(rule?.inbound?.join(", ") ?? "")
  const [planIds, setPlanIds] = useState(rule?.plans ?? [])
  const state = useConditions("server", sources, rule, refs, missing)
  const directions = targets(profile?.doc ?? selected?.doc ?? doc)
  const tags = splitList(inbound)
  const conditions = byPlan ? { plans: planIds } : {
    ...state.match,
    ...(protocol.length && { protocol }),
    ...(tags.length && { inbound: tags }),
  }
  const built: Rule = {
    ...(name.trim() && { name: name.trim() }),
    ...conditions,
    to,
    ...(rule?.disabled && { disabled: true, disabled_reason: rule.disabled_reason }),
  }
  const tooMany = [built.ip, built.domain, built.inbound].some((list) => list && list.length > 1000)
  const valid = byPlan ? planIds.length && planIds.length <= 50 : Object.keys(conditions).length && !state.problem && !tooMany
  const affected = profile?.node_ids.map((id) => nodes?.find((n) => n.id === id)?.name ?? `нода ${id}`)
  return (
    <ActionDialog open wide onOpenChange={onClose} title={rule ? "Изменить правило" : "Новое правило"}
      confirmLabel={rule ? "Сохранить" : "Добавить правило"}
      canConfirm={!locked && !changed && !!valid && directions.some((t) => t.value === to)}
      consequencesBelow consequences={affected?.length ? (
        <p className="[overflow-wrap:anywhere]">На нодах профиля перезапустится Xray: {affected.join(", ")}. Активные соединения прервутся.</p>
      ) : undefined}
      onConfirm={async () => onSave(built, profile)}>
      {profiles ? (
        <Choice label="Серверный профиль" value={String(selected?.id)} options={profiles.map((p) => ({ value: String(p.id), label: p.name }))}
          change={(id) => {
            const next = profiles.find((p) => p.id === Number(id))
            if (!next) return
            select(next)
            if (!targets(next.doc).some((t) => t.value === to)) setTo(next.doc.default)
          }} />
      ) : (
        <Tabs value={byPlan ? "plan" : "match"} onValueChange={(v) => mode(v === "plan")}>
          <TabsList className="w-full">
            <TabsTrigger value="match">По условиям</TabsTrigger>
            <TabsTrigger value="plan">По тарифу</TabsTrigger>
          </TabsList>
        </Tabs>
      )}
      {changed && <p role="alert" className="text-sm text-warning">Профиль изменился. Откройте редактор заново и проверьте направление.</p>}
      <div className="grid min-w-0 grid-cols-1 gap-4 sm:grid-cols-2">
        <Field label="Название" id="rl-name">
          <Input id="rl-name" value={name} onChange={(e) => setName(e.target.value)} maxLength={64} placeholder="Необязательно" />
        </Field>
        <Choice label="Направление" value={to} options={directions} change={setTo} />
      </div>
      {byPlan ? (
        <Field label="Тарифы" hint="Правила по тарифам применяются после остальных. До 50 тарифов в правиле.">
          <div className="flex flex-wrap gap-2">
            {plans.map((p) => (
              <CheckChip key={p.id} checked={planIds.includes(p.id)} onChange={(v) => setPlanIds(v ? [...planIds, p.id] : planIds.filter((y) => y !== p.id))}>
                <span className="break-all">{p.name}</span>
              </CheckChip>
            ))}
          </div>
        </Field>
      ) : (
        <RuleConditions state={state} initialSource={initialSource}>
          <Field label="Протокол">
            <div className="flex flex-wrap gap-2">
              {sniffProtocols.map((p) => (
                <CheckChip key={p.value} checked={protocol.includes(p.value)} onChange={(v) => setProtocol(v ? [...protocol, p.value] : protocol.filter((y) => y !== p.value))}>
                  {p.label}
                </CheckChip>
              ))}
            </div>
          </Field>
          <Field label="Вход ноды" id="rl-inbound">
            <Input id="rl-inbound" value={inbound} onChange={(e) => setInbound(e.target.value)} placeholder="Теги через запятую" />
          </Field>
        </RuleConditions>
      )}
      {tooMany && <p className="text-sm text-warning">Не более 1000 значений в каждом списке.</p>}
      {rule?.disabled && <p className="text-xs text-warning">Правило отключено. После исправления включите его вручную в списке.</p>}
    </ActionDialog>
  )
}
