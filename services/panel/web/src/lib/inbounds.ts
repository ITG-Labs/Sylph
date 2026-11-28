import type { Inbound, InboundTLS, Node, XHTTPExtra } from "./types"

export type InboundKind = "reality-tcp" | "reality-xhttp" | "tls-xhttp"

export const kindLabels: Record<InboundKind, string> = {
  "reality-tcp": "TCP · REALITY",
  "reality-xhttp": "XHTTP · REALITY",
  "tls-xhttp": "XHTTP · TLS",
}

export const kindHints: Record<InboundKind, string> = {
  "reality-tcp": "VLESS + TCP + REALITY, flow xtls-rprx-vision. Клиент подключается к ноде напрямую.",
  "reality-xhttp": "VLESS + XHTTP поверх REALITY. Клиент подключается к ноде напрямую, домен не требуется.",
  "tls-xhttp": "VLESS + XHTTP с TLS на домене ноды. Перед нодой можно разместить CDN.",
}

export const xhttpModes = ["auto", "packet-up", "stream-up", "stream-one"]
export const alpnOptions = ["h2", "http/1.1", "h3"]
export const minXrayForXHTTP = "26.10.21"

export const transports = [
  { value: "tcp", label: "TCP" },
  { value: "xhttp", label: "XHTTP" },
]

export const securities = [
  { value: "reality", label: "REALITY" },
  { value: "tls", label: "TLS" },
]

export function securityFits(transport: string, security: string): boolean {
  return security === "reality" || transport === "xhttp"
}

export function kindFrom(transport: string, security: string): InboundKind {
  return kindOf({ transport, security: securityFits(transport, security) ? security : "reality" })
}

export function kindOf(ib: Pick<Inbound, "transport" | "security">): InboundKind {
  if (ib.transport === "xhttp") return ib.security === "tls" ? "tls-xhttp" : "reality-xhttp"
  return "reality-tcp"
}

export function agentKnowsXHTTP(n: Pick<Node, "last_sync_at" | "agent_xhttp">): boolean {
  return !n.last_sync_at || n.agent_xhttp
}

export function agentKnowsSelfsteal(n: Pick<Node, "last_sync_at" | "agent_selfsteal" | "agent_tcp_selfsteal">, transport: string): boolean {
  return !n.last_sync_at || (n.agent_selfsteal && (transport !== "tcp" || n.agent_tcp_selfsteal))
}

export function olderThan(version: string | null | undefined, min: string): boolean {
  if (!version) return false
  const parts = (v: string) => v.split(/[^0-9]+/).filter(Boolean).map(Number)
  const a = parts(version)
  const b = parts(min)
  for (let i = 0; i < Math.max(a.length, b.length); i++) {
    const x = a[i] ?? 0
    const y = b[i] ?? 0
    if (x !== y) return x < y
  }
  return false
}

export interface ClientEndpoint {
  address: string
  port: number
  sni: string
  host: string
}

const isIP = (s: string) => /^[0-9.]+$/.test(s) || s.includes(":")

export function clientEndpoint(t: InboundTLS): ClientEndpoint {
  const address = t.address || t.domain
  const sni = t.sni || (t.address && !isIP(t.address) ? t.address : t.domain)
  return { address, port: t.port || 443, sni, host: t.host || sni }
}

export type ExtraField =
  | { key: string; label: string; hint?: string; kind: "bool" }
  | { key: string; label: string; hint?: string; kind: "text" | "range" | "number"; placeholder?: string }
  | { key: string; label: string; hint?: string; kind: "select"; options: string[]; placeholder: string }
  | { key: string; label: string; hint?: string; kind: "headers" }

export interface ExtraGroup {
  title: string
  hint?: string
  fields: ExtraField[]
}

const placements = ["path", "query", "cookie", "header"]

