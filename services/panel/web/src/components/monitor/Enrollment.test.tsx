import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { createMemoryRouter, RouterProvider } from "react-router"
import { afterEach, expect, it, vi } from "vitest"
import { router as panel } from "@/router"

declare module "vitest" {
  interface Assertion {
    toBeDisabled(): void
  }
}
expect.extend({
  toBeDisabled(button: HTMLButtonElement) {
    return { pass: button.matches(":disabled"), message: () => "Expected a disabled button" }
  },
})

const root = "/api/monitor/v1/admin/"
const host = "23dbb6c1-b421-4f3e-b028-4e534ef5b0d7"
const id = "894ac689-4608-4303-9c18-fd6233aeb90d"
const token = "private-test-token"
const pin = Array(32).fill("DE").join(":")
const fingerprint = Array(32).fill("AF").join(":")
const at = "2026-12-22T11:30:45Z"
const pending = { id, host_id: host, expires_at: "2026-12-22T11:40:45Z", status: "pending" }
const invitation = { ...pending, token, server_name: "monitor.sylph.internal", root_fingerprint: pin, monitor_url: "https://monitor.example:9443" }
const claimed = { ...pending, status: "claimed", fingerprint }
const login = "123456"
const fresh = "051239"
const button = (name: string) => screen.getByRole("button", { name })
const fill = (name: string, value: string) => fireEvent.change(screen.getByLabelText(name), { target: { value } })
const advance = (n: number) => act(async () => { await vi.advanceTimersByTimeAsync(n) })

afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

async function setup(respond: (path: string, init: RequestInit) => Response | Promise<Response> | undefined, signIn = false) {
  vi.useFakeTimers({ toFake: ["Date", "setInterval", "clearInterval"] })
  vi.setSystemTime(new Date(at))
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} })
  const calls: string[] = []
  const session = { name: "Иван", monitor_enabled: true }
  vi.stubGlobal("fetch", async (url: string, init: RequestInit) => {
    calls.push(`${init.method} ${url}`)
    if (url === "/auth/me") return signIn ? Response.json({ code: "unauthorized" }, { status: 401 }) : Response.json(session)
    if (url === "/auth/login") return Response.json(session)
    const path = url.slice(root.length)
    if (path === "overview") return Response.json({ observed_at: at, stale: false })
    if (path === `hosts/${host}`) return Response.json({
      id: host, name: "Омск", location: "RU", status: "active", stale: true, logs_allowed: true, generation: 1, bindings: null,
      samples: null, sources: null, seen_at: null, observed_at: null, inventory_at: null, inventory_stale: true, container_count: 0,
      collector: { status: "unknown", observed_at: null, source: "collector", reason: "no_data" },
    })
    if (path.startsWith("series?")) return Response.json({ items: [], observed_at: at, stale: false })
    if (path === "hosts" && init.method === "GET") return Response.json({ items: [], observed_at: at, stale: false })
    return respond(path, init) ?? (path === "hosts" ? Response.json(invitation, { status: 201 }) : Response.json(claimed))
  })
  const qc = new QueryClient()
  const router = createMemoryRouter(panel.routes, { initialEntries: ["/monitor/servers?range=6h"] })
  render(<QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider>)
  if (signIn) {
    await screen.findByText("Вход")
    fill("Имя", "Иван")
    fill("Пароль", "test")
    fill("Одноразовый код", login)
    fireEvent.click(button("Войти"))
  }
  fireEvent.click(await screen.findByRole("button", { name: "Добавить сервер" }))
  fill("Название сервера", "Омск")
  fill("Расположение", "RU")
  fireEvent.click(screen.getByRole("switch", { name: "Журналы приложений Sylph" }))
  fireEvent.click(button("Создать одноразовый токен"))
  const dump = () => JSON.stringify([localStorage, sessionStorage, router.state.location, calls,
    qc.getQueryCache().getAll().map(q => [q.queryHash, q.state]), qc.getMutationCache().getAll().map(m => m.state)])
  return { calls, dump, qc }
}

it("waits for the terminal, separates the CA pin, CSR and login step, never stores secrets or retries approval", async () => {
  const posts: unknown[] = []
  let polls = 0
  const { calls, dump } = await setup((path, init) => {
    if (init.method === "POST") posts.push(JSON.parse(String(init.body)))
    if (path === `requests/${id}`) return Response.json(++polls === 1 ? pending : claimed)
    if (path === `requests/${id}/approve`) return posts.length === 2
      ? Response.json({ code: "invalid_code", field: "code", message: token }, { status: 403 })
      : new Response(null, { status: 204 })
  }, true)
  await screen.findByText(token)
  expect(posts).toEqual([{ name: "Омск", location: "RU", logs_allowed: true }])
  const command = screen.getByText(/^sylph install collector/).textContent!
  expect(command).toBe(`sylph install collector --monitor https://monitor.example:9443 --server-name monitor.sylph.internal --ca-fingerprint ${pin}`)
  expect(command).not.toContain(token)
  const storageDump = dump()
  expect(storageDump).not.toContain(token)
  expect(screen.queryByRole("checkbox")).toBeNull()
  await waitFor(() => expect(polls).toBe(1))
  await advance(3000)
  await screen.findByText(fingerprint)
  expect(screen.queryByText(token)).toBeNull()
  const approve = button("Подтвердить")
  expect(approve).toBeDisabled()
  expect((screen.getByLabelText("Новый код TOTP") as HTMLInputElement).value).toBe("")
  fill("Новый код TOTP", login)
  expect(approve).toBeDisabled()
  fireEvent.click(screen.getByRole("checkbox", { name: "Отпечатки совпадают" }))
  fireEvent.click(approve)
  await screen.findByText(/уже использованный код/)
  expect(approve).toBeDisabled()
  await advance(15000)
  expect(polls).toBe(2)
  expect(posts).toHaveLength(2)
  fill("Новый код TOTP", fresh)
  fireEvent.click(approve)
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
  await screen.findByText("Омск")
  expect(calls).toContain(`GET ${root}hosts/${host}`)
  expect(posts.slice(1)).toEqual([{ fingerprint, code: login }, { fingerprint, code: fresh }])
  expect(calls.filter(s => s === `POST ${root}requests/${id}/approve`)).toHaveLength(2)
  expect(dump()).not.toMatch(/private-test-token|051239|123456/)
})

