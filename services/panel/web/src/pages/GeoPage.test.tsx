import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react"
import { createMemoryRouter, RouterProvider } from "react-router"
import { toast } from "sonner"
import { afterEach, expect, it, vi } from "vitest"
import { AppShell } from "@/components/layout/AppShell"
import { CategoryPicker } from "@/components/routing/CategoryPicker"
import type { GeoCatalog, GeoScope, GeoSource } from "@/lib/geo"
import { GeoPage } from "./GeoPage"

const root = "/api/core/v1/admin/geo-sources"
const date = "2026-12-20T08:00:00Z"
const replacement = "https://example.org/next.dat"

function source(id: number, name: string, scope: GeoScope = "server"): GeoSource {
  const url = `https://example.org/${name}.dat`
  return {
    id, scope, name, label: name === "custom" ? "Extra" : "runetfreedom", kind: name === "geosite" ? "domain" : "ip",
    url, sha256_url: url + ".sha256", revision: 2, active_id: id, checked_at: date, last_error: "",
    created_at: date, updated_at: date, sha256: "a".repeat(64), size: 1024,
    job: { id, state: "succeeded", error: "" }, candidate_url: "", candidate_sha256_url: "",
    verified_url: url, verified_sha256_url: url + ".sha256", ready: true, protected: name !== "custom",
    dependencies: [], nodes: [],
  }
}

function catalog(scope: GeoScope = "server"): GeoCatalog {
  return {
    ready: true, incompatible_nodes: [], problems: [],
    sources: scope === "server"
      ? [source(1, "geoip"), source(2, "geosite"), source(5, "custom")]
      : [source(3, "geoip", scope), source(4, "geosite", scope)],
    srs: scope === "client" ? { status: "stale", fetched_at: date, checked_at: date, release: "20261220", error: "SRS download or validation failed" } : null,
  }
}

function status({ id, kind, label, active_id, last_error, job }: GeoSource) {
  return Response.json({ id, kind, label, active_id, last_error, job })
}

afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

function setup(server = catalog(), handle?: (path: string, request: RequestInit) => Response | undefined) {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal("fetch", async (url: string, request: RequestInit) => {
    const path = url.slice(root.length)
    const response = handle?.(path, request)
    if (response) return response
    if (path === "?scope=server") return Response.json(server)
    if (path === "?scope=client") return Response.json(catalog("client"))
    const match = /^\/(\d+)\/categories$/.exec(path)
    if (match) {
      const s = server.sources.find((s) => s.id === Number(match[1]))
      const codes = s?.revision === 3 ? ["de"] : ["by", "ru", "ru-blocked"]
      return Response.json({ revision: s?.revision ?? 2, categories: codes.map((code) => ({ code, count: 10 })) })
    }
    return Response.json({ code: "not_found" }, { status: 404 })
  })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  qc.setQueryData(["me"], { name: "admin" })
  const router = createMemoryRouter([{ path: "/", element: <AppShell />, children: [
    { path: "geo", element: <GeoPage scope="server" /> },
    { path: "geo/clients", element: <GeoPage scope="client" /> },
  ] }], { initialEntries: ["/geo"] })
  render(<QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider>)
  return qc
}

const button = (name: string) => screen.getByRole<HTMLButtonElement>("button", { name })
const check = (name: string) => screen.findByRole("checkbox", { name })
const clients = () => fireEvent.mouseDown(screen.getByRole("tab", { name: "Клиентские" }), { button: 0 })

async function menu(label = "GeoIP · runetfreedom") {
  const trigger = await screen.findByRole("button", { name: `Действия ${label}` })
  fireEvent.keyDown(trigger, { key: "Enter" })
  return within(await screen.findByRole("menu"))
}

async function edit() {
  fireEvent.click((await menu()).getByText("Изменить"))
  const input = await screen.findByLabelText<HTMLInputElement>("Ссылка на .dat")
  fireEvent.change(input, { target: { value: replacement } })
  fireEvent.change(screen.getByLabelText("Ссылка на SHA-256"), { target: { value: "" } })
  fireEvent.click(button("Сохранить"))
  return input
}

