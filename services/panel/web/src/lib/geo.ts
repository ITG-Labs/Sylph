import { ApiError, describeError } from "./errors"
import type { GeoSource as BaseSource } from "./routing"

export type GeoScope = "server" | "client"
export type GeoAccepted = { id: number; job_id: number }
export type GeoCategory = { code: string; count: number }
export type GeoCategories = { revision: number; categories: GeoCategory[] }

export interface GeoDependency {
  profile_id?: number
  profile_name?: string
  rule_index: number
  rule_name: string
  disabled: boolean
  missing: string[]
  node_ids: number[]
}

export interface GeoSource extends BaseSource {
  scope: GeoScope
  label: string
  revision: number
  active_id: number | null
  checked_at: string | null
  last_error: string
  sha256: string
  size: number
  job: { id: number; state: "queued" | "running" | "succeeded" | "failed"; error: string } | null
  candidate_url: string
  candidate_sha256_url: string
  verified_url: string
  verified_sha256_url: string
  ready: boolean
  protected: boolean
  dependencies: GeoDependency[]
  nodes: {
    node_id: number
    name: string
    state: "offline" | "error" | "applied" | "pending"
    expected_sha256: string
    sha256?: string
    applied_sha256?: string
    error?: string
  }[]
}

export type GeoJobStatus = Pick<GeoSource, "id" | "kind" | "label" | "active_id" | "last_error" | "job">

export interface GeoCatalog {
  ready: boolean
  sources: GeoSource[]
  problems: GeoDependency[]
  incompatible_nodes: { node_id: number; name: string; profile_id: number }[]
  srs: {
    status: "unavailable" | "loaded" | "stale"
    release: string
    fetched_at: string | null
    checked_at: string | null
    error: string
  } | null
}

export const geoKinds = { ip: "GeoIP", domain: "GeoSite" }
export const sourceTitle = (s: Pick<GeoSource, "kind" | "label">) => `${geoKinds[s.kind]} · ${s.label}`
export const defaultGeoURL = (name: string) => `https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/${name}.dat`
export const geoBusy = (s: Pick<GeoSource, "job">) => s.job?.state === "queued" || s.job?.state === "running"
export const geoAvailable = (s: GeoSource) => s.ready && s.active_id !== null

function sourceCaption(source: GeoSource, showKey: boolean) {
  const base = source.label.trim().replace(/\s+/g, " ")
  const label = showKey && base !== source.name ? `${base} (${source.name})` : base
  return { label, title: sourceTitle({ kind: source.kind, label }), showKey }
}

export function geoSourceCaptions(sources: GeoSource[], { showCustomKeys = false } = {}) {
  const byTitle = new Map<string, GeoSource>()
  const keyed = new Map<number, GeoSource>()
  for (const source of sources) {
    const { title } = sourceCaption(source, false)
    const first = byTitle.get(title)
    if (first) keyed.set(first.id, first)
    else byTitle.set(title, source)
    if (first || (showCustomKeys && !source.protected)) keyed.set(source.id, source)
  }
  for (const source of keyed.values()) {
    const collision = byTitle.get(sourceCaption(source, true).title)
    if (collision) keyed.set(collision.id, collision)
  }
  return (source: GeoSource) => sourceCaption(source, keyed.has(source.id))
}

export function rulePath(rule: Pick<GeoDependency, "profile_id" | "rule_index">) {
  return `/routing/${rule.profile_id ?? "clients"}?rule=${rule.rule_index}`
}

export function ruleTitle(rule: GeoDependency) {
  return [rule.profile_name, rule.rule_name || `Правило №${rule.rule_index + 1}`].filter(Boolean).join(" · ")
}

export function geoURLValid(value: string) {
  if (!/^https:\/\/[^/@?#\s]+(?:[/?#]\S*)?$/i.test(value) || new TextEncoder().encode(value).length > 1024) return false
  try {
    const url = new URL(value)
    return !url.username && !url.password && url.hostname !== "localhost"
  } catch {
    return false
  }
}

export function geoError(err: unknown) {
  if (err instanceof ApiError) {
    if (err.field === "revision") return "Источник изменён. Откройте его заново, чтобы сверить данные."
    if (err.field === "geo") return "Каталог ещё не готов. Дождитесь окончания проверки."
    if (err.field === "job") return "Проверка уже запущена."
    if (err.field === "name") return err.status === 409 ? "Ключ занят или источник используется в правилах." : "Недопустимый ключ источника."
    if (err.field === "label") return "Укажите название от 1 до 64 символов без управляющих знаков."
    if (err.field === "url" || err.field === "sha256_url") {
      return `${err.field === "url" ? "Файл" : "SHA-256"}: укажите публичную HTTPS-ссылку без логина и пароля.`
    }
  }
  return describeError(err)
}

export function geoFailure(s: Pick<GeoSource, "last_error" | "job">) {
  const reason = s.last_error || s.job?.error
  if (reason === "interrupted") return "Проверка прервана. Запустите её повторно."
  if (reason === "Source revision changed") return "Источник изменён во время проверки."
  if (reason === "Geo publication failed") return "Не удалось опубликовать геобазу."
  return "Не удалось загрузить или проверить геобазу."
}

const regions = new Intl.DisplayNames(["ru"], { type: "region", fallback: "none" })
const popular = {
  ip: "ru by kz de nl us ua fi tr fr gb am ge it es pl se at ch az telegram google ru-blocked".split(" "),
  domain: "google youtube telegram category-ads-all category-ru ru-blocked discord github openai netflix apple microsoft spotify".split(" "),
}

export function listCategories(source: Pick<GeoSource, "kind" | "name">, categories: GeoCategory[]) {
  const ranks = new Map(popular[source.kind].map((code, index) => [code, index]))
  const rank = (c: GeoCategory) => ranks.get(c.code) ?? ranks.size
  return categories.toSorted((a, b) => rank(a) - rank(b)).map(({ code, count }) => ({
    code, count, ref: `${source.name}:${code}`,
    title: source.kind === "ip" && /^[a-z]{2}$/.test(code) ? regions.of(code.toUpperCase()) : undefined,
  }))
}

export function filterCategories(list: ReturnType<typeof listCategories>, query: string) {
  const text = query.toLowerCase().trim()
  if (!text) return list
  const words = new Set(text.split(/[\s,]+/).filter(Boolean))
  const [word] = words
  const prefix = word?.slice(0, word.indexOf(":") + 1)
  return list.filter(({ code, ref, title }) => {
    if (title?.toLowerCase().includes(text)) return true
    if (words.size !== 1) return words.has(code) || words.has(ref)
    return ref.startsWith(prefix) && code.includes(word.slice(prefix.length))
  })
}
