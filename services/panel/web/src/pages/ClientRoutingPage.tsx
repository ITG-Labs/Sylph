import { useEffect, useState } from "react"
import { Link } from "react-router"
import { AnimatePresence, motion } from "motion/react"
import { toast } from "sonner"
import { ArrowDown, ArrowLeft, ArrowRight, ArrowUp, Ellipsis, Pencil, Plus, Trash2 } from "lucide-react"
import { ActionDialog } from "@/components/common/ActionDialog"
import { PageHeader } from "@/components/layout/PageHeader"
import { LoadError, LoadingBlock } from "@/components/common/QueryState"
import { Empty, Section } from "@/components/common/Section"
import { ClientRuleDialog, Compatibility, DraftIssueCheck, issueKey } from "@/components/routing/ClientRuleDialog"
import { RuleTokens } from "@/components/routing/RuleConditions"
import { catalogVersion, draftRules, missingConditions, originalIndex, replaceRule, RuleWarning, useRoutingGate, useRuleLink } from "@/components/routing/RuleState"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { Switch } from "@/components/ui/switch"
import { core } from "@/lib/api"
import { actionLabels, clientLimit, issuesFor, maxClientRules, moveRule, putBody, ruleKey, type ClientIssue, type ClientRoutingView, type ClientRule } from "@/lib/clientRouting"
import { ApiError, describeError } from "@/lib/errors"
import { useClientRouting, useInvalidate, useNodes } from "@/lib/queries"
import { describeRoutingError, toggleRule, translateRouting } from "@/lib/routing"
import { useQueryClient } from "@tanstack/react-query"

function fieldIndex(field: string): number | null {
  const m = /^rules\[(\d+)\]/.exec(field)
  return m ? Number(m[1]) : null
}