it("shows distinct keys on same-kind namesakes and their action buttons, even for an inactive source", async () => {
  const server = catalog()
  server.sources.push({ ...source(6, "custom"), name: "backup", active_id: null })
  setup(server)
  await check("geoip:ru")
  for (const key of ["custom", "backup"]) {
    const title = `GeoIP · Extra (${key})`
    expect(button(title).textContent).toContain(`(${key})`)
    expect(button(`Действия ${title}`)).toBeTruthy()
  }
  fireEvent.click((await menu("GeoIP · Extra (backup)")).getByText("Сведения"))
  expect(await screen.findByText("Источник · backup")).toBeTruthy()
})

it("keeps card and menu labels distinct when literal names match a chain of generated titles", async () => {
  const server = catalog()
  server.sources.push(
    { ...source(6, "custom"), name: "archive", label: "Extra (backup) (mirror)" },
    { ...source(9, "custom"), name: "copy", label: "Extra   (custom)" },
    { ...source(7, "custom"), name: "mirror", label: "Extra (backup)" },
    { ...source(8, "custom"), name: "backup" },
  )
  const qc = setup(server)
  await check("geoip:ru")
  const expectSource = (label: string) => {
    const title = `GeoIP · ${label}`
    expect(within(button(title)).getByText(label)).toBeTruthy()
    expect(button(`Действия ${title}`)).toBeTruthy()
  }
  expectSource("runetfreedom")
  expectSource("Extra (custom)")
  expectSource("Extra (custom) (copy)")
  expectSource("Extra (backup)")
  expectSource("Extra (backup) (mirror)")
  expectSource("Extra (backup) (mirror) (archive)")
  fireEvent.click((await menu("GeoIP · Extra (backup) (mirror)")).getByText("Сведения"))
  expect(await screen.findByText("Источник · mirror")).toBeTruthy()
  fireEvent.click(button("Закрыть"))

  server.sources.pop()
  await act(() => qc.invalidateQueries({ queryKey: ["geo-catalog", "server"] }))
  await screen.findByRole("button", { name: "GeoIP · Extra" })
  expectSource("Extra")
  expectSource("Extra (custom)")
  expectSource("Extra (backup)")
  expectSource("Extra (backup) (mirror)")
})

it("keeps standard titles concise and never repeats a key that is already the label", async () => {
  const server = catalog()
  server.sources[2].label = "custom"
  server.sources.push({ ...source(6, "custom"), name: "backup", label: "custom" })
  setup(server)
  await check("geoip:ru")
  for (const title of ["GeoIP · runetfreedom", "GeoSite · runetfreedom", "GeoIP · custom", "GeoIP · custom (backup)"]) {
    expect(button(title)).toBeTruthy()
    expect(button(`Действия ${title}`)).toBeTruthy()
  }
})

it("distinguishes built-in and custom sources in the picker using the full catalog", async ({ onTestFinished }) => {
  const server = catalog()
  server.sources.push(
    { ...source(6, "runetfreedom"), protected: false },
    { ...source(7, "inactive"), kind: "domain", protected: false, active_id: null },
  )
  const qc = setup(server)
  await check("geoip:ru")
  cleanup()
  HTMLElement.prototype.scrollIntoView = vi.fn()
  onTestFinished(() => { Reflect.deleteProperty(HTMLElement.prototype, "scrollIntoView") })
  render(
    <QueryClientProvider client={qc}>
      <CategoryPicker scope="server" value={[]} onChange={vi.fn()} />
    </QueryClientProvider>,
  )
  const picker = await screen.findByRole("combobox", { name: "Геобаза" })
  fireEvent.keyDown(picker, { key: "Enter" })
  const options = await screen.findAllByRole("option")
  expect(options.map((option) => option.textContent)).toEqual([
    "GeoIP · runetfreedom (geoip)", "GeoSite · runetfreedom (geosite)", "GeoIP · Extra (custom)", "GeoIP · runetfreedom",
  ])
  fireEvent.keyDown(screen.getByRole("option", { name: "GeoIP · runetfreedom" }), { key: "Enter" })
  expect(await check("runetfreedom:ru")).toBeTruthy()
  expect(picker.textContent).toBe("GeoIP · runetfreedom")
})