it("expires even a claimed request locally and clears the code", async () => {
  const { calls } = await setup(() => undefined)
  await screen.findByText(fingerprint)
  fireEvent.click(screen.getByRole("checkbox"))
  fill("Новый код TOTP", fresh)
  vi.setSystemTime(new Date(pending.expires_at))
  await advance(1000)
  expect(await screen.findByText(/Срок действия заявки истёк/)).toBeTruthy()
  expect(screen.queryByLabelText("Новый код TOTP")).toBeNull()
  expect(calls.some(s => s.endsWith("/approve"))).toBe(false)
})

it("rejects a claim explicitly and clears secrets on reopen", async () => {
  const { calls } = await setup(path => path.endsWith("/reject") ? new Response(null, { status: 204 }) : undefined)
  await screen.findByText(fingerprint)
  fill("Новый код TOTP", fresh)
  fireEvent.click(button("Отклонить"))
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
  expect(calls).toContain(`POST ${root}requests/${id}/reject`)
  fireEvent.click(button("Добавить сервер"))
  expect(screen.queryByText(token)).toBeNull()
  expect(screen.queryByLabelText("Новый код TOTP")).toBeNull()
})

it("announces outage inside the modal, pauses hidden polling, respects 429 and aborts on logout", async () => {
  const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible")
  let polls = 0
  let signal: AbortSignal | undefined
  const { qc } = await setup((path, init) => {
    if (path !== `requests/${id}`) return
    polls++
    if (polls === 1) return Response.json({ code: "monitor_unavailable", message: token }, { status: 502 })
    if (polls === 2) return Response.json({ code: "too_many_requests" }, { status: 429 })
    signal = init.signal!
    return new Promise(resolve => signal!.addEventListener("abort", () => resolve(Response.json(claimed))))
  })
  const modal = within(screen.getByRole("dialog"))
  expect((await modal.findByRole("alert")).textContent).toContain("Мониторинг недоступен")
  visibility.mockReturnValue("hidden")
  fireEvent(document, new Event("visibilitychange"))
  await advance(15000)
  expect(polls).toBe(1)
  visibility.mockReturnValue("visible")
  fireEvent(document, new Event("visibilitychange"))
  await modal.findByText(/Слишком много запросов/)
  await advance(30000)
  expect(polls).toBe(2)
  await advance(34000)
  await waitFor(() => expect(signal).toBeTruthy())
  act(() => { qc.setQueryData(["me"], null) })
  await waitFor(() => expect(signal?.aborted).toBe(true))
  expect(screen.queryByText(token)).toBeNull()
})

it("stops a pending read and removes the invitation on close", async () => {
  let signal: AbortSignal | undefined
  await setup((path, init) => {
    if (path !== `requests/${id}`) return
    signal = init.signal!
    return new Promise(resolve => signal!.addEventListener("abort", () => resolve(Response.json(claimed))))
  })
  await screen.findByText(token)
  fireEvent.click(button("Закрыть"))
  await waitFor(() => expect(signal?.aborted).toBe(true))
  expect(screen.queryByText(token)).toBeNull()
  expect(screen.queryByText(fingerprint)).toBeNull()
})

it.each([
  [ { ...claimed, host_id: id }, "Данные заявки не совпадают." ],
  [ { ...claimed, fingerprint: "" }, "Некорректный ответ мониторинга." ],
  [ { ...pending, status: "rejected" }, "Заявка отклонена." ],
  [ { ...pending, status: "expired" }, "Срок действия заявки истёк." ],
] as const)("fails closed and stops polling after %j", async (reply, message) => {
  const { calls } = await setup(path => path === `requests/${id}` ? Response.json(reply) : undefined)
  await screen.findByText(message)
  await advance(12000)
  expect(calls.filter(s => s.includes("/requests/"))).toHaveLength(1)
  expect(screen.queryByText(token)).toBeNull()
  expect(screen.queryByLabelText("Новый код TOTP")).toBeNull()
})

it("clears the code on a lost approval reply without replaying it or logging echoed data", async () => {
  const log = vi.spyOn(console, "error")
  const { calls, dump } = await setup(path => {
    if (path.endsWith("/approve")) throw new Error(`${token} ${fresh}`)
  })
  await screen.findByText(fingerprint)
  fireEvent.click(screen.getByRole("checkbox"))
  fill("Новый код TOTP", fresh)
  fireEvent.click(button("Подтвердить"))
  await screen.findByText(/Нет связи с панелью/)
  await advance(30000)
  expect(calls.filter(c => c.endsWith("/approve"))).toHaveLength(1)
  expect(button("Подтвердить")).toBeDisabled()
  expect((screen.getByLabelText("Новый код TOTP") as HTMLInputElement).value).toBe("")
  expect(dump() + log.mock.calls.flat().join(" ") + document.body.textContent).not.toMatch(/private-test-token|051239/)
})
