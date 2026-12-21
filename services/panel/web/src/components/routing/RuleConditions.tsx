import { memo, useCallback, useState, type ReactNode } from "react"
import { useQueries, useQueryClient } from "@tanstack/react-query"
import { ChevronDown, X } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Textarea } from "@/components/ui/textarea"
import { core } from "@/lib/api"
import { geoAvailable, type GeoCategories, type GeoScope, type GeoSource } from "@/lib/geo"
import type { Rule } from "@/lib/routing"
import { CategoryPicker } from "./CategoryPicker"
import { Field } from "./parts"

const Picker = memo(CategoryPicker)

export function Choice({ label, value, options, change }: {
  label: string
  value: string
  options: { value: string; label: string }[]
  change: (value: string) => void
}) {
  return (
    <Field label={label}>
      <Select value={value} onValueChange={change}>
        <SelectTrigger aria-label={label}><SelectValue placeholder="Выберите вариант" /></SelectTrigger>
        <SelectContent collisionPadding={12} className="max-w-[calc(100vw-1.5rem)]">
          {options.map((o) => <SelectItem className="break-all" key={o.value} value={o.value}>{o.label}</SelectItem>)}
        </SelectContent>
      </Select>
    </Field>
  )
}

export function RuleTokens({ values, missing, remove }: { values: string[]; missing: string[]; remove?: (v: string) => void }) {
  const [more, expand] = useState(false)
  return (
    <div className="flex max-h-32 min-w-0 flex-wrap gap-1.5 overflow-auto">
      {values.slice(0, more ? undefined : 5).map((v, i) => (
        <span key={`${i}:${v}`} className={`inline-flex max-w-full items-center gap-1 rounded-full bg-white/7 px-2.5 py-1 font-mono text-xs break-all ${missing.includes(v) ? "text-warning" : ""}`}>
          {v}
          {remove && <button type="button" aria-label={`Убрать ${v}`} onClick={() => remove(v)}><X className="size-3.5" /></button>}
        </span>
      ))}
      {values.length > 5 && (
        <button type="button" className="glass-pill rounded-full px-2 text-xs" onClick={() => expand(!more)}>
          {more ? "Свернуть" : `+${values.length - 5}`}
        </button>
      )}
    </div>
  )
}

type Match = Pick<Rule, "domain" | "ip" | "port" | "network" | "protocol" | "inbound">
const prefix = (v: string) => v.split(":", 1)[0].toLowerCase()
const plain = (v: string) => /^[a-z0-9-]+:[^!@:][^@:]*$/i.test(v)

function splitConditions(rule: Match | undefined, sources: GeoSource[], refs: string[]) {
  const selected: string[] = []
  const manual: string[] = []
  for (const value of [...(rule?.domain ?? []), ...(rule?.ip ?? [])]) {
    if (plain(value) && sources.some((s) => s.name === prefix(value))) selected.push(value)
    else manual.push(value)
  }
  return { refs: rule ? selected : refs, manual: manual.join("\n"), port: rule?.port ?? "", network: rule?.network || "any" }
}

function useCheckedRefs(refs: string[], sources: GeoSource[]) {
  const qc = useQueryClient()
  const names = new Set(refs.map(prefix))
  const used = sources.filter((s) => names.has(s.name) && geoAvailable(s))
  const checks = useQueries({ queries: used.map(({ id, revision }) => ({
    queryKey: ["geo-categories", id, revision],
    staleTime: Infinity,
    queryFn: async () => {
      const result = await core.get<GeoCategories>(`/v1/admin/geo-sources/${id}/categories`)
      if (result.revision !== revision) void qc.invalidateQueries({ queryKey: ["geo-catalog"] })
      return result
    },
  })) })
  const codes = new Map(used.map((s, i) => [s.name, new Set(checks[i].data?.categories.map((c) => c.code))]))
  const error = checks.some((q) => q.isError)
  const pending = checks.some((q, i) => q.data?.revision !== used[i].revision)
  const missing = pending ? [] : refs.filter((ref) => {
    const code = ref.split(":")[1].toLowerCase().split("@")[0].replace(/^!/, "")
    return !codes.get(prefix(ref))?.has(code)
  })
  return { missing, status: error ? "Не удалось проверить категории." : pending ? "Проверяем категории…" : null }
}