export function ClientRoutingPage() {
  const routing = useClientRouting()
  const nodes = useNodes()
  const { ready, notice, catalog } = useRoutingGate("client")
  const invalidate = useInvalidate()
  const qc = useQueryClient()
  const [draft, setDraft] = useState<ClientRule[] | null>(null)
  const [dialog, setDialog] = useState<{ index?: number; deleting?: boolean } | null>(null)
  const [saving, setSaving] = useState(false)
  const [fieldError, setFieldError] = useState<{ index: number | null; text: string } | null>(null)
  const [base, setBase] = useState<ClientRoutingView>()
  const [checks, setChecks] = useState<Map<string, ClientIssue[]>>(new Map())
  const [conflict, setConflict] = useState(false)
  const saved = routing.data
  const version = catalogVersion(catalog, saved?.geo)
  useEffect(() => { setChecks(new Map()) }, [version])
  const dirty = !!base && !!draft && JSON.stringify(draft.map(ruleKey)) !== JSON.stringify(base.rules.map(ruleKey))
  const reset = (doc: ClientRoutingView) => {
    setBase(doc)
    setDraft(draftRules(doc.rules))
    setChecks(new Map())
    setFieldError(null)
    setConflict(false)
  }

  useEffect(() => {
    if (saved && !dirty && !dialog && base !== saved) reset(saved)
  }, [saved, dirty, base, dialog])
  useRuleLink(catalog && !routing.isFetching && (dirty || base === saved) ? draft ?? undefined : undefined, (index) => setDialog({ index }))

  if (routing.isPending) return <LoadingBlock rows={4} />
  if (routing.isError && !saved) return <LoadError error={routing.error} onRetry={() => routing.refetch()} />
  if (!saved || !draft || !base) return <LoadingBlock rows={4} />

  const rules = draft
  const stale = conflict || saved.revision !== base.revision
  const view = stale ? base : saved
  const locked = !ready || saving
  const remember = (key: string, issues: ClientIssue[]) => setChecks((prev) => new Map(prev).set(key, issues))
  const compatibility = rules.map((rule) => {
    if (rule.disabled) return null
    const savedCheck = issuesFor(view, rule, originalIndex(rule))
    if (savedCheck.checked) return { issues: savedCheck.issues }
    const key = issueKey(rule, version)
    return { key, issues: checks.get(key) }
  })
  const checking = compatibility.some((check) => check && !check.issues)
  const problem = stale ? "Правила изменились. Нажмите «Отменить», чтобы загрузить актуальную версию." : clientLimit(rules)
  const warning = problem ?? (fieldError?.index === null ? fieldError.text : null)
  const current = dialog?.index !== undefined ? rules[dialog.index] : undefined
  const update = (next: ClientRule[]) => {
    setFieldError(null)
    setDraft(next)
  }
  const nodeName = (id?: number) => nodes.data?.find((n) => n.id === id)?.name ?? `нода ${id}`
  const overlapsOf = (i: number) => (dirty ? [] : saved.overlaps.filter((o) => o.rule === i))

  const save = async () => {
    setSaving(true)
    setFieldError(null)
    try {
      const next = await core.put<ClientRoutingView>("/v1/admin/client-routing", putBody(rules, base.revision))
      qc.setQueryData(["client-routing"], next)
      reset(next)
      await invalidate(["geo-catalog"])
      toast.success("Правила сохранены — клиенты получат их при следующем обновлении подписки")
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        if (err.field !== "geo") setConflict(true)
        toast.error(describeRoutingError(err) ?? describeError(err))
        await invalidate(["client-routing"], ["geo-catalog"])
      } else if (err instanceof ApiError && err.field) {
        setFieldError({ index: fieldIndex(err.field), text: translateRouting(err.message) })
        toast.error(describeRoutingError(err) ?? describeError(err))
      } else {
        toast.error(describeError(err))
      }
    } finally {
      setSaving(false)
    }
  }

  return (
    <div className={dirty ? "pb-40" : undefined}>
      <Link to="/routing" className="glass-pill mb-4 inline-flex h-8 items-center gap-1.5 rounded-full pr-3.5 pl-2.5 text-sm text-muted-foreground transition-[background-color,color,scale] duration-200 hover:bg-white/16 hover:text-foreground active:scale-[0.96]">
        <ArrowLeft className="size-4" />
        Маршрутизация
      </Link>
      <PageHeader
        title="Клиентский роутинг"
        description="Happ, ITG Ray, SimpleXray и Incy"
        actions={
          <Button onClick={() => setDialog({})} disabled={locked || rules.length >= maxClientRules}>
            <Plus />
            Правило
          </Button>
        }
      />

      {notice}
      {routing.isError && <LoadError error={routing.error} onRetry={() => routing.refetch()} />}

      <Section title="Правила" description="проверяются сверху вниз; первое подошедшее правило решает, куда пойдёт трафик">
        {rules.length === 0 ? (
          <Empty>Правил нет — клиенты получают подписку без роутинга</Empty>
        ) : (
          <div className="flex flex-col gap-2">
            {rules.map((r, i) => {
              const check = compatibility[i]
              const missing = missingConditions(r, view.missing)
              const edit = () => setDialog({ index: i })
              const err = fieldError && fieldError.index === i ? fieldError.text : null
              return (
                <article key={i} className="well flex min-w-0 flex-col gap-2 rounded-xl p-3 [overflow-wrap:anywhere] sm:flex-row sm:items-center">
                  <div className="flex min-w-0 flex-1 flex-col gap-1.5">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="flex size-6 shrink-0 items-center justify-center rounded-full bg-white/8 text-xs tabular-nums text-muted-foreground">{i + 1}</span>
                      <span className="text-sm font-medium">{r.name}</span>
                      <ArrowRight className="size-3.5 text-muted-foreground" />
                      <Badge className="max-w-full whitespace-normal" variant={r.disabled ? "secondary" : r.action === "block" ? "destructive" : r.action === "direct" ? "success" : "info"}>
                        {r.disabled ? "Отключено" : r.action === "node" ? `${actionLabels.node} ${nodeName(r.node_id)}` : actionLabels[r.action]}
                      </Badge>
                    </div>
                    <div className="flex flex-col gap-1.5 text-xs sm:pl-8">
                      <RuleTokens values={[...(r.domain ?? []), ...(r.ip ?? []), r.port || "", r.network?.toUpperCase() || ""].filter(Boolean)} missing={missing} />
                      <RuleWarning missing={missing} automatic={!!r.disabled_reason} edit={edit} />
                      {check?.issues && <Compatibility issues={check.issues} />}
                      {ready && check?.key && !check.issues && <DraftIssueCheck checkKey={check.key} onChecked={(issues) => remember(check.key, issues)} />}
                      {overlapsOf(i).map((o) => (
                        <span key={`${o.earlier}-${o.value}`} className="text-warning">
                          пересекается с правилом «{saved.rules[o.earlier]?.name}» по <span className="font-mono">{o.value}</span>: в Happ, Incy и SimpleXray порядок между действиями не сохраняется
                        </span>
                      ))}
                      {err && <span className="text-destructive">{err}</span>}
                    </div>
                  </div>
                  <div className="flex shrink-0 items-center gap-1 self-end sm:self-center">
                    <Switch aria-label={`Включить ${r.name}`} disabled={locked || !!missing.length} checked={!r.disabled}
                      onCheckedChange={(enabled) => update(replaceRule(rules, i, toggleRule(r, enabled)))} />
                    <Button variant="ghost" size="icon-sm" aria-label="Изменить правило" disabled={locked} onClick={edit}>
                      <Pencil />
                    </Button>
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <Button variant="ghost" size="icon-sm" disabled={locked} aria-label={`Действия · ${r.name}`}><Ellipsis /></Button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end" collisionPadding={10}>
                        <DropdownMenuItem disabled={i === 0} onSelect={() => update(moveRule(rules, i, i - 1))}><ArrowUp />Выше</DropdownMenuItem>
                        <DropdownMenuItem disabled={i === rules.length - 1} onSelect={() => update(moveRule(rules, i, i + 1))}><ArrowDown />Ниже</DropdownMenuItem>
                        <DropdownMenuSeparator />
                        <DropdownMenuItem variant="destructive" onSelect={() => setDialog({ index: i, deleting: true })}><Trash2 />Удалить</DropdownMenuItem>
                      </DropdownMenuContent>
                    </DropdownMenu>
                  </div>
                </article>
              )
            })}
          </div>
        )}
      </Section>

      <AnimatePresence>
        {dirty && (
          <motion.div
            initial={{ y: 40, opacity: 0 }}
            animate={{ y: 0, opacity: 1 }}
            exit={{ y: 40, opacity: 0 }}
            transition={{ type: "spring", bounce: 0.25, duration: 0.5 }}
            className="glass-strong fixed inset-x-3 bottom-3 z-40 mx-auto flex max-w-3xl flex-col gap-2 rounded-3xl p-3 sm:flex-row sm:items-center lg:left-[17.5rem]"
          >
            <div className="min-w-0 flex-1 px-2 text-sm">{warning ? <span role="alert" className="text-warning">{warning}</span> : "Есть несохранённые изменения"}</div>
            <div className="flex gap-2 max-sm:justify-end">
              <Button
                variant="ghost"
                disabled={saving}
                onClick={() => reset(saved)}
              >
                Отменить
              </Button>
              <Button onClick={save} disabled={locked || !!problem || checking}>
                Сохранить
              </Button>
            </div>
          </motion.div>
        )}
      </AnimatePresence>

      {dialog && (dialog.deleting ? (
        <ActionDialog open title="Удалить правило?" description={<span className="break-all">{current?.name}</span>} destructive confirmLabel="Удалить"
          onOpenChange={() => setDialog(null)} onConfirm={async () => update(rules.filter((_, k) => k !== dialog.index))} />
      ) : <ClientRuleDialog
        onClose={() => setDialog(null)}
        rule={current}
        nodes={nodes.data ?? []}
        locked={locked}
        sources={catalog?.sources ?? []}
        version={version}
        otherRules={rules.filter((_, i) => i !== dialog.index)}
        missing={current ? missingConditions(current, view.missing) : []}
        savedIssues={current ? issuesFor(view, current, originalIndex(current)).issues : []}
        onSave={(r, issues) => {
          remember(issueKey(r, version), issues)
          update(replaceRule(rules, dialog.index, r))
        }}
      />)}
    </div>
  )
}
