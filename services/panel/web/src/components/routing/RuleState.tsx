import { useEffect, useRef } from "react"
import { Link, useSearchParams } from "react-router"
import { toast } from "sonner"
import type { ClientRoutingView } from "@/lib/clientRouting"
import type { GeoCatalog, GeoScope } from "@/lib/geo"
import { useGeoCatalog, useInvalidate } from "@/lib/queries"
import type { Rule } from "@/lib/routing"

const original = Symbol("rule index")
type Indexed = { [original]?: number }

export function draftRules<T extends object>(rules: T[]) {
  return rules.map((rule, index) => ({ ...rule, [original]: index }))
}

export function originalIndex(rule: object) {
  return (rule as Indexed)[original]
}

export function replaceRule<T extends object>(rules: T[], index: number | undefined, rule: T): T[] {
  if (index === undefined) return [...rules, rule]
  return rules.map((r, i) => i === index ? { ...rule, [original]: originalIndex(r) } : r)
}

export function useRuleLink(rules: object[] | undefined, open: (index: number) => void) {
  const [params, setParams] = useSearchParams()
  const consumed = useRef(false)
  useEffect(() => {
    const raw = params.get("rule")
    if (raw === null) {
      consumed.current = false
      return
    }
    if (!rules || consumed.current) return
    consumed.current = true
    const index = /^(0|[1-9]\d*)$/.test(raw) ? rules.findIndex((r) => originalIndex(r) === Number(raw)) : -1
    if (index >= 0) open(index)
    else toast.error("Правило не найдено. Проверьте текущий список.")
    const next = new URLSearchParams(params)
    next.delete("rule")
    setParams(next, { replace: true })
  }, [params, setParams, rules, open])
}

export function missingConditions(rule: Pick<Rule, "domain" | "ip">, missing: string[][]) {
  const absent = missing?.[originalIndex(rule) ?? -1]
  if (!absent?.length) return []
  const values = new Set([...(rule.domain ?? []), ...(rule.ip ?? [])].map((v) => v.toLowerCase()))
  return absent.filter((v) => values.has(v.toLowerCase()))
}

export function RuleWarning({ missing, automatic, edit }: { missing: string[]; automatic: boolean; edit: () => void }) {
  if (!missing.length && !automatic) return null
  return (
    <button type="button" className="text-left text-xs break-all text-warning hover:underline" onClick={edit}>
      {missing.length ? `Нет в базе: ${missing.join(", ")} · Заменить` : "Проверьте условия и включите правило вручную."}
    </button>
  )
}

export function catalogVersion(catalog?: GeoCatalog, geo?: ClientRoutingView["geo"]) {
  if (!catalog) return ""
  return JSON.stringify([catalog.ready, catalog.sources.map((s) => [s.id, s.revision]), catalog.srs, geo])
}

export function useRoutingGate(scope: GeoScope) {
  const catalog = useGeoCatalog(scope)
  const invalidate = useInvalidate()
  const previous = useRef<string | undefined>(undefined)
  const version = catalogVersion(catalog.data)
  useEffect(() => {
    if (version && previous.current && previous.current !== version) {
      if (scope === "client") void invalidate(["client-routing"])
      else void invalidate(["profile"], ["profiles"], ["profile-preview"], ["nodes"])
    }
    previous.current = version
  }, [scope, version, invalidate])
  const ready = !!catalog.data?.ready && !catalog.isError
  const notice = !ready && !catalog.isPending && (
    <div role="alert" className="tint-rim mb-4 rounded-xl border border-warning/25 bg-warning/[0.07] p-3 text-sm">
      {catalog.isError ? "Не удалось проверить готовность геобаз." : "Каталог геобаз ещё не активирован."} Сохранение временно недоступно.{" "}
      <Link className="underline" to={scope === "client" ? "/geo/clients" : "/geo"}>Проверить геобазы</Link>
    </div>
  )
  return { ready, notice, catalog: catalog.data }
}
