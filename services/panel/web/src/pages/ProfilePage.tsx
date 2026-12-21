import { useEffect, useState } from "react"
import { Link, useNavigate, useParams } from "react-router"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { AnimatePresence, motion } from "motion/react"
import { ArrowDown, ArrowLeft, ArrowRight, ArrowUp, LayoutTemplate, Pencil, Plus, Trash2, TriangleAlert } from "lucide-react"
import { PageHeader } from "@/components/layout/PageHeader"
import { ActionDialog } from "@/components/common/ActionDialog"
import { CopyButton } from "@/components/common/CopyButton"
import { LoadError, LoadingBlock } from "@/components/common/QueryState"
import { Empty, Section } from "@/components/common/Section"
import { BalancerDialog } from "@/components/routing/BalancerDialog"
import { OutboundDialog } from "@/components/routing/OutboundDialog"
import { Field } from "@/components/routing/parts"
import { RuleDialog } from "@/components/routing/RuleDialog"
import { draftRules, missingConditions, replaceRule, RuleWarning, useRoutingGate, useRuleLink } from "@/components/routing/RuleState"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Switch } from "@/components/ui/switch"
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { core, qs } from "@/lib/api"
import { ApiError, describeError } from "@/lib/errors"
import { fmtDateTime, plural } from "@/lib/format"
import { useInvalidate, useNodes, usePlans } from "@/lib/queries"
import {
  changedCascades,
  describeRoutingError,
  docProblems,
  isPlanRule,
  kindLabels,
  maxServerRules,
  normalizeDoc,
  orderRules,
  outboundSummary,
  renameTag,
  restartsXray,
  ruleChips,
  ruleTemplates,
  strategies,
  targets,
  toggleRule,
  usages,
  warningText,
  type Balancer,
  type Outbound,
  type Profile,
  type Rule,
  type RoutingDoc,
} from "@/lib/routing"

type Dialog =
  | { kind: "outbound"; index?: number }
  | { kind: "delOutbound"; index: number }
  | { kind: "balancer"; index?: number }
  | { kind: "delBalancer"; index: number }
  | { kind: "rule"; index?: number }
  | { kind: "save" }
  | { kind: "delete" }

async function loadProfile(id: string): Promise<Profile> {
  const p = await core.get<Profile>(`/v1/admin/profiles/${id}`)
  return { ...p, doc: normalizeDoc(p.doc) }
}

function Target({ doc, tag }: { doc: RoutingDoc; tag: string }) {
  const balancer = doc.balancers.some((b) => b.tag === tag)
  const o = doc.outbounds.find((x) => x.tag === tag)
  if (!balancer && !o) return <Badge variant="destructive">не выбрано</Badge>
  return (
    <Badge variant={o?.kind === "block" ? "destructive" : balancer ? "info" : "default"} className="max-w-full font-mono break-all whitespace-normal">
      {tag}
    </Badge>
  )
}

export function ProfilePage() {
  const { id = "" } = useParams()
  return <ProfileEditor key={id} id={id} />
}

