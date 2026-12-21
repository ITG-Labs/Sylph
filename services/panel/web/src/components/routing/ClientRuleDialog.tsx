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
import { Field } from "./parts"

export function Compatibility({ issues }: { issues: ClientIssue[] }) {
  return issues.map(({ client, reason }) => (
    <span key={`${client}:${reason}`} className={issues.some((x) => x.client === client && x.skip) ? "text-warning" : "text-muted-foreground"}>
      {clientLabels[client]}: {reasonLabels[reason] ?? reason}
    </span>
  ))
}

export function issueKey(rule: ClientRule, version: string) {
  return JSON.stringify({ rule: normalizeRule(toggleRule(rule, true)), version })
}

function useIssues(key: string) {
  const [attempt, retry] = useState(0)
  const [result, setResult] = useState<{ key: string; issues?: ClientIssue[]; error?: string }>()
  useEffect(() => {
    setResult(undefined)
    if (!key) return
    let active = true
    const timer = setTimeout(async () => {
      try {
        const { rule } = JSON.parse(key)
        const issues = await core.post<ClientIssue[]>("/v1/admin/client-routing/issues", { rule })
        if (active) setResult({ key, issues })
      } catch (err) {
        if (active) setResult({ key, error: err instanceof ApiError && err.field ? translateRouting(err.message) : describeError(err) })
      }
    }, 250)
    return () => {
      active = false
      clearTimeout(timer)
    }
  }, [key, attempt])
  const current = result?.key === key ? result : undefined
  const status = current?.error
    ? <p role="alert">{current.error} <button type="button" className="underline" onClick={() => retry(attempt + 1)}>Повторить</button></p>
    : key && !current ? <p className="text-muted-foreground">Проверяем совместимость…</p> : null
  return { issues: current?.issues, status }
}

export function DraftIssueCheck({ checkKey, onChecked }: { checkKey: string; onChecked: (issues: ClientIssue[]) => void }) {
  const { issues, status } = useIssues(checkKey)
  useEffect(() => {
    if (issues) onChecked(issues)
  }, [issues, onChecked])
  return <div aria-live="polite" className="text-warning">{status}</div>
}

export function ClientRuleDialog({ rule, nodes, sources, version, otherRules, savedIssues, refs, initialSource, missing, revision, locked, onClose, onSave }: {
  rule?: ClientRule
  nodes: Node[]
  sources: GeoSource[]
  version: string
  otherRules: ClientRule[]
  savedIssues?: ClientIssue[]
  refs?: string[]
  initialSource?: string
  missing?: string[]
  revision?: number
  locked?: boolean
  onClose: () => void
  onSave: (rule: ClientRule, issues: ClientIssue[]) => void | Promise<void>
}) {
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
  const limit = clientLimit([...otherRules, built])
  const valid = !locked && !changed && !limit && !!built.name && !state.problem && !state.mixed &&
    (built.domain || built.ip || built.port) && (action !== "node" || !!built.node_id)
  const { issues, status } = useIssues(valid ? issueKey(built, version) : "")
  const limits = rule && ruleKey(built) === ruleKey(rule) ? savedIssues?.filter((x) => x.reason === "limits") ?? [] : []
  return (
    <ActionDialog open wide onOpenChange={onClose} title={rule ? "Изменить правило" : "Новое правило"}
      confirmLabel={rule ? "Сохранить" : "Добавить правило"}
      canConfirm={!!valid && !!issues} onConfirm={async () => onSave(built, issues ?? [])}>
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
        <Compatibility issues={[...(issues ?? []), ...limits]} />
        {rule?.disabled && <p>Правило отключено. После исправления включите его вручную в списке.</p>}
      </div>
    </ActionDialog>
  )
}