export const extraGroups: ExtraGroup[] = [
  {
    title: "Паддинг",
    hint: "случайные данные в запросах, скрывающие размер передаваемых пакетов",
    fields: [
      { key: "xPaddingObfsMode", kind: "bool", label: "Обфускация паддинга", hint: "xPaddingObfsMode: паддинг передаётся как обычные данные" },
      { key: "xPaddingMethod", kind: "select", options: ["repeat-x", "tokenish"], placeholder: "repeat-x", label: "Метод" },
      { key: "xPaddingPlacement", kind: "select", options: ["queryInHeader", "cookie", "header", "query"], placeholder: "queryInHeader", label: "Где передавать" },
      { key: "xPaddingKey", kind: "text", label: "Имя ключа", placeholder: "x_padding" },
      { key: "xPaddingHeader", kind: "text", label: "Заголовок", placeholder: "X-Padding" },
      { key: "xPaddingBytes", kind: "range", label: "Размер", placeholder: "100-1000" },
    ],
  },
  {
    title: "Сессия и порядок пакетов",
    hint: "как клиент передаёт идентификатор сессии и номер пакета",
    fields: [
      { key: "sessionIDPlacement", kind: "select", options: placements, placeholder: "path", label: "ID сессии" },
      { key: "sessionIDKey", kind: "text", label: "Имя ключа ID сессии", placeholder: "x_session" },
      { key: "sessionIDTable", kind: "text", label: "Алфавит ID сессии", placeholder: "Base62", hint: "Base62, hex, number или собственный набор символов" },
      { key: "sessionIDLength", kind: "range", label: "Длина ID сессии", placeholder: "16-24" },
      { key: "seqPlacement", kind: "select", options: placements, placeholder: "path", label: "Номер пакета" },
      { key: "seqKey", kind: "text", label: "Имя ключа номера", placeholder: "x_seq" },
    ],
  },
  {
    title: "Отправка от клиента",
    fields: [
      { key: "uplinkHTTPMethod", kind: "text", label: "HTTP-метод", placeholder: "POST", hint: "GET допустим, только если у сервера и клиента режим packet-up" },
      { key: "uplinkDataPlacement", kind: "select", options: ["auto", "body", "cookie", "header"], placeholder: "auto", label: "Где данные", hint: "cookie и header допустимы, только если у сервера и клиента режим packet-up" },
      { key: "uplinkDataKey", kind: "text", label: "Имя ключа данных", placeholder: "X-Data" },
      { key: "uplinkChunkSize", kind: "range", label: "Размер фрагмента", placeholder: "1024-4096" },
    ],
  },
  {
    title: "Заголовки",
    fields: [
      { key: "noSSEHeader", kind: "bool", label: "Без заголовка SSE", hint: "noSSEHeader: сервер не отправляет Content-Type: text/event-stream" },
      { key: "noGRPCHeader", kind: "bool", label: "Без заголовка gRPC", hint: "noGRPCHeader" },
      { key: "headers", kind: "headers", label: "Дополнительные заголовки клиента", hint: "по одному в строке в формате «Имя: значение»; заголовок Host не допускается" },
    ],
  },
  {
    title: "Лимиты",
    fields: [
      { key: "scMaxEachPostBytes", kind: "range", label: "Макс. размер POST", placeholder: "1000000" },
      { key: "scMinPostsIntervalMs", kind: "range", label: "Пауза между POST, мс", placeholder: "30" },
      { key: "scMaxBufferedPosts", kind: "number", label: "POST в буфере сервера", placeholder: "30" },
      { key: "scStreamUpServerSecs", kind: "range", label: "Пинг stream-up, с", placeholder: "20-80" },
      { key: "serverMaxHeaderBytes", kind: "number", label: "Макс. размер заголовков сервера", placeholder: "8192" },
    ],
  },
  {
    title: "XMUX (клиент)",
    hint: "как клиент повторно использует соединения",
    fields: [
      { key: "xmux.maxConcurrency", kind: "range", label: "maxConcurrency", placeholder: "16-32", hint: "несовместимо с maxConnections" },
      { key: "xmux.maxConnections", kind: "range", label: "maxConnections", placeholder: "3" },
      { key: "xmux.cMaxReuseTimes", kind: "range", label: "cMaxReuseTimes", placeholder: "0" },
      { key: "xmux.hMaxRequestTimes", kind: "range", label: "hMaxRequestTimes", placeholder: "600-900" },
      { key: "xmux.hMaxReusableSecs", kind: "range", label: "hMaxReusableSecs", placeholder: "1800-3000" },
      { key: "xmux.hKeepAlivePeriod", kind: "number", label: "hKeepAlivePeriod", placeholder: "0" },
    ],
  },
]

