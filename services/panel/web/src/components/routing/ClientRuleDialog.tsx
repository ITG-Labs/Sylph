import { useEffect, useState } from "react"
import { ActionDialog } from "@/components/common/ActionDialog"
import { Input } from "@/components/ui/input"
import { core } from "@/lib/api"
import {
  actionLabels, clientLabels, clientLimit, normalizeRule, reasonLabels, ruleKey, type ClientAction, type ClientIssue, type ClientRule,
} from "@/lib/clientRouting"
import { ApiError, describeError } from "@/lib/errors"
import type { GeoSource } from "@/lib/geo"
import { toggleRule, translateRouting } from "@/lib/routing"
import type { Node } from "@/lib/types"
import { Choice, RuleConditions, useConditions } from "./RuleConditions"
import { replaceRule } from "./RuleState"
import { Field } from "./parts"

export function Compatibility({ issues }: { issues: ClientIssue[] }) {
  return issues.map(({ client, reason }) => (
    <span key={`${client}:${reason}`} className={issues.some((x) => x.client === client && x.skip) ? "text-warning" : "text-muted-foreground"}>
      {clientLabels[client]}: {reasonLabels[reason] ?? reason}
    </span>
  ))
}

export type DraftCheck = { key: string; issues: ClientIssue[][] }

export function issueKey(rules: ClientRule[], version: string) {
  return JSON.stringify({ rules: rules.map(normalizeRule), version })
}

export function useIssues(key: string, cached?: DraftCheck) {
  const [attempt, retry] = useState(0)
  const [result, setResult] = useState<{ key: string; issues?: ClientIssue[][]; error?: string }>()
  const hit = cached?.key === key
  useEffect(() => {
    setResult(undefined)
    if (!key || hit) return
    let active = true
    const timer = setTimeout(async () => {
      try {
        const { rules } = JSON.parse(key)
        const issues = await core.post<ClientIssue[][]>("/v1/admin/client-routing/issues", { rules })
        if (issues.length !== rules.length || !issues.every(Array.isArray)) throw new Error("Не удалось проверить правила")
        if (active) setResult({ key, issues })
      } catch (err) {
        if (active) setResult({ key, error: err instanceof ApiError && err.field ? translateRouting(err.message) : describeError(err) })
      }
    }, 250)
    return () => {
      active = false
      clearTimeout(timer)
    }
  }, [key, attempt, hit])
  const current = hit ? { ...cached, error: undefined } : result?.key === key ? result : undefined
  const status = current?.error
    ? <p role="alert">{current.error} <button type="button" className="underline" onClick={() => retry(attempt + 1)}>Повторить</button></p>
    : key && !current ? <p className="text-muted-foreground">Проверяем совместимость…</p> : null
  return { issues: current?.issues, status }
}

export function ClientRuleDialog({ index, nodes, sources, version, rules, savedIssues, refs, initialSource, missing, revision, locked, onClose, onSave }: {
  index?: number
  nodes: Node[]
  sources: GeoSource[]
  version: string
  rules: ClientRule[]
  savedIssues?: ClientIssue[]
  refs?: string[]
  initialSource?: string
  missing?: string[]
  revision?: number
  locked?: boolean
  onClose: () => void
  onSave: (rule: ClientRule, check: DraftCheck) => void | Promise<void>
}) {
  const rule = index === undefined ? undefined : rules[index]
  const [name, setName] = useState(rule?.name ?? "")
  const [action, setAction] = useState<ClientAction>(rule?.action ?? "direct")
  const [nodeId, setNodeId] = useState(rule?.node_id ? String(rule.node_id) : "")
  const [baseRevision] = useState(revision)
  const changed = revision !== baseRevision
  const state = useConditions("client", sources, rule, refs, missing)
  const built = normalizeRule({
    name, action, node_id: Number(nodeId), ...state.match,
    disabled: rule?.disabled, disabled_reason: rule?.disabled_reason,
  })
  const draft = replaceRule(rules, index, toggleRule(built, true))
  const limit = clientLimit(draft)
  const valid = !locked && !changed && !limit && !!built.name && !state.problem && !state.mixed &&
    (built.domain || built.ip || built.port) && (action !== "node" || !!built.node_id)
  const key = valid ? issueKey(draft, version) : ""
  const { issues, status } = useIssues(key)
  const current = issues?.[index ?? rules.length] ?? (valid && rule && ruleKey(built) === ruleKey(rule) ? savedIssues : undefined)
  return (
    <ActionDialog open wide onOpenChange={onClose} title={rule ? "Изменить правило" : "Новое правило"}
      confirmLabel={rule ? "Сохранить" : "Добавить правило"}
      canConfirm={!!valid && !!issues} onConfirm={async () => { if (issues) await onSave(built, { key, issues }) }}>
      <div className="grid min-w-0 grid-cols-1 gap-4 sm:grid-cols-2">
        <Field label="Название" id="cr-name">
          <Input id="cr-name" value={name} onChange={(e) => setName(e.target.value)} maxLength={64} placeholder="Название правила" />
        </Field>
        <Choice label="Направление" value={action} change={(v) => setAction(v as ClientAction)}
          options={Object.entries(actionLabels).map(([value, label]) => ({ value, label }))} />
        {action === "node" && <Choice label="Нода" value={nodeId} change={setNodeId} options={nodes.map((n) => ({ value: String(n.id), label: n.name }))} />}
      </div>
      <RuleConditions state={state} initialSource={initialSource} />
      <div className="grid min-w-0 grid-cols-1 gap-1 text-xs text-warning empty:hidden [overflow-wrap:anywhere]" aria-live="polite">
        {changed && <p role="alert">Правила изменились. Откройте редактор заново и проверьте актуальную версию.</p>}
        {limit && <p>{limit}</p>}
        {status}
        <Compatibility issues={current?.filter((issue) => !rule?.disabled || issue.reason !== "limits") ?? []} />
        {rule?.disabled && <p>Правило отключено. После исправления включите его вручную в списке.</p>}
      </div>
    </ActionDialog>
  )
}
