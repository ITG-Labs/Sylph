import { onlineManager, QueryCache, QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, renderHook, screen, waitFor, within } from "@testing-library/react"
import { createMemoryRouter, RouterProvider } from "react-router"
import { toast } from "sonner"
import { afterEach, expect, it, vi } from "vitest"
import { auth, monitorRequest, setUnauthorizedHandler } from "@/lib/api"
import { describeError } from "@/lib/errors"
import { useMonitor } from "@/lib/monitor"
import { createQueryErrorReporter } from "@/lib/queryErrors"
import { router as panel } from "@/router"

const root = "/api/monitor/v1/admin/"
const at = "2026-12-22T11:30:45.123456789Z"
const id = "7412f8bd-ea11-48f1-b7b4-df42d41bba45"
const signal = { status: "up", source: "monitor", observed_at: at, reason: "" }
const overview = {
  id: "overview", observed_at: at, stale: false, hosts: 1, containers: 0, checks: 0, active_incidents: 1,
  core: signal, core_observed_at: at, problems: [], registry: signal, storage: {}, history_gap: null,
  lost_transitions: 0, probe_history_losses: 0,
}
const host = {
  id, name: "Омск", location: "RU", status: "active", stale: false, collector: signal, logs_allowed: false,
  observed_at: at, seen_at: at, generation: 1, bindings: null, inventory_at: null, inventory_stale: true,
  container_count: 0, sources: null, samples: [
    { metric: "cpu_percent", value: 94 }, { metric: "memory_used_percent", value: 0 },
    { metric: "net_rx_bytes_per_second", value: 125000, device: "a" },
    { metric: "net_rx_bytes_per_second", value: 250000, device: "b" },
    { metric: "net_tx_bytes_per_second", value: 0, device: "a" },
  ],
}
const list = (items: unknown[], next_cursor = "") => Response.json({ items, next_cursor, observed_at: at, stale: false })