function ProfileEditor({ id }: { id: string }) {
  const navigate = useNavigate()
  const qc = useQueryClient()
  const invalidate = useInvalidate()
  const nodes = useNodes()
  const plans = usePlans()
  const { ready, notice, catalog } = useRoutingGate("server")
  const profile = useQuery({ queryKey: ["profile", id], queryFn: () => loadProfile(id) })
  const [draft, setDraft] = useState<RoutingDoc | null>(null)
  const [name, setName] = useState("")
  const [dialog, setDialog] = useState<Dialog | null>(null)
  const [tab, setTab] = useState("setup")

  const saved = profile.data
  const [base, setBase] = useState<Profile>()
  const [conflict, setConflict] = useState(false)
  const dirty = !!base && !!draft && (JSON.stringify(draft) !== JSON.stringify(base.doc) || name.trim() !== base.name)
  const reset = (p: Profile) => {
    setBase(p)
    setDraft({ ...p.doc, rules: draftRules(p.doc.rules) })
    setName(p.name)
    setConflict(false)
  }

  useEffect(() => {
    if (saved && !dirty && !dialog && base !== saved) reset(saved)
  }, [saved, base, dirty, dialog])

  useRuleLink(catalog && !profile.isFetching && (dirty || base === saved) ? draft?.rules : undefined, (index) => {
    setTab("setup")
    setDialog({ kind: "rule", index })
  })

  useEffect(() => {
    if (!dirty) return
    const warn = (e: BeforeUnloadEvent) => e.preventDefault()
    window.addEventListener("beforeunload", warn)
    return () => window.removeEventListener("beforeunload", warn)
  }, [dirty])

  if (profile.isPending) return <LoadingBlock rows={4} />
  if (profile.isError && !saved) return <LoadError error={profile.error} onRetry={() => profile.refetch()} />
  if (!saved || !draft || !base) return <LoadingBlock rows={4} />

  const doc = draft
  const nodeName = (nid: number) => nodes.data?.find((n) => n.id === nid)?.name ?? `нода ${nid}`
  const planName = (pid: number) => plans.data?.find((p) => p.id === pid)?.name ?? `тариф ${pid}`
  const close = (v: boolean) => !v && setDialog(null)
  const update = (fn: (d: RoutingDoc) => RoutingDoc) => setDraft((d) => (d ? fn({ ...d, rules: [...d.rules] }) : d))
  const stale = conflict || base.revision !== saved.revision
  const view = stale ? base : saved
  const problems = stale ? ["Профиль изменился. Нажмите «Отменить», чтобы загрузить актуальную версию."] : docProblems(doc)
  const general = doc.rules.map((r, i) => ({ r, i })).filter(({ r }) => !isPlanRule(r))
  const byPlan = doc.rules.map((r, i) => ({ r, i })).filter(({ r }) => isPlanRule(r))
  const leastPing = doc.balancers.some((b) => b.strategy === "leastPing")
  const restart = restartsXray(saved.doc, doc)
  const exits = saved.nodes > 0 ? changedCascades(saved.doc, doc) : []

  const move = (i: number, d: -1 | 1) =>
    update((x) => {
      const j = i + d
      if (j < 0 || j >= x.rules.length || isPlanRule(x.rules[i]) !== isPlanRule(x.rules[j])) return x
      ;[x.rules[i], x.rules[j]] = [x.rules[j], x.rules[i]]
      return x
    })

  const ruleRow = ({ r, i }: { r: Rule; i: number }, first: boolean, last: boolean) => {
    const missing = missingConditions(r, view.missing)
    const edit = () => setDialog({ kind: "rule", index: i })
    return <article key={i} className="well flex min-w-0 flex-col gap-2 rounded-xl p-3 sm:flex-row sm:items-center">
      <div className="flex min-w-0 flex-1 flex-col gap-1.5">
        <div className="flex flex-wrap items-center gap-2">
          <span className="flex size-6 shrink-0 items-center justify-center rounded-full bg-white/8 text-xs tabular-nums text-muted-foreground">{i + 1}</span>
          <span className="text-sm font-medium break-all">{r.name || "без названия"}</span>
          <ArrowRight className="size-3.5 text-muted-foreground" />
          <Target doc={doc} tag={r.to} />
          {r.disabled && <Badge variant="secondary">Отключено</Badge>}
        </div>
        <div className="flex flex-wrap gap-1.5 pl-8">
          {ruleChips(r, planName).map((c) => (
            <span key={c.label} className="inline-flex max-w-full items-center gap-1 rounded-full bg-white/6 px-2.5 py-0.5 text-xs">
              <span className="shrink-0 whitespace-nowrap text-muted-foreground">{c.label}</span>
              <span className="min-w-0 truncate font-mono">{c.value}</span>
            </span>
          ))}
        </div>
        <RuleWarning missing={missing} automatic={!!r.disabled_reason} edit={edit} />
      </div>
      <div className="flex shrink-0 flex-wrap items-center gap-1 self-end sm:self-center">
        <Switch aria-label={`Включить ${r.name || `правило ${i + 1}`}`} checked={!r.disabled} disabled={!!missing.length || !ready}
          onCheckedChange={(enabled) => update((x) => ({ ...x, rules: replaceRule(x.rules, i, toggleRule(r, enabled)) }))} />
        <Button variant="ghost" size="icon-sm" aria-label="Выше" disabled={first} onClick={() => move(i, -1)}>
          <ArrowUp />
        </Button>
        <Button variant="ghost" size="icon-sm" aria-label="Ниже" disabled={last} onClick={() => move(i, 1)}>
          <ArrowDown />
        </Button>
        <Button variant="ghost" size="icon-sm" aria-label="Изменить правило" onClick={edit}>
          <Pencil />
        </Button>
        <Button variant="ghost" size="icon-sm" aria-label="Удалить правило" onClick={() => update((x) => ({ ...x, rules: x.rules.filter((_, k) => k !== i) }))}>
          <Trash2 />
        </Button>
      </div>
    </article>
  }

  const outboundDialog = dialog?.kind === "outbound" ? dialog : null
  const balancerDialog = dialog?.kind === "balancer" ? dialog : null
  const ruleDialog = dialog?.kind === "rule" ? dialog : null
  const delOutbound = dialog?.kind === "delOutbound" ? doc.outbounds[dialog.index] : undefined
  const delBalancer = dialog?.kind === "delBalancer" ? doc.balancers[dialog.index] : undefined

  return (
    <div className={`min-w-0 [overflow-wrap:anywhere] max-sm:[&_[data-slot=card-header]]:flex max-sm:[&_[data-slot=card-header]]:flex-col max-sm:[&_[data-slot=card-action]]:mt-1.5 max-sm:[&_[data-slot=card-action]]:max-w-full max-sm:[&_[data-slot=card-action]>div]:flex-wrap ${dirty ? "pb-40" : ""}`}>
      <Link to="/routing" className="glass-pill mb-4 inline-flex h-8 items-center gap-1.5 rounded-full pr-3.5 pl-2.5 text-sm text-muted-foreground transition-[background-color,color,scale] duration-200 hover:bg-white/16 hover:text-foreground active:scale-[0.96]">
        <ArrowLeft className="size-4" />
        Маршрутизация
      </Link>
      <PageHeader
        title={saved.name}
        description={
          <>
            {saved.nodes === 0 ? "не назначен ни одной ноде" : `на ${saved.nodes} ${plural(saved.nodes, "ноде", "нодах", "нодах")}`} · изменён {fmtDateTime(saved.updated_at)}
          </>
        }
        actions={
          <>
            <Tabs value={tab} onValueChange={setTab}>
              <TabsList>
                <TabsTrigger value="setup">Настройка</TabsTrigger>
                <TabsTrigger value="json">JSON</TabsTrigger>
              </TabsList>
            </Tabs>
            <Button variant="outline" disabled={!ready || stale} onClick={() => setDialog({ kind: "delete" })}>
              <Trash2 />
              Удалить
            </Button>
          </>
        }
      />
      {notice}
      {profile.isError && <LoadError error={profile.error} onRetry={() => profile.refetch()} />}

      {(saved.warnings?.length ?? 0) > 0 && (
        <div className="tint-rim mb-4 flex gap-3 rounded-2xl border border-warning/25 bg-warning/[0.07] p-4 text-sm">
          <TriangleAlert className="mt-0.5 size-4 shrink-0 text-warning" />
          <div className="flex min-w-0 flex-col gap-1">
            {saved.warnings!.map((w) => (
              <div key={`${w.outbound}-${w.node_id}`}>{warningText(w, nodeName)}</div>
            ))}
          </div>
        </div>
      )}

      {tab === "json" ? (
        <PreviewPanel profile={saved} nodes={nodes.data ?? []} dirty={dirty} />
      ) : (
        <fieldset disabled={!ready} className="grid min-w-0 grid-cols-1 gap-4 xl:grid-cols-3">
          <div className="flex min-w-0 flex-col gap-4 xl:col-span-2">
            <Section
              title="Правила"
              description="xray проверяет правила сверху вниз и применяет первое подходящее"
              action={
                <div className="flex gap-2">
                  <DropdownMenu>
                    <DropdownMenuTrigger asChild>
                      <Button size="sm" variant="secondary" disabled={doc.rules.length >= maxServerRules}>
                        <LayoutTemplate />
                        Шаблон
                      </Button>
                    </DropdownMenuTrigger>
                    <DropdownMenuContent align="end" collisionPadding={10} className="max-w-[min(20rem,100vw-1.5rem)]">
                      {ruleTemplates.map((t) => (
                        <DropdownMenuItem key={t.id} disabled={doc.rules.length + t.rules(doc).length > maxServerRules} onSelect={() => update((x) => ({ ...x, rules: orderRules([...x.rules, ...t.rules(x)]) }))} className="flex-col items-start gap-0.5">
                          <span className="font-medium">{t.label}</span>
                          <span className="text-xs text-muted-foreground">{t.hint}</span>
                        </DropdownMenuItem>
                      ))}
                    </DropdownMenuContent>
                  </DropdownMenu>
                  <Button size="sm" disabled={!ready || doc.rules.length >= maxServerRules} onClick={() => setDialog({ kind: "rule" })}>
                    <Plus />
                    Правило
                  </Button>
                </div>
              }
            >
              {doc.rules.length === 0 ? (
                <Empty>Правил нет; весь трафик направляется по правилу для остального трафика</Empty>
              ) : (
                <div className="flex flex-col gap-2">
                  {general.map((x, k) => ruleRow(x, k === 0, k === general.length - 1))}
                  {byPlan.length > 0 && (
                    <>
                      <div className="mt-2 px-1 text-xs font-medium tracking-wide text-muted-foreground uppercase">правила по тарифам применяются после остальных и изменяются без перезапуска xray</div>
                      {byPlan.map((x, k) => ruleRow(x, k === 0, k === byPlan.length - 1))}
                    </>
                  )}
                </div>
              )}
            </Section>

            <Section
              title="Выходы"
              description="направления, в которые правила могут отправлять трафик"
              action={
                <Button size="sm" onClick={() => setDialog({ kind: "outbound" })}>
                  <Plus />
                  Выход
                </Button>
              }
            >
              {doc.outbounds.length === 0 ? (
                <Empty>Выходов нет; нужен хотя бы один выход</Empty>
              ) : (
                <div className="grid grid-cols-1 gap-2 lg:grid-cols-2">
                  {doc.outbounds.map((o, i) => (
                    <div key={o.tag} className="well flex items-start gap-2 rounded-xl p-3">
                      <div className="min-w-0 flex-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="font-mono text-sm font-medium">{o.tag}</span>
                          <Badge variant={o.kind === "block" ? "destructive" : o.kind === "cascade" ? "info" : "secondary"}>{kindLabels[o.kind]}</Badge>
                          {o.proxy?.has_secret && <Badge variant="outline">секрет сохранён</Badge>}
                        </div>
                        <div className="mt-1 truncate text-xs text-muted-foreground">{outboundSummary(o, nodeName)}</div>
                      </div>
                      <Button variant="ghost" size="icon-sm" aria-label="Изменить выход" onClick={() => setDialog({ kind: "outbound", index: i })}>
                        <Pencil />
                      </Button>
                      <Button variant="ghost" size="icon-sm" aria-label="Удалить выход" onClick={() => setDialog({ kind: "delOutbound", index: i })}>
                        <Trash2 />
                      </Button>
                    </div>
                  ))}
                </div>
              )}
            </Section>
          </div>

          <div className="flex min-w-0 flex-col gap-4">
            <Section title="Профиль">
              <div className="flex flex-col gap-4">
                <Field id="pf-name" label="Название">
                  <Input id="pf-name" value={name} onChange={(e) => setName(e.target.value)} maxLength={64} />
                </Field>
                <div className="flex flex-col gap-2">
                  <div className="text-sm font-medium">Ноды</div>
                  {saved.node_ids.length === 0 ? (
                    <p className="text-xs text-muted-foreground">профиль назначается на странице ноды</p>
                  ) : (
                    <div className="flex flex-wrap gap-1.5">
                      {saved.node_ids.map((nid) => (
                        <Link key={nid} to={`/nodes/${nid}`} className="glass-pill inline-flex min-h-7 max-w-full items-center rounded-full px-3 text-sm break-all transition hover:bg-white/16">
                          {nodeName(nid)}
                        </Link>
                      ))}
                    </div>
                  )}
                </div>
              </div>
            </Section>

            <Section title="Остальной трафик" description="трафик, не подходящий ни под одно правило">
              <Select value={doc.default} onValueChange={(v) => update((x) => ({ ...x, default: v }))}>
                <SelectTrigger>
                  <SelectValue placeholder="Выберите выход" />
                </SelectTrigger>
                <SelectContent>
                  {targets(doc).map((t) => (
                    <SelectItem key={t.value} value={t.value}>
                      {t.label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </Section>

            <Section
              title="Балансировщики"
              description="группа выходов под одним тегом"
              action={
                <Button size="sm" variant="secondary" onClick={() => setDialog({ kind: "balancer" })} disabled={doc.outbounds.length < 2}>
                  <Plus />
                  Балансировщик
                </Button>
              }
            >
              {doc.balancers.length === 0 ? (
                <p className="text-sm text-muted-foreground">нет</p>
              ) : (
                <div className="flex flex-col gap-2">
                  {doc.balancers.map((b, i) => (
                    <div key={b.tag} className="well flex items-start gap-2 rounded-xl p-3">
                      <div className="min-w-0 flex-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="font-mono text-sm font-medium">{b.tag}</span>
                          <Badge variant="info">{strategies.find((s) => s.value === b.strategy)?.label}</Badge>
                        </div>
                        <div className="mt-1 text-xs break-words text-muted-foreground">
                          {b.outbounds.join(" · ")}
                          {b.fallback && ` · запасной ${b.fallback}`}
                        </div>
                      </div>
                      <Button variant="ghost" size="icon-sm" aria-label="Изменить балансировщик" onClick={() => setDialog({ kind: "balancer", index: i })}>
                        <Pencil />
                      </Button>
                      <Button variant="ghost" size="icon-sm" aria-label="Удалить балансировщик" onClick={() => setDialog({ kind: "delBalancer", index: i })}>
                        <Trash2 />
                      </Button>
                    </div>
                  ))}
                </div>
              )}
            </Section>

            {leastPing && (
              <Section title="Проверка задержки" description="для стратегии «Наименьшая задержка»: xray периодически запрашивает ссылку через каждый выход">
                <div className="grid grid-cols-[1fr_6rem] gap-3">
                  <Field id="pr-url" label="Ссылка">
                    <Input id="pr-url" value={doc.probe.url} onChange={(e) => update((x) => ({ ...x, probe: { ...x.probe, url: e.target.value } }))} className="font-mono text-xs" />
                  </Field>
                  <Field id="pr-int" label="Каждые">
                    <Input id="pr-int" value={doc.probe.interval} onChange={(e) => update((x) => ({ ...x, probe: { ...x.probe, interval: e.target.value } }))} className="font-mono text-xs" />
                  </Field>
                </div>
              </Section>
            )}
          </div>
        </fieldset>
      )}

      <AnimatePresence>
        {dirty && (
          <motion.div
            initial={{ y: 40, opacity: 0 }}
            animate={{ y: 0, opacity: 1 }}
            exit={{ y: 40, opacity: 0 }}
            transition={{ type: "spring", bounce: 0.25, duration: 0.5 }}
            className="glass-strong fixed inset-x-3 bottom-3 z-40 mx-auto flex max-w-3xl flex-col gap-2 rounded-3xl p-3 sm:flex-row sm:items-center lg:left-[17.5rem]"
          >
            <div className="min-w-0 flex-1 px-2 text-sm">
              {problems.length > 0 ? <span className="text-warning">{problems[0]}</span> : <span>Есть несохранённые изменения</span>}
            </div>
            <div className="flex gap-2 max-sm:justify-end">
              <Button
                variant="ghost"
                onClick={() => reset(saved)}
              >
                Отменить
              </Button>
              <Button onClick={() => setDialog({ kind: "save" })} disabled={!ready || problems.length > 0 || name.trim() === ""}>
                Сохранить
              </Button>
            </div>
          </motion.div>
        )}
      </AnimatePresence>

      <OutboundDialog
        open={!!outboundDialog}
        onOpenChange={close}
        doc={doc}
        outbound={outboundDialog?.index !== undefined ? doc.outbounds[outboundDialog.index] : undefined}
        nodes={nodes.data ?? []}
        profileNodes={saved.node_ids}
        onSave={(o: Outbound) =>
          update((x) => {
            if (outboundDialog?.index === undefined) return { ...x, outbounds: [...x.outbounds, o], default: x.default || o.tag }
            const old = x.outbounds[outboundDialog.index].tag
            const next = renameTag(x, old, o.tag)
            next.outbounds = x.outbounds.map((e, k) => (k === outboundDialog.index ? o : e))
            return next
          })
        }
      />
      <ActionDialog
        open={!!delOutbound}
        onOpenChange={close}
        title={`Удалить выход ${delOutbound?.tag ?? ""}`}
        consequences={delOutbound && usages(doc, delOutbound.tag).length > 0 ? <p>Выход используется: {usages(doc, delOutbound.tag).join(", ")}. Сначала измените направление.</p> : undefined}
        destructive
        canConfirm={!!delOutbound && usages(doc, delOutbound.tag).length === 0}
        confirmLabel="Удалить"
        onConfirm={async () => {
          if (dialog?.kind !== "delOutbound") return
          const i = dialog.index
          update((x) => ({ ...x, outbounds: x.outbounds.filter((_, k) => k !== i) }))
        }}
      />
      <BalancerDialog
        open={!!balancerDialog}
        onOpenChange={close}
        doc={doc}
        balancer={balancerDialog?.index !== undefined ? doc.balancers[balancerDialog.index] : undefined}
        onSave={(b: Balancer) =>
          update((x) => {
            if (balancerDialog?.index === undefined) return { ...x, balancers: [...x.balancers, b] }
            const next = renameTag(x, x.balancers[balancerDialog.index].tag, b.tag)
            next.balancers = next.balancers.map((e, k) => (k === balancerDialog.index ? b : e))
            return next
          })
        }
      />
      <ActionDialog
        open={!!delBalancer}
        onOpenChange={close}
        title={`Удалить балансировщик ${delBalancer?.tag ?? ""}`}
        consequences={delBalancer && usages(doc, delBalancer.tag).length > 0 ? <p>Балансировщик используется: {usages(doc, delBalancer.tag).join(", ")}. Сначала измените направление.</p> : undefined}
        destructive
        canConfirm={!!delBalancer && usages(doc, delBalancer.tag).length === 0}
        confirmLabel="Удалить"
        onConfirm={async () => {
          if (dialog?.kind !== "delBalancer") return
          const i = dialog.index
          update((x) => ({ ...x, balancers: x.balancers.filter((_, k) => k !== i) }))
        }}
      />
      {ruleDialog && <RuleDialog
        onClose={() => close(false)}
        doc={doc}
        rule={ruleDialog.index !== undefined ? doc.rules[ruleDialog.index] : undefined}
        missing={ruleDialog.index !== undefined ? missingConditions(doc.rules[ruleDialog.index], view.missing) : []}
        plans={plans.data ?? []}
        sources={catalog?.sources ?? []}
        locked={!ready}
        onSave={(r: Rule) =>
          update((x) => ({
            ...x,
            rules: orderRules(replaceRule(x.rules, ruleDialog.index, r)),
          }))
        }
      />}
      <ActionDialog
        open={dialog?.kind === "save"}
        onOpenChange={close}
        title={`Сохранить «${name.trim()}»`}
        canConfirm={ready && !stale && (!restart || !saved.nodes || !!nodes.data)}
        consequences={
          saved.nodes === 0 ? undefined : restart ? (
            <>
              <p className="[overflow-wrap:anywhere]">
                На нодах профиля перезапустится Xray: {saved.node_ids.map(nodeName).join(", ")}. Активные соединения прервутся.
              </p>
              <p>Если нужной geo-базы на ноде ещё нет, нода применит профиль после её загрузки.</p>
              {exits.length > 0 && <p>Ноды-выходы {exits.map((x) => `«${nodeName(x)}»`).join(", ")} также перезапустят xray, если на них назначен профиль: у них изменится список служебных ключей.</p>}
            </>
          ) : (
            <p className="[overflow-wrap:anywhere]">Ноды применят изменения без перезапуска Xray: {saved.node_ids.map(nodeName).join(", ")}.</p>
          )
        }
        destructive={saved.nodes > 0 && restart}
        confirmLabel="Сохранить"
        success="Профиль сохранён"
        onConfirm={async () => {
          try {
            const next = await core.put<Profile>(`/v1/admin/profiles/${saved.id}`, { name: name.trim(), doc, revision: base.revision })
            const fresh = { ...next, doc: normalizeDoc(next.doc) }
            reset(fresh)
            qc.setQueryData(["profile", id], fresh)
            await invalidate(["profiles"], ["nodes"], ["profile-preview", id], ["geo-catalog"])
          } catch (err) {
            if (err instanceof ApiError && err.status === 409) {
              if (err.field === "revision") setConflict(true)
              await invalidate(["profile", id], ["profiles"], ["geo-catalog"])
            }
            throw new Error(describeRoutingError(err, doc) ?? describeError(err))
          }
        }}
      >
        {stale && <p className="text-sm text-warning">{problems[0]}</p>}
        {nodes.isError && saved.nodes > 0 && <LoadError error={nodes.error} onRetry={() => void nodes.refetch()} />}
      </ActionDialog>
      <ActionDialog
        open={dialog?.kind === "delete"}
        onOpenChange={close}
        title={`Удалить профиль «${saved.name}»`}
        consequences={saved.nodes > 0 ? <p>Профиль назначен {saved.nodes} {plural(saved.nodes, "ноде", "нодам", "нодам")}. Сначала назначьте этим нодам другой профиль или снимите его.</p> : <p>Профиль не назначен ни одной ноде, удаление ни на что не повлияет.</p>}
        destructive
        canConfirm={ready && !stale && saved.nodes === 0}
        confirmLabel="Удалить"
        success="Профиль удалён"
        onConfirm={async () => {
          await core.del(`/v1/admin/profiles/${saved.id}`)
          await invalidate(["profiles"], ["geo-catalog"])
          navigate("/routing")
        }}
      />
    </div>
  )
}

function PreviewPanel({ profile, nodes, dirty }: { profile: Profile; nodes: { id: number; name: string }[]; dirty: boolean }) {
  const [nodeId, setNodeId] = useState(profile.node_ids[0] ? String(profile.node_ids[0]) : "none")
  const preview = useQuery({
    queryKey: ["profile-preview", String(profile.id), nodeId, profile.revision],
    queryFn: () => core.get<unknown>(`/v1/admin/profiles/${profile.id}/preview${qs({ node_id: nodeId === "none" ? null : nodeId })}`),
  })
  const text = preview.data ? JSON.stringify(preview.data, null, 2) : ""
  return (
    <Section
      title="Конфигурация xray"
      description={dirty ? "сохранённая версия без несохранённых изменений; секреты скрыты" : "секреты скрыты; правила по тарифам агент хранит отдельно, в plan_rules"}
      action={
        <div className="flex items-center gap-2">
          <Select value={nodeId} onValueChange={setNodeId}>
            <SelectTrigger className="w-48">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="none">без ноды</SelectItem>
              {nodes.map((n) => (
                <SelectItem key={n.id} value={String(n.id)}>
                  {n.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          {text && <CopyButton value={text} label="Скопировать JSON" />}
        </div>
      }
    >
      {preview.isPending ? (
        <LoadingBlock rows={2} />
      ) : preview.isError ? (
        <LoadError error={preview.error} onRetry={() => preview.refetch()} />
      ) : (
        <pre className="well max-h-[70vh] overflow-auto rounded-xl p-4 font-mono text-xs leading-relaxed">{text}</pre>
      )}
    </Section>
  )
}