it.each([
  ["Обновить", "runetfreedom (geoip)"],
  ["Удалить", "Extra (backup) (mirror)"],
])("identifies the source by key in the %s confirmation after a catalog refetch", async (action, label) => {
  const server = catalog()
  server.sources.push(
    { ...source(6, "runetfreedom"), protected: false },
    { ...source(7, "custom"), name: "backup", active_id: null },
    { ...source(8, "custom"), name: "mirror", label: "Extra (backup)" },
  )
  const qc = setup(server)
  fireEvent.click((await menu(`GeoIP · ${label}`)).getByText(action))
  const dialog = await screen.findByRole("dialog")
  expect(within(dialog).getByText(label)).toBeTruthy()
  server.sources.forEach((s) => { s.size++ })
  await act(() => qc.invalidateQueries({ queryKey: ["geo-catalog", "server"] }))
  expect(within(dialog).getByText(label)).toBeTruthy()
})

it("keeps full refs across filters and sources, then resets on scope change", async () => {
  setup()
  fireEvent.click(await check("geoip:ru"))
  fireEvent.change(screen.getByLabelText("Поиск категорий"), { target: { value: "BY" } })
  expect(screen.queryByRole("checkbox", { name: "geoip:ru" })).toBeNull()
  fireEvent.click(button("GeoIP · Extra"))
  fireEvent.click(await check("custom:ru"))
  fireEvent.click(button("Только выбранные"))
  expect(screen.queryByRole("checkbox", { name: "custom:by" })).toBeNull()
  fireEvent.click(button("Выбрано: 2"))
  const selectedRefs = () => screen.queryAllByRole("listitem").map((el) => el.textContent)
  let selected = selectedRefs()
  expect(selected).toEqual(["geoip:ru", "custom:ru"])
  fireEvent.click(button("Закрыть"))
  clients()
  await screen.findByText(/20\.12\.2026/, { selector: "time" })
  selected = selectedRefs()
  expect(selected).toEqual([])
  expect(screen.queryByRole("button", { name: /Выбрано/ })).toBeNull()
  expect((await check("geoip:ru")).getAttribute("aria-checked")).toBe("false")
  expect(screen.getAllByRole("button", { name: /^Действия Geo/ })).toHaveLength(2)
  expect(screen.queryByText("Добавить базу")).toBeNull()
  expect((await menu()).queryByText("Удалить")).toBeNull()
})

it("selects just filtered matches and clears the selection", async () => {
  setup()
  await check("geoip:ru")
  fireEvent.change(screen.getByLabelText("Поиск категорий"), { target: { value: "geoip:ru" } })
  fireEvent.click(await check("Выбрать все"))
  fireEvent.click(button("Очистить поиск"))
  expect((await check("Выбрать все")).getAttribute("aria-checked")).toBe("mixed")
  expect((await check("geoip:by")).getAttribute("aria-checked")).toBe("false")
  fireEvent.click(button("Только выбранные"))
  fireEvent.click(button("Снять выбор"))
  expect((await check("geoip:ru")).getAttribute("aria-checked")).toBe("false")
})