afterEach(() => {
  cleanup()
  onlineManager.setOnline(true)
  setUnauthorizedHandler(null)
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

function setup(path = "/monitor", enabled = true, handle?: (url: URL, init: RequestInit) => Response | Promise<Response> | undefined) {
  const calls: string[] = []
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal("fetch", async (url: string, init: RequestInit) => {
    calls.push(url)
    if (url.startsWith("/auth/")) return handle?.(new URL(url, location.origin), init) ?? Response.json({ name: "Иван", monitor_enabled: enabled })
    if (!url.startsWith(root) || new Headers(init.headers).get("X-Sylph-Panel") !== "1" || init.cache !== "no-store") {
      return Response.json({}, { status: 404 })
    }
    return handle?.(new URL(url, location.origin), init) ?? (url === root + "overview" ? Response.json(overview) : list([]))
  })
  const reporter = createQueryErrorReporter(t => toast.error(t.message, { id: t.id }))
  const queryCache = new QueryCache({ onError: reporter.onError, onSuccess: (_, query) => reporter.onSuccess(query) })
  const qc = new QueryClient({ queryCache, defaultOptions: { queries: { retry: false } } })
  qc.setQueryData(["geo-jobs"], { active: [{ id: 8, job_id: 47 }], stopped: {} })
  const router = createMemoryRouter(panel.routes, { initialEntries: [path] })
  render(<QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider>)
  return { qc, calls, router }
}

it("hides navigation and blocks a disabled direct descendant without contacting Monitor", async () => {
  const { calls } = setup("/monitor/servers/" + id, false)
  await screen.findByText("Страница не найдена")
  const nav = screen.queryByRole("link", { name: "Мониторинг" })
  expect(nav).toBeNull()
  expect(calls).toEqual(["/auth/me"])
})

it("returns from login with the seeded flag and only non-secret filters, preserving nanoseconds", async () => {
  const { calls, router } = setup(`/monitor/logs?range=6h&from=${at}&text=secret&request_id=${id}&code=secret`, true, url => {
    if (url.pathname === "/auth/me") return Response.json({ code: "unauthorized" }, { status: 401 })
    if (url.pathname === "/auth/login") return Response.json({ name: "Иван", monitor_enabled: true })
  })
  await screen.findByText("Вход")
  expect(JSON.stringify(router.state.location.state)).not.toMatch(/secret|request_id/)
  fireEvent.change(screen.getByLabelText("Имя"), { target: { value: "Иван" } })
  fireEvent.change(screen.getByLabelText("Пароль"), { target: { value: "test" } })
  fireEvent.change(screen.getByLabelText("Одноразовый код"), { target: { value: "123456" } })
  fireEvent.click(screen.getByRole("button", { name: "Войти" }))
  await screen.findByRole("link", { name: "Мониторинг" })
  expect(router.state.location.pathname).toBe("/monitor/logs")
  expect(new URLSearchParams(router.state.location.search).get("from")).toBe(at)
  expect(router.state.location.search).toContain("range=6h")
  expect(calls.filter(p => p === "/auth/me")).toHaveLength(1)
  expect(calls.some(p => p.startsWith("/api/core"))).toBe(false)
})

it("opens independently of Core with cached active jobs, preserves filters through links and back", async () => {
  const { calls, router } = setup("/monitor?range=6h&resource=ram", true, url =>
    url.pathname.endsWith("/hosts") ? list([host]) : url.pathname.endsWith(`/hosts/${id}`) ? Response.json(host) : undefined)
  const link = await screen.findByRole("link", { name: /Омск/ })
  expect(link.textContent).toContain("0%")
  expect(link.getAttribute("href")).toBe(`/monitor/servers/${id}?range=6h&resource=ram`)
  expect(screen.getByText(/14:30:45 МСК/)).toBeTruthy()
  expect(screen.getAllByRole("tab")).toHaveLength(6)
  expect(screen.getByRole("combobox", { name: "Период графиков" }).textContent).toBe("6 ч")
  expect(screen.getByRole("link", { name: /Инциденты/ }).getAttribute("href")).toContain("status=active")
  fireEvent.click(link)
  await waitFor(() => expect(router.state.location.pathname).toBe(`/monitor/servers/${id}`))
  expect(screen.getByRole("link", { name: "Мониторинг" }).getAttribute("aria-current")).toBe("page")
  expect(screen.getByRole("link", { name: "Мониторинг" }).getAttribute("href")).toBe("/monitor?range=6h&resource=ram")
  await act(() => router.navigate(-1))
  expect(router.state.location.search).toBe("?range=6h&resource=ram")
  const coreCalls = calls.filter(p => p.startsWith("/api/core")).length
  expect(coreCalls).toBe(0)
})

it("cancels a pending history read before it can continue while hidden", async () => {
  const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible")
  let pending: AbortSignal | undefined
  setup("/monitor", true, (url, init) => {
    if (url.pathname.endsWith("/hosts")) return list([host])
    if (url.pathname.endsWith("/series")) {
      pending = init.signal!
      return new Promise(resolve => init.signal!.addEventListener("abort", () => resolve(list([], "64"))))
    }
  })
  await waitFor(() => expect(pending).toBeTruthy())
  visibility.mockReturnValue("hidden")
  fireEvent(document, new Event("visibilitychange"))
  expect(pending?.aborted).toBe(true)
})

it("keeps private log filters out of query keys while changing queries for a new search", async () => {
  const qc = new QueryClient()
  vi.stubGlobal("fetch", async (url: string) => Response.json({ id: url.includes("first") ? 1 : 2 }))
  const { result, rerender } = renderHook((text: string) => useMonitor<{ id: number }>(`logs?text=${text}&request_id=${id}`), {
    initialProps: "first", wrapper: ({ children }) => <QueryClientProvider client={qc}>{children}</QueryClientProvider>,
  })
  await waitFor(() => expect(result.current.data?.id).toBe(1))
  rerender("second")
  await waitFor(() => expect(result.current.data?.id).toBe(2))
  const keys = qc.getQueryCache().getAll().map(q => q.queryHash).join(",")
  expect(keys).not.toMatch(/first|second|request_id/)
  expect(keys).not.toContain(id)
})

it("opens the real rules list and distinguishes registry loss from an independent fresh Core link", async () => {
  setup("/monitor", true, url => {
    if (url.pathname.endsWith("/overview")) return Response.json({
      observed_at: at, stale: true, registry: { ...signal, status: "down" }, core: signal, core_observed_at: at,
    })
    if (url.pathname.endsWith("/rules")) return list([{ id: "cpu", enabled: true, delay_sec: 60, revision: 1, threshold: 80 }])
  })
  await screen.findByText("Реестр недоступен")
  expect(screen.queryByText(/Core:.*устарели/)).toBeNull()
  expect(screen.getByRole("link", { name: /Контейнеры/ }).textContent).toContain("Нет данных")
  fireEvent.click(screen.getByRole("button", { name: "Оповещения" }))
  const dialog = within(await screen.findByRole("dialog"))
  expect(await dialog.findByText("Включено")).toBeTruthy()
  fireEvent.click(dialog.getByRole("button", { name: "Закрыть" }))
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
})

it("stops polling when hidden, resumes on visibility and refreshes manually", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] })
  const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible")
  const { calls } = setup()
  const advance = async (ms: number) => { await act(async () => vi.advanceTimersByTimeAsync(ms)) }
  await screen.findByText(/14:30:45 МСК/)
  visibility.mockReturnValue("hidden")
  fireEvent(document, new Event("visibilitychange"))
  await advance(30000)
  const count = () => calls.filter(url => url === root + "overview").length
  const pollCount = count()
  expect(pollCount).toBe(1)
  visibility.mockReturnValue("visible")
  fireEvent(document, new Event("visibilitychange"))
  await advance(20)
  const resumed = count()
  await advance(10010)
  expect(count()).toBe(resumed + 1)
  fireEvent.click(screen.getByRole("button", { name: "Обновить" }))
  await advance(20)
  expect(count()).toBe(resumed + 2)
})

