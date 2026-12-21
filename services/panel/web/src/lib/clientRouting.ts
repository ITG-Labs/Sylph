import type { RuleState } from "./routing"

export type ClientAction = "direct" | "proxy" | "node" | "block"
export type ClientName = "happ" | "itgray" | "simplexray" | "incy"

export interface ClientRule extends RuleState {
  name: string
  action: ClientAction
  node_id?: number
  domain?: string[]
  ip?: string[]
  port?: string
  network?: string
}

export interface ClientIssue {
  client: ClientName
  skip: boolean
  reason: string
}

export interface ClientOverlap {
  rule: number
  earlier: number
  value: string
}

export interface ClientRoutingView {
  rules: ClientRule[]
  revision: number
  updated_at: string | null
  geo: { loaded: boolean; release: string; fetched_at: string | null; srs_status?: "unavailable" | "loaded" | "stale" }
  issues: ClientIssue[][]
  missing: string[][]
  overlaps: ClientOverlap[]
}

export interface GeoTags {
  release: string
  geosite: string[]
  geoip: string[]
}

export const actionLabels: Record<ClientAction, string> = {
  direct: "Напрямую",
  proxy: "Через VPN",
  node: "Через ноду",
  block: "Блокировать",
}

export const clientLabels: Record<ClientName, string> = {
  happ: "Happ",
  itgray: "ITG Ray",
  simplexray: "SimpleXray",
  incy: "Incy",
}

export const reasonLabels: Record<string, string> = {
  port: "порт не поддерживается — правило пропущено",
  network: "TCP/UDP не поддерживается — правило пропущено",
  keyword: "keyword: не поддерживается — правило пропущено",
  regexp: "regexp: не поддерживается — правило пропущено",
  category_format: "имя категории не подходит клиенту — правило пропущено",
  domain_format: "домен из одних цифр не подходит клиенту — правило пропущено",
  limits: "не влезло в лимиты SimpleXray (32 блока, 64 правила) — правило пропущено",
  node_via_active: "«через ноду» не поддерживается — трафик пойдёт через активный сервер",
  full: "точное совпадение full: не поддерживается — правило пропущено",
  prefix: "префикс не поддерживается — правило пропущено",
  srs_missing: "категории нет в .srs — правило пропущено",
  srs_unavailable: "список .srs недоступен, категории не проверены",
  srs_stale: "проверка по последнему доступному списку .srs, обновить его не удалось",
  srs_source: "используются .srs runetfreedom, категории могут отличаться",
}

export function moveRule(rules: ClientRule[], from: number, to: number): ClientRule[] {
  if (from < 0 || from >= rules.length || to < 0 || to >= rules.length) return rules
  const next = [...rules]
  const [r] = next.splice(from, 1)
  next.splice(to, 0, r)
  return next
}

function clean(list?: string[]): string[] {
  return (list ?? []).map((v) => v.trim()).filter(Boolean)
}

export function normalizeRule(r: ClientRule): ClientRule {
  const out: ClientRule = { name: r.name.trim(), action: r.action }
  if (r.action === "node" && r.node_id) out.node_id = r.node_id
  const domain = clean(r.domain)
  const ip = clean(r.ip)
  if (domain.length) out.domain = domain
  if (ip.length) out.ip = ip
  if (r.port?.trim()) out.port = r.port.replace(/\s+/g, "")
  if (r.network) out.network = r.network
  if (r.disabled) {
    out.disabled = true
    if (r.disabled_reason) out.disabled_reason = r.disabled_reason
  }
  return out
}

export const maxClientRules = 64

function shortestIPForSize(value: string) {
  if (/^geoip:/i.test(value)) return value
  const [address, bits] = value.split("/")
  if (bits === undefined) return address.includes(":") ? "::" : address
  return address.includes(":") ? `::/${bits}` : `0.0.0.0/${bits}`
}

export function clientLimit(rules: ClientRule[]): string | null {
  if (rules.length > maxClientRules) return `Можно добавить до ${maxClientRules} правил.`
  const content = rules.map((rule) => {
    const r = normalizeRule(rule)
    delete r.disabled
    delete r.disabled_reason
    if (r.domain) r.domain = r.domain.map((v) => v.includes(":") ? v : `domain:${v}`)
    if (r.ip) r.ip = r.ip.map(shortestIPForSize)
    return r
  })
  const values = content.reduce((n, r) => n + (r.ip?.length ?? 0) + (r.domain?.length ?? 0), 0)
  if (values > 1000) return "Во всех правилах вместе допускается до 1000 доменов и IP."
  const json = JSON.stringify(content).replace(/[<>&\u2028\u2029]/g, (c) => `\\u${c.charCodeAt(0).toString(16).padStart(4, "0")}`)
  return new TextEncoder().encode(json).length > 16384 ? "Размер набора правил превышает 16 КиБ." : null
}

export function putBody(rules: ClientRule[], revision: number): { rules: ClientRule[]; revision: number } {
  return { rules: rules.map(normalizeRule), revision }
}

export function ruleKey(r: ClientRule): string {
  return JSON.stringify(normalizeRule(r))
}

export function issuesFor(
  saved: Pick<ClientRoutingView, "rules" | "issues" | "missing">,
  r: ClientRule,
  index?: number,
): { issues: ClientIssue[]; missing: string[]; checked: boolean } {
  const key = ruleKey(r)
  const i = index ?? saved.rules.findIndex((s) => ruleKey(s) === key)
  if (!saved.rules[i] || ruleKey(saved.rules[i]) !== key) return { issues: [], missing: [], checked: false }
  return { issues: saved.issues[i] ?? [], missing: saved.missing[i] ?? [], checked: true }
}