it.each(["server", "client"] as const)("replaces the %s URL, waits for validation, reports failure and keeps the verified snapshot and failed candidate", async (scope) => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] })
  const error = vi.spyOn(toast, "error")
  const server = catalog()
  const client = catalog("client")
  const s = scope === "client" ? client.sources[0] : server.sources[0]
  let patch
  let polls = 0
  let started: () => void
  const firstPoll = new Promise<void>((resolve) => { started = resolve })
  const qc = setup(server, (path, req) => {
    if (path === "?scope=client") return Response.json(client)
    if (path === `/${s.id}` && req.method === "PATCH") {
      patch = JSON.parse(String(req.body))
      s.candidate_url = replacement
      s.job = { id: 8, state: "running", error: "" }
      return Response.json({ id: s.id, job_id: 8 }, { status: 202 })
    }
    if (path === `/${s.id}?status=1`) {
      polls++
      started()
      return status(s)
    }
  })
  if (scope === "client") {
    clients()
    await screen.findByText(/20\.12\.2026/, { selector: "time" })
  }
  await edit()
  await firstPoll
  expect(patch).toEqual({ revision: 2, url: replacement, sha256_url: "" })
  expect((await menu()).getByText("Изменить").hasAttribute("data-disabled")).toBe(true)
  fireEvent.keyDown(screen.getByRole("menu"), { key: "Escape" })
  const keys = [["profile", "8"], ["profiles"], ["nodes"], ["client-routing"], ["client-geo-tags"]]
  keys.forEach((key) => qc.setQueryData(key, {}))
  s.last_error = "Geo download or validation failed"
  s.job = { id: 8, state: "failed", error: s.last_error }
  await act(() => vi.advanceTimersByTimeAsync(1999))
  expect(polls).toBe(1)
  await act(() => vi.advanceTimersByTimeAsync(1))
  await expect.poll(() => error.mock.calls[0]?.[0]).toContain("версия сохранена")
  expect(keys.map((key) => qc.getQueryState(key)?.isInvalidated)).toEqual(keys.map(() => true))
  expect((await check("geoip:ru")).hasAttribute("disabled")).toBe(false)
  fireEvent.click((await menu()).getByText("Сведения"))
  expect(await screen.findByText(s.verified_url)).toBeTruthy()
  expect(screen.getByText(s.sha256)).toBeTruthy()
  fireEvent.click(button("Закрыть"))
  fireEvent.click((await menu()).getByText("Изменить"))
  expect((await screen.findByLabelText<HTMLInputElement>("Ссылка на .dat")).value).toBe(replacement)
  expect(screen.getByLabelText<HTMLInputElement>("Ссылка на SHA-256").value).toBe("")
})

it("waits for the tracked job and reports a first publication failure without promising a saved version", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] })
  const error = vi.spyOn(toast, "error")
  const success = vi.spyOn(toast, "success")
  const server = catalog()
  const s = server.sources[0]
  s.active_id = null
  s.job = { id: 8, state: "queued", error: "" }
  let polls = 0
  setup(server, (path) => {
    if (path !== "/1?status=1") return
    polls++
    if (polls === 1) return status({ ...s, job: null })
    if (polls === 2) return status({ ...s, job: { id: 7, state: "succeeded", error: "" } })
    s.job = { id: 8, state: "failed", error: "Geo publication failed" }
    return status(s)
  })
  await expect.poll(() => polls).toBe(1)
  await act(() => vi.advanceTimersByTimeAsync(2000))
  expect(error).not.toHaveBeenCalled()
  await act(() => vi.advanceTimersByTimeAsync(2000))
  await expect.poll(() => error.mock.calls[0]?.[0]).toBe("GeoIP · runetfreedom: Не удалось опубликовать геобазу.")
  expect(success).not.toHaveBeenCalled()
})

it.each([
  [403, "forbidden", /доступ/],
  [404, "not_found", /больше не найдена/],
] as const)("stops polling after %i, ignores the same pending job on catalog reload and follows a new one", async (code, reason, message) => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] })
  const error = vi.spyOn(toast, "error")
  const success = vi.spyOn(toast, "success")
  const server = catalog()
  const s = server.sources[0]
  s.job = { id: 8, state: "running", error: "" }
  let polls = 0
  const qc = setup(server, (path) => {
    if (path !== "/1?status=1") return
    polls++
    if (s.job?.id === 8) return Response.json({ code: reason }, { status: code })
    s.job = { id: 9, state: "succeeded", error: "" }
    return status(s)
  })
  await expect.poll(() => error.mock.calls[0]?.[0]).toMatch(message)
  const reload = () => act(() => qc.invalidateQueries({ queryKey: ["geo-catalog", "server"] }))
  await reload()
  await act(() => vi.advanceTimersByTimeAsync(6000))
  expect(polls).toBe(1)
  expect(error).toHaveBeenCalledTimes(1)
  expect(success).not.toHaveBeenCalled()
  s.job = { id: 8, state: "succeeded", error: "" }
  await reload()
  expect((await menu()).getByText("Изменить").hasAttribute("data-disabled")).toBe(false)
  fireEvent.keyDown(screen.getByRole("menu"), { key: "Escape" })
  s.job = { id: 9, state: "queued", error: "" }
  await reload()
  await expect.poll(() => success.mock.calls.length).toBe(1)
  expect(polls).toBe(2)
})