it("keeps local auth, navigation and independently loaded data when overview fails", async () => {
  const { qc } = setup("/monitor", true, url => {
    if (url.pathname.endsWith("/overview")) return Response.json({ code: "monitor_unavailable" }, { status: 502 })
    if (url.pathname.endsWith("/hosts")) return list([host])
  })
  await screen.findByText(/Мониторинг недоступен/)
  await screen.findByText("Омск")
  expect(qc.getQueryData(["me"])).toEqual(await auth.me())
  expect(screen.getByRole("link", { name: "Сводка" })).toBeTruthy()
})

function live(url: URL) {
  if (url.pathname.endsWith(`/hosts/${id}`)) return Response.json(host)
  if (url.pathname.endsWith("/overview")) return Response.json({ ...overview, checks: 1 })
  if (url.pathname.endsWith("/hosts")) return list([host])
  if (url.pathname.endsWith("/checks")) return list([
    { id, name: "Сайт", kind: "https", signal, stale: false, availability: 1, coverage: 0.75, days: [] },
  ])
  if (url.pathname.endsWith("/series")) return list([{ label: "a", points: [{ at, min: 0, avg: 1, max: 2 }] }])
}

it("marks offline polling paused after success, withholds current readings and never confirms a paused refresh", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] })
  const success = vi.spyOn(toast, "success")
  const { qc } = setup("/monitor", true, live)
  await screen.findByRole("slider")
  expect(screen.getByText("Все на связи")).toBeTruthy()
  expect(screen.getByText("Успешные: 1")).toBeTruthy()
  act(() => onlineManager.setOnline(false))
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Обновить" })))
  await act(() => vi.advanceTimersByTimeAsync(10010))
  expect(qc.getQueryState(["monitor", "overview"])?.fetchStatus).toBe("paused")
  expect(success).not.toHaveBeenCalled()
  await waitFor(() => expect(document.querySelector(".m-live")?.textContent).toMatch(/Пауза/))
  await waitFor(() => expect(screen.getAllByRole("status").some(s => s.textContent?.includes("нет сети"))).toBe(true))
  expect(document.querySelector(".m-live .m-dot")?.getAttribute("data-error")).toBe("true")
  expect(screen.queryByText("Все на связи")).toBeNull()
  expect(screen.queryByText("Успешные: 1")).toBeNull()
  expect(screen.queryByText("94%")).toBeNull()
  expect(screen.getByText("Входящий").textContent).not.toContain("3")
  expect(screen.getByRole("slider")).toBeTruthy()
  expect(screen.getByRole("link", { name: /Сайт/ }).textContent).toContain("Данные устарели")
  act(() => onlineManager.setOnline(true))
  await screen.findByText("Все на связи")
  expect(screen.getByText("94%")).toBeTruthy()
  expect(document.querySelector(".m-live")?.textContent).toContain("Обновлено в")
})