export type ExtraForm = Record<string, string | boolean>

const allFields = extraGroups.flatMap((g) => g.fields)

export function extraToForm(extra: XHTTPExtra | undefined): ExtraForm {
  const form: ExtraForm = {}
  const src = (extra ?? {}) as Record<string, unknown>
  const xmux = (src.xmux ?? {}) as Record<string, unknown>
  for (const f of allFields) {
    const value = f.key.startsWith("xmux.") ? xmux[f.key.slice(5)] : src[f.key]
    if (f.kind === "bool") form[f.key] = value === true
    else if (f.kind === "headers") {
      form[f.key] = Object.entries((value ?? {}) as Record<string, string>)
        .map(([k, v]) => `${k}: ${v}`)
        .join("\n")
    } else form[f.key] = value === undefined || value === null ? "" : String(value)
  }
  return form
}

export function formToExtra(form: ExtraForm): XHTTPExtra {
  const out: Record<string, unknown> = {}
  const xmux: Record<string, unknown> = {}
  for (const f of allFields) {
    const raw = form[f.key]
    let value: unknown
    if (f.kind === "bool") value = raw === true ? true : undefined
    else if (f.kind === "headers") value = parseHeaders(String(raw ?? ""))
    else {
      const s = String(raw ?? "").trim()
      if (s === "") value = undefined
      else if (f.kind === "number" && /^-?\d+$/.test(s)) value = Number(s)
      else value = s
    }
    if (value === undefined) continue
    if (f.key.startsWith("xmux.")) xmux[f.key.slice(5)] = value
    else out[f.key] = value
  }
  if (Object.keys(xmux).length > 0) out.xmux = xmux
  return out as XHTTPExtra
}

export function extraProblems(form: ExtraForm): string[] {
  const bad: string[] = []
  for (const f of allFields) {
    const v = String(form[f.key] ?? "").trim()
    if (v === "") continue
    if (f.kind === "range" && !/^\d+(-\d+)?$/.test(v)) bad.push(f.label)
    if (f.kind === "number" && !/^-?\d+$/.test(v)) bad.push(f.label)
  }
  return bad
}

export function portProblem(port: string): boolean {
  if (!/^\d+$/.test(port.trim())) return true
  const n = Number(port)
  return n < 1 || n > 65535
}

function parseHeaders(text: string): Record<string, string> | undefined {
  const out: Record<string, string> = {}
  for (const line of text.split("\n")) {
    const i = line.indexOf(":")
    if (i <= 0) continue
    const name = line.slice(0, i).trim()
    if (name) out[name] = line.slice(i + 1).trim()
  }
  return Object.keys(out).length > 0 ? out : undefined
}

const renewWarnMs = 14 * 24 * 3600 * 1000

export function certLine(n: Pick<Node, "tls_status">, domain: string, now = new Date()): { ok: boolean; text: string } {
  const st = n.tls_status?.[domain]
  if (!st) return { ok: false, text: "агент ещё не проверял сертификат" }
  if (st.error || !st.not_after) return { ok: false, text: `сертификата нет: ${st.error ?? "причина неизвестна"}` }
  const until = new Date(st.not_after)
  const day = until.toLocaleDateString("ru-RU", { timeZone: "Europe/Moscow" })
  if (until.getTime() - now.getTime() < renewWarnMs) return { ok: false, text: `истекает ${day}, продление не выполнено` }
  return { ok: true, text: `выпущен, до ${day}` }
}