it("reports transient status unavailability once, continues polling and reports recovery", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] })
  const error = vi.spyOn(toast, "error")
  const success = vi.spyOn(toast, "success")
  const server = catalog()
  const s = server.sources[0]
  s.job = { id: 8, state: "running", error: "" }
  let polls = 0
  setup(server, (path) => {
    if (path !== "/1?status=1") return
    polls++
    if (polls < 3) return Response.json({ code: "too_many_requests" }, { status: 429 })
    s.job = { id: 8, state: "succeeded", error: "" }
    return Response.json(s)
  })
  await expect.poll(() => error.mock.calls[0]?.[0]).toMatch(/статус/)
  await act(() => vi.advanceTimersByTimeAsync(2000))
  expect(polls).toBe(2)
  expect(error).toHaveBeenCalledTimes(1)
  expect(success).not.toHaveBeenCalled()
  await act(() => vi.advanceTimersByTimeAsync(2000))
  await expect.poll(() => success.mock.calls.length).toBe(1)
  expect(error).toHaveBeenCalledTimes(1)
})

it("refreshes categories even if publication finished before the first status read", async () => {
  const success = vi.spyOn(toast, "success")
  const server = catalog()
  const s = server.sources[0]
  setup(server, (path, req) => {
    if (path === "/1/refresh" && req.method === "POST" && JSON.parse(String(req.body)).revision === 2) {
      s.revision++
      s.job = { id: 9, state: "succeeded", error: "" }
      return Response.json({ id: 1, job_id: 9 }, { status: 202 })
    }
    if (path === "/1?status=1") return status(s)
  })
  await check("geoip:ru")
  fireEvent.click((await menu()).getByText("Обновить"))
  fireEvent.click(button("Обновить"))
  expect(await check("geoip:de")).toBeTruthy()
  expect(screen.queryByRole("checkbox", { name: "geoip:ru" })).toBeNull()
  expect(success).toHaveBeenCalledWith(expect.stringContaining("GeoIP"))
})

it("keeps the original draft and revision on conflict while refreshing the catalog", async () => {
  const server = catalog()
  setup(server, (path, req) => {
    if (path !== "/1" || req.method !== "PATCH") return
    server.sources[0].revision++
    return Response.json({ code: "conflict", field: "revision", message: "the document changed: reload it" }, { status: 409 })
  })
  const input = await edit()
  expect((await screen.findByRole("alert")).textContent).toMatch(/изменён/)
  expect(input.value).toBe(replacement)
  expect(button("Сохранить").disabled).toBe(true)
  fireEvent.click(button("Отмена"))
  expect(await check("geoip:de")).toBeTruthy()
})

it("links disabled dependencies, including returned categories, and blocks deletion", async () => {
  const server = catalog()
  const rule = { profile_id: 8, profile_name: "Main", rule_index: 0, rule_name: "Ban", disabled: true, missing: ["custom:us"], node_ids: [3] }
  server.problems = [rule, { ...rule, rule_index: 1, rule_name: "", missing: [] }]
  server.sources[2].dependencies = [rule]
  setup(server)
  expect((await screen.findByRole("link", { name: /Main.*Ban/ })).getAttribute("href")).toBe("/routing/8?rule=0")
  expect(screen.getByRole("link", { name: /Main.*2/ }).getAttribute("href")).toBe("/routing/8?rule=1")
  expect(screen.getByText(/custom:us/)).toBeTruthy()
  fireEvent.click((await menu("GeoIP · Extra")).getByText("Удалить"))
  expect(button("Удалить").disabled).toBe(true)
  expect(within(screen.getByRole("dialog")).getByText(/Main.*Ban/)).toBeTruthy()
})

it("allows URL repair during activation but freezes label, creation and category selection", async () => {
  const server = catalog()
  server.ready = false
  server.sources.forEach((s) => { s.ready = false })
  server.incompatible_nodes = [{ name: "EU", node_id: 3, profile_id: 8 }]
  setup(server)
  expect(await screen.findByRole("link", { name: "EU" })).toBeTruthy()
  expect(button("Добавить базу").disabled).toBe(true)
  expect((await check("geoip:ru")).hasAttribute("disabled")).toBe(true)
  fireEvent.click((await menu()).getByText("Изменить"))
  expect(screen.getByLabelText<HTMLInputElement>("Название").disabled).toBe(true)
  expect(screen.getByLabelText<HTMLInputElement>("Ссылка на .dat").disabled).toBe(false)
})