it.each([`servers/${id}`, "checks"])("marks the same stale source on the linked %s screen", async path => {
  let failing = false
  setup(`/monitor/${path}`, true, url => failing && (url.pathname.endsWith(`/hosts/${id}`) || url.pathname.endsWith("/checks"))
    ? Response.json({ code: "service_unavailable" }, { status: 503 }) : live(url))
  const name = path === "checks" ? "Сайт" : "Омск"
  await screen.findByText(name)
  expect(screen.getByText(/На связи/)).toBeTruthy()
  failing = true
  fireEvent.click(screen.getByRole("button", { name: "Обновить" }))
  await screen.findByText(/Хранилище мониторинга недоступно/)
  expect(screen.getByText(name)).toBeTruthy()
  expect(screen.queryByText(/На связи/)).toBeNull()
  if (path !== "checks") expect(screen.getByText("Входящий").textContent).not.toContain("3")
})

it.each(["hosts", "checks"])("keeps independent results after a later 503 for %s", async source => {
  let failing = false
  setup("/monitor", true, url => failing && url.pathname === root + source
    ? Response.json({ code: "service_unavailable" }, { status: 503 }) : live(url))
  await screen.findByRole("slider")
  expect(screen.getByText("Все на связи")).toBeTruthy()
  expect(screen.getByText("Успешные: 1")).toBeTruthy()
  failing = true
  fireEvent.click(screen.getByRole("button", { name: "Обновить" }))
  await screen.findByText(/Хранилище мониторинга недоступно/)
  expect(screen.getByRole("slider")).toBeTruthy()
  expect(screen.getByRole("link", { name: /Сайт/ }).textContent).toContain("Покрытие 75%")
  if (source === "hosts") {
    expect(screen.queryByText("Все на связи")).toBeNull()
    expect(screen.queryByText("94%")).toBeNull()
    expect(screen.getByText("Входящий").textContent).not.toContain("3")
    expect(screen.getByText("Успешные: 1")).toBeTruthy()
  } else {
    expect(screen.queryByText("Успешные: 1")).toBeNull()
    expect(screen.getByRole("link", { name: /Сайт/ }).textContent).toContain("Данные устарели")
    expect(screen.getByText("Все на связи")).toBeTruthy()
    expect(screen.getByText("94%")).toBeTruthy()
    expect(screen.getByText("Входящий").textContent).toContain("3")
  }
})

function deferredResponse() {
  let resolve!: (response: Response) => void
  const promise = new Promise<Response>(done => { resolve = done })
  return { promise, resolve }
}

it("announces one outage as sources fail in sequence before the deferred overview", async () => {
  const requests = new Map(["overview", "hosts", "checks", "incidents"].map(path => [root + path, deferredResponse()]))
  const { calls } = setup("/monitor", true, url => requests.get(url.pathname)?.promise)
  await waitFor(() => expect(calls).toEqual(expect.arrayContaining([...requests.keys()])))
  const ui = within(document.querySelector<HTMLElement>(".m-root")!)
  const fail = async (path: string, remaining: number) => {
    requests.get(root + path)!.resolve(Response.json({ code: "monitor_unavailable" }, { status: 502 }))
    await waitFor(() => expect(ui.queryAllByText("Загрузка…")).toHaveLength(remaining))
    expect(ui.getAllByRole("alert")).toHaveLength(1)
    return ui.getByRole("alert")
  }
  const alert = await fail("checks", 3)
  expect(alert.textContent).toContain("Мониторинг недоступен")
  expect(await fail("incidents", 2)).toBe(alert)
  expect(await fail("hosts", 1)).toBe(alert)
  expect(await fail("overview", 0)).toBe(alert)
  expect(ui.queryAllByText("Данные недоступны")).toHaveLength(0)
})

