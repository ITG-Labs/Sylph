import { ApiError, MonitorError } from "./errors"

export type Method = "GET" | "POST" | "PATCH" | "PUT" | "DELETE"
export type Session = { name: string; monitor_enabled: boolean }

let onUnauthorized: (() => void) | null = null

export function setUnauthorizedHandler(fn: (() => void) | null) {
  onUnauthorized = fn
}

async function monitorResponse(method: Method, path: string, body?: unknown, signal?: AbortSignal) {
  const suffix = path.replace(/^\//, "")
  if (!/^[a-z0-9-]+(?:\/[a-z0-9-]+)*$/.test(suffix.split("?")[0])) throw new MonitorError(400)
  const headers: Record<string, string> = { "X-Sylph-Panel": "1" }
  if (body !== undefined) headers["Content-Type"] = "application/json"
  let res: Response
  try {
    res = await fetch(`/api/monitor/v1/admin/${suffix}`, {
      method, headers, signal, cache: "no-store", credentials: "same-origin", redirect: "error",
      body: body === undefined ? undefined : JSON.stringify(body),
    })
  } catch {
    throw monitorFailure(signal)
  }
  if (!res.ok) {
    const e = await monitorJSON(res, signal) as { code?: string; field?: string } | null
    if (res.status === 401 && e?.code === "unauthorized") onUnauthorized?.()
    throw new MonitorError(res.status, e?.code, e?.field)
  }
  return res
}

function monitorFailure(signal?: AbortSignal) {
  return signal?.aborted ? new DOMException("Отменено", "AbortError") : new MonitorError(0, "network")
}

async function monitorJSON(res: Response, signal?: AbortSignal): Promise<unknown> {
  try {
    return await res.json()
  } catch (error) {
    if (!signal?.aborted && error instanceof SyntaxError) throw new MonitorError(502, "bad_reply")
    throw monitorFailure(signal)
  }
}

export async function monitorRequest<T>(method: Method, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const res = await monitorResponse(method, path, body, signal)
  if (res.status === 204) return undefined as T
  const data = await monitorJSON(res, signal)
  if (!data || typeof data !== "object" || Array.isArray(data)) throw new MonitorError(502, "bad_reply")
  return data as T
}

export async function exportLogs(filters: URLSearchParams, signal?: AbortSignal, onTruncated?: () => void): Promise<Blob> {
  const response = await monitorResponse("GET", `logs/export?${filters}`, undefined, signal)
  const truncated = response.headers.get("X-Sylph-Truncated")
  if (response.status !== 200 || response.headers.get("Content-Type") !== "application/x-ndjson" ||
      (truncated !== "true" && truncated !== "false")) throw new MonitorError(502, "bad_reply")
  const limit = 10 * 1024 * 1024
  if (Number(response.headers.get("Content-Length")) > limit) throw new MonitorError(413)
  const blob = await response.blob().catch(() => { throw monitorFailure(signal) })
  if (blob.size > limit) throw new MonitorError(413)
  if (truncated === "true") onTruncated?.()
  return blob
}

async function request<T>(method: Method, url: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = { "X-Sylph-Panel": "1" }
  if (body !== undefined) headers["Content-Type"] = "application/json"
  let res: Response
  try {
    res = await fetch(url, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      credentials: "same-origin",
    })
  } catch (cause) {
    console.error(`${method} ${url}: request failed`, cause)
    throw new ApiError(0, "network", "", "Панель не отвечает. Проверьте подключение к сети.")
  }
  const requestId = res.headers.get("X-Request-Id") ?? ""
  let text: string
  try {
    text = await res.text()
  } catch (cause) {
    console.error(`${method} ${url}: reply was cut (HTTP ${res.status}, request ${requestId})`, cause)
    throw new ApiError(0, "network", "", "Ответ сервера оборвался.", requestId)
  }
  let data: unknown = null
  if (text) {
    try {
      data = JSON.parse(text)
    } catch {
      console.error(`${method} ${url}: HTTP ${res.status} reply is not JSON (request ${requestId}):`, text.slice(0, 500))
      throw new ApiError(res.status, "bad_reply", "", `HTTP ${res.status}`, requestId)
    }
  }
  if (!res.ok) {
    const e = (data ?? {}) as { code?: string; field?: string; message?: string }
    const err = new ApiError(res.status, e.code ?? "", e.field ?? "", e.message ?? "", requestId)
    if (res.status >= 500) console.error(`${method} ${url}: HTTP ${res.status} ${err.code} (request ${requestId}):`, err.message)
    if (res.status === 401 && e.code === "unauthorized") onUnauthorized?.()
    throw err
  }
  return data as T
}

export const core = {
  get: <T>(path: string) => request<T>("GET", `/api/core${path}`),
  post: <T>(path: string, body?: unknown) => request<T>("POST", `/api/core${path}`, body ?? {}),
  patch: <T>(path: string, body: unknown) => request<T>("PATCH", `/api/core${path}`, body),
  put: <T>(path: string, body?: unknown) => request<T>("PUT", `/api/core${path}`, body),
  del: <T>(path: string) => request<T>("DELETE", `/api/core${path}`),
}

export const auth = {
  me: () => request<Session>("GET", "/auth/me"),
  login: (name: string, password: string, code: string) =>
    request<Session>("POST", "/auth/login", { name, password, code }),
  logout: () => request<{ ok: boolean }>("POST", "/auth/logout"),
}

export function qs(params: Record<string, string | number | boolean | null | undefined>): string {
  const p = new URLSearchParams()
  for (const [k, v] of Object.entries(params)) {
    if (v !== null && v !== undefined && v !== "") p.set(k, String(v))
  }
  const s = p.toString()
  return s ? `?${s}` : ""
}