it("opens the standard GeoIP first even when migrated sources have earlier IDs and fail to load", async () => {
  const server = catalog()
  server.sources.reverse()
  setup(server, (path) => {
    if (path === "/5/categories") return Response.json({ code: "not_found" }, { status: 404 })
    if (path === "/1/categories" && server.sources[2].revision === 2) {
      server.sources[2].revision = 3
      return Response.json({ revision: 3, categories: [{ code: "by", count: 100 }] })
    }
  })
  expect(await check("geoip:de")).toBeTruthy()
  expect(button("GeoIP · runetfreedom").getAttribute("aria-pressed")).toBe("true")
  expect(screen.queryByRole("checkbox", { name: "geoip:by" })).toBeNull()
  fireEvent.click(button("GeoIP · Extra"))
  expect(await screen.findByRole("button", { name: "Повторить" })).toBeTruthy()
})

it("creates a server source and removes only that source's refs on revision-checked deletion", async () => {
  const server = catalog()
  const created = { ...source(6, "other"), label: "Other", protected: false, job: { id: 21, state: "succeeded" as const, error: "" } }
  let payload
  setup(server, (path, req) => {
    if (!path && req.method === "POST") {
      payload = JSON.parse(String(req.body))
      server.sources.push(created)
      return Response.json({ id: 6, job_id: 21 }, { status: 202 })
    }
    if (path === "/6?status=1") return status(created)
    if (path === "/6?revision=2" && req.method === "DELETE") {
      server.sources.pop()
      return Response.json({ ok: true })
    }
  })
  fireEvent.click(await check("geoip:ru"))
  fireEvent.click(button("Добавить базу"))
  fireEvent.change(screen.getByLabelText("Название"), { target: { value: "Other" } })
  fireEvent.change(screen.getByLabelText("Ссылка на .dat"), { target: { value: created.url } })
  fireEvent.click(button("Добавить"))
  fireEvent.click(await check("other:ru"))
  expect(payload).toEqual({ scope: "server", name: "other", label: "Other", kind: "ip", url: created.url, sha256_url: "" })
  expect(button("Выбрано: 2")).toBeTruthy()
  fireEvent.click((await menu("GeoIP · Other")).getByText("Удалить"))
  fireEvent.click(button("Удалить"))
  expect((await check("geoip:ru")).getAttribute("aria-checked")).toBe("true")
  expect(button("Выбрано: 1")).toBeTruthy()
  expect(screen.queryByRole("button", { name: "GeoIP · Other" })).toBeNull()
})

it("keeps other refs in compact mode and skips an unverified initial source", async () => {
  const server = catalog()
  server.sources[2].active_id = null
  const qc = setup(server)
  await check("geoip:ru")
  cleanup()
  let selected = ["geosite:youtube"]
  render(
    <QueryClientProvider client={qc}>
      <CategoryPicker scope="server" initialSource="custom" value={selected} onChange={(refs) => { selected = refs }} />
    </QueryClientProvider>,
  )
  fireEvent.click(await check("geoip:ru"))
  expect(selected).toEqual(["geosite:youtube", "geoip:ru"])
})

it("follows a superseding job without reporting the previous job as successful", async () => {
  const success = vi.spyOn(toast, "success")
  const failure = vi.spyOn(toast, "error")
  const server = catalog()
  const s = server.sources[0]
  s.job = { id: 7, state: "queued", error: "" }
  let reads = 0
  setup(server, (path) => {
    if (path !== "/1?status=1") return
    reads++
    s.job = reads === 1 ? { id: 8, state: "running", error: "" } : { id: 8, state: "failed", error: "interrupted" }
    return status(s)
  })
  await expect.poll(() => failure.mock.calls[0]?.[0]).toContain("прервана")
  expect(reads).toBe(2)
  expect(success).not.toHaveBeenCalled()
})