it("keeps a partial outage visible when the delayed overview succeeds", async () => {
  const summary = deferredResponse()
  setup("/monitor", true, url => {
    if (url.pathname === root + "overview") return summary.promise
    if (url.pathname === root + "checks") return Response.json({ code: "monitor_unavailable" }, { status: 502 })
    return live(url)
  })
  const alert = await screen.findByRole("alert")
  expect(alert.textContent).toContain("Мониторинг недоступен")
  await screen.findByRole("slider")
  summary.resolve(Response.json(overview))
  await screen.findByText("Все на связи")
  expect(screen.getByRole("alert")).toBe(alert)
  expect(screen.getByText("94%")).toBeTruthy()
  expect(screen.getByText("Данные недоступны")).toBeTruthy()
  expect(screen.queryByText("Нет проверок")).toBeNull()
})

it("shows one outage alert across failed retries, keeps the session and recovers in place", async () => {
  let down = true
  const errors = vi.spyOn(toast, "error")
  const { qc, calls } = setup("/monitor?range=6h", true, url => {
    if (!url.pathname.startsWith(root)) return
    return down ? Response.json({ code: "monitor_unavailable" }, { status: 502 }) : live(url)
  })
  const retry = await screen.findByRole("button", { name: "Обновить" })
  const checkFailure = async (count: number) => {
    await waitFor(() => expect(calls.filter(p => p === root + "overview")).toHaveLength(count))
    await waitFor(() => expect(qc.isFetching({ queryKey: ["monitor"] })).toBe(0))
    await waitFor(() => expect((retry as HTMLButtonElement).disabled).toBe(false))
    const rootUI = within(document.querySelector<HTMLElement>(".m-root")!)
    expect(await rootUI.findAllByRole("alert")).toHaveLength(1)
    expect(rootUI.getByRole("alert").textContent).toContain("Мониторинг недоступен")
    expect(errors).not.toHaveBeenCalled()
    expect(screen.getByRole("link", { name: "Сводка" })).toBeTruthy()
    expect(qc.getQueryData(["me"])).toEqual(await auth.me())
  }
  await checkFailure(1)
  fireEvent.click(retry)
  await checkFailure(2)
  down = false
  fireEvent.click(retry)
  await screen.findByText("Все на связи")
  expect(screen.queryByRole("alert")).toBeNull()
  expect(calls.filter(p => p === root + "overview")).toHaveLength(3)
})

it("uses fixed millisecond windows and opaque cursors, sums device rates once and leaves gaps", async () => {
  vi.setSystemTime(new Date(at))
  const pages: URLSearchParams[] = []
  setup("/monitor?range=30d", true, url => {
    if (url.pathname.endsWith("/hosts")) return list([host])
    if (!url.pathname.endsWith("/series")) return
    const p = url.searchParams
    pages.push(p)
    const rx = p.get("metric") === "net_rx_bytes_per_second"
    const point = (label: string, value: number) => ({ label, points: [
      { at: "2026-11-22T11:30:45.123Z", min: value, avg: value, max: value },
      { at: "2026-11-22T12:30:45.123Z", min: null, avg: null, max: null },
    ] })
    if (!rx) return list([point("a", 0)])
    if (p.has("cursor")) return list([point("a", 125000), point("b", 250000)])
    return list([point("a", 125000)], "next+64=")
  })
  const graph = await screen.findByRole("slider")
  expect(pages).toHaveLength(3)
  for (const p of pages) {
    expect(p.get("from")).toBe("2026-11-22T11:30:45.123Z")
    expect(p.get("to")).toBe("2026-12-22T11:30:45.123Z")
    expect(p.get("host_id")).toBe(id)
  }
  expect(pages.filter(p => p.has("cursor")).map(p => p.get("cursor"))).toEqual(["next+64="])
  expect(screen.getByText("Входящий").textContent).toContain("3")
  expect(screen.getByText("Исходящий").textContent).toContain("0")
  fireEvent.keyDown(graph, { key: "Home" })
  expect(screen.getByRole("tooltip").textContent).toMatch(/Входящий · 3 Мбит\/сИсходящий · 0 Мбит\/с$/)
  fireEvent.keyDown(graph, { key: "End" })
  expect(graph.getAttribute("aria-valuetext")).toMatch(/14:30:45 МСК; Входящий · 3 Мбит\/с; Исходящий · 0 Мбит\/с$/)
})