export function useConditions(scope: GeoScope, sources: GeoSource[], rule?: Match, refs: string[] = [], missing: string[] = []) {
  const [initial] = useState(() => splitConditions(rule, sources, refs))
  const [draft, setDraft] = useState(initial)
  const [manual, expand] = useState(!!(initial.manual || initial.port || initial.network !== "any" || rule?.protocol?.length || rule?.inbound?.length))
  const [picking, pick] = useState(!initial.refs.length && !manual)
  const patch = useCallback((change: Partial<typeof draft>) => setDraft((d) => ({ ...d, ...change })), [])
  const kinds = new Map(sources.map((s) => [s.name, s.kind]))
  const domain: string[] = []
  const ip: string[] = []
  const lines = draft.manual.split("\n").flatMap((line) => scope === "server" && !/^\s*(regexp|keyword):/.test(line) ? line.split(",") : line)
  const values = [...draft.refs, ...lines.map((v) => v.trim()).filter(Boolean)]
  for (const v of values) {
    const address = /^\d{1,3}(\.\d{1,3}){3}(\/\d+)?$/.test(v) || /^[\da-f]{0,4}:[\da-f:]*:/i.test(v)
    const asIP = address || (v.includes(":") && (kinds.get(prefix(v)) === "ip" || prefix(v) === "geoip"))
    if (asIP) ip.push(v)
    else domain.push(v)
  }
  const selectors = values.filter((v) => /^[a-z0-9-]+:[^:]+$/i.test(v) && kinds.has(prefix(v)))
  const checked = useCheckedRefs(selectors, sources)
  const current = new Set(values.map((v) => v.toLowerCase()))
  const lost = [...new Set([...checked.missing, ...missing.filter((v) => current.has(v.toLowerCase())), ...draft.refs.filter((v) => !kinds.has(prefix(v)))])]
  const problem = lost.length ? `Замените отсутствующие категории: ${lost.join(", ")}` : checked.status
  const unchanged = draft.manual === initial.manual && draft.refs === initial.refs && rule
  const match: Match = {
    ...(domain.length && { domain: unchanged ? rule.domain : domain }),
    ...(ip.length && { ip: unchanged ? rule.ip : ip }),
    ...(draft.port.trim() && { port: draft.port.replace(/\s+/g, "") }),
    ...(draft.network !== "any" && { network: draft.network }),
  }
  return { scope, draft, patch, manual, expand, picking, pick, match, lost, problem, mixed: !!domain.length && !!ip.length }
}

export function RuleConditions({ state, initialSource, children }: {
  state: ReturnType<typeof useConditions>
  initialSource?: string
  children?: ReactNode
}) {
  const { scope, draft, patch, manual, expand, picking, pick, lost } = state
  const networks = [{ value: "any", label: "Любая" }, { value: "tcp", label: "TCP" }, { value: "udp", label: "UDP" }]
  if (scope === "server") networks.push({ value: "tcp,udp", label: "TCP и UDP" })
  const change = useCallback((refs: string[]) => {
    patch({ refs })
    if (!refs.length) pick(true)
  }, [patch, pick])
  return (
    <>
      <div className="grid min-w-0 grid-cols-1 gap-2">
        <div className="flex items-center justify-between gap-2 text-sm">
          <button type="button" aria-expanded={picking} className="flex min-h-8 items-center gap-2 font-medium" onClick={() => pick(!picking)}>
            Категории{draft.refs.length > 0 && <Badge variant="secondary">{draft.refs.length}</Badge>}
            <ChevronDown className={`size-4 text-muted-foreground transition-transform ${picking ? "rotate-180" : ""}`} />
          </button>
          {!!draft.refs.length && <button type="button" className="text-xs text-primary" onClick={() => change([])}>Очистить</button>}
        </div>
        {!!draft.refs.length && <RuleTokens values={draft.refs} missing={lost} remove={(v) => change(draft.refs.filter((x) => x !== v))} />}
        {picking && <Picker scope={scope} value={draft.refs} onChange={change} initialSource={initialSource ?? prefix(draft.refs[0] ?? "")} />}
      </div>
      <div className="well min-w-0 rounded-xl px-3.5">
        <button type="button" aria-expanded={manual} onClick={() => expand(!manual)} className="flex min-h-11 w-full items-center justify-between gap-1 text-left text-sm font-medium">
          Домены, IP, порты и сеть<ChevronDown className={`size-4 shrink-0 text-muted-foreground transition-transform ${manual ? "rotate-180" : ""}`} />
        </button>
        {manual && (
          <div className="grid grid-cols-1 gap-3 pb-4">
            <Field label="Домены, IP и подсети" id="rule-manual">
              <Textarea id="rule-manual" className="font-mono text-xs" rows={3} placeholder="По одному на строку" value={draft.manual} onChange={(e) => patch({ manual: e.target.value })} />
            </Field>
            <div className="grid grid-cols-2 gap-3">
              <Field label="Порты" id="rule-port">
                <Input id="rule-port" placeholder="80, 443" value={draft.port} onChange={(e) => patch({ port: e.target.value })} />
              </Field>
              <Choice label="Сеть" options={networks} value={draft.network} change={(network) => patch({ network })} />
            </div>
            {children}
          </div>
        )}
      </div>
      {state.problem && <p className="text-sm break-all text-warning">{state.problem}</p>}
      {state.mixed && <p className="text-sm text-warning">{scope === "server" ? "Домен и IP должны совпасть одновременно." : "Разделите IP и домены на два правила."}</p>}
    </>
  )
}