it("ranks only fresh samples across pages, links incidents and separates paused coverage from zero", async () => {
  setup("/monitor", true, url => {
    if (url.pathname.endsWith("/hosts")) return url.searchParams.has("cursor")
      ? list([host, { ...host, name: "Старый", id: "old", stale: true }])
      : list(Array.from({ length: 5 }, (_, i) => ({ ...host, id: String(i), name: `Узел ${i}`, samples: [{ metric: "cpu_percent", value: i }] })), "100")
    if (url.pathname.endsWith("/incidents")) return list([{ id, opened_at: at, status: "working", object: "cpu", duration_sec: 90, problem: { text: "Высокая нагрузка на CPU" } }])
    if (url.pathname.endsWith("/checks")) return list([
      { id, name: "Сайт", kind: "https", signal, availability: 0, coverage: 0.125, days: [] },
      { id: "other", name: "Документация", kind: "tcp", signal: { ...signal, status: "paused" }, availability: null, coverage: 0, days: [] },
    ])
  })
  const top = (await screen.findByText("Омск")).closest(".m-top")!
  const links = within(top as HTMLElement).getAllByRole("link")
  expect(links).toHaveLength(5)
  expect(links[0].textContent).toContain("94%")
  expect(links[4].textContent).toContain("Узел 1")
  expect(screen.getByRole("link", { name: /Высокая нагрузка/ }).getAttribute("href")).toContain(`incidents/${id}`)
  expect(screen.getByRole("link", { name: /Сайт/ }).textContent).toMatch(/HTTPS.*0%.*12,5%/)
  expect(screen.getByRole("link", { name: /Документация/ }).textContent).toMatch(/Пауза.*Нет измерений/)
})

it("redacts Monitor errors, query keys, replies and transport exceptions and only logs out for local 401", async () => {
  const logout = vi.fn()
  setUnauthorizedHandler(logout)
  const log = vi.spyOn(console, "error").mockImplementation(() => {})
  const notify = vi.fn()
  const reporter = createQueryErrorReporter(notify)
  const secret = "secret-123456"
  reporter.onError(new DOMException(secret, "AbortError"), { queryHash: "cancelled", queryKey: ["monitor", "series"] })
  expect(notify).not.toHaveBeenCalled()
  const fetch = vi.fn()
    .mockRejectedValueOnce(new Error(secret))
    .mockResolvedValueOnce(new Response(secret, { status: 502 }))
    .mockResolvedValueOnce(Response.json({ code: "internal", message: secret, field: secret }, { status: 503, headers: { "X-Request-Id": secret } }))
    .mockResolvedValueOnce(Response.json({ code: "other" }, { status: 401 }))
    .mockResolvedValueOnce(Response.json({ code: "unauthorized" }, { status: 401 }))
  vi.stubGlobal("fetch", fetch)
  for (let i = 0; i < 4; i++) {
    const err = await monitorRequest("GET", `logs?text=${secret}`).catch(e => e)
    expect(describeError(err)).not.toMatch(/secret|ядра/i)
    expect(JSON.stringify(err)).not.toContain(secret)
    reporter.onError(err, { queryHash: `${i}`, queryKey: ["monitor", secret] })
  }
  reporter.onError(new Error(secret), { queryHash: "unexpected", queryKey: ["monitor", secret] })
  expect(notify).toHaveBeenCalled()
  expect(logout).not.toHaveBeenCalled()
  await expect(monitorRequest("POST", `requests/${id}/approve`, { code: secret })).rejects.toMatchObject({ status: 401 })
  expect(logout).toHaveBeenCalledOnce()
  expect(JSON.stringify([log.mock.calls, notify.mock.calls])).not.toContain(secret)
})
