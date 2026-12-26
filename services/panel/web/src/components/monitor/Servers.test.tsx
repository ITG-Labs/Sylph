import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { createMemoryRouter, RouterProvider } from "react-router"
import { afterEach, expect, it, vi } from "vitest"
import { router as panel } from "@/router"

const root = "/api/monitor/v1/admin/"
const id = "7412f8bd-ea11-48f1-b7b4-df42d41bba45"
const cid = "31daace1-4f07-5451-aef5-78134a9c0023"
const sid = "206474f6-4d24-58ab-b627-e1586ed73ef1"
const at = "2026-12-22T11:30:45.123456789Z"
const signal = { status: "up", source: "collector", observed_at: at, reason: "" }
const host = {
  id, name: "Омск", location: "RU", status: "active", stale: false, collector: signal, logs_allowed: true,
  observed_at: at, seen_at: at, generation: 1, bindings: null, inventory_at: at, inventory_stale: false,
  container_count: 1, sources: null, os: "debian-13", version: "1.2.3", renewal: "ok", samples: [
    { metric: "cpu_percent", value: 94 }, { metric: "memory_used_percent", value: 0 },
    { metric: "collector_queue_bytes", value: 1024 }, { metric: "collector_losses_total", value: 0 },
  ],
}
const docker = {
  id: cid, host_id: id, container: "sylph-panel-1", observed_at: at, stale: false, logs_allowed: true,
  fields: { instance: "f".repeat(64), service: "panel", name: "panel-1", project: "sylph", image: "panel:1.0", state: "running",
    health: "healthy", logs: "eligible", trusted: "true", one_shot: "false", restarts: "0", oom: "false", started_at: at },
  samples: [
    { metric: "container_cpu_percent", value: 135, container: "sylph-panel-1" },
    { metric: "container_memory_bytes", value: 1048576, container: "sylph-panel-1" },
  ],
}
const service = {
  id: sid, role: "panel", cert_cn: "192.0.2.8", version: "1.0", host_id: "", last_seen: null, last_request_at: at,
  cert_not_after: null, observed_at: at, stale: false,
  process: { status: "unknown", source: "docker", observed_at: null, reason: "unbound" },
  heartbeat: { status: "unknown", source: "core", observed_at: null, reason: "no_heartbeat" },
  request: { ...signal, source: "core" }, external: { ...signal, source: "probe" }, check_id: cid, availability: 0, coverage: 0.75,
}
const list = (items: unknown[], stale = false) => Response.json({ items, next_cursor: "", observed_at: at, stale })
const button = (name: string) => screen.getByRole("button", { name })
const refresh = () => fireEvent.click(button("Обновить"))
const failure = () => Response.json({ code: "service_unavailable" }, { status: 503 })
const containerPath = `servers/${id}/containers/${cid}`
const boundHost = { ...host, bindings: [{ role: "panel", cn: service.cert_cn }] }
const processSignal = { ...signal, source: "docker", status: "running", reason: "healthy" }
const boundService = { ...service, host_id: id, process: processSignal, stale: true }
const journal = () => screen.queryByRole("link", { name: "Открыть журнал" })

function setup(path: string, respond?: (path: string, init: RequestInit) => Response | Promise<Response> | undefined) {
  const calls: string[] = []
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal("fetch", async (url: string, init: RequestInit) => {
    if (url === "/auth/me") return Response.json({ name: "Иван", monitor_enabled: true })
    const suffix = url.slice(root.length)
    calls.push(`${init.method} ${suffix}`)
    const response = respond?.(suffix, init)
    if (response) return response
    if (suffix === "overview") return Response.json({ observed_at: at, stale: false })
    if (suffix === `hosts/${id}`) return Response.json(host)
    if (suffix === "hosts") return list([host])
    if (suffix === `containers/${cid}?host_id=${id}`) return Response.json(docker)
    if (suffix === `containers?host_id=${id}`) return list([docker])
    if (suffix.includes("metric=container_memory_bytes")) return list([{ label: docker.container, points: [
      { at, min: 0, avg: 1048576, max: 2097152 },
    ] }])
    if (suffix.startsWith("series?")) return list([{ label: id, points: [{ at, min: 0, avg: 1, max: 2 }] }])
    return list([])
  })
  const router = createMemoryRouter(panel.routes, { initialEntries: ["/monitor/" + path] })
  const client = new QueryClient()
  render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>)
  return { router, calls, client }
}

afterEach(() => {
  cleanup()
  vi.useRealTimers()
  onlineManager.setOnline(true)
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

it("sorts and searches by location, retaining public filters through host resources and Docker", async () => {
  const { router, calls } = setup("servers?range=6h&sort=name", path => path === "hosts"
    ? list([host, { ...host, name: "Альфа", location: "DE", id: sid, samples: [] }]) : undefined)
  await screen.findByRole("link", { name: /Омск/ })
  expect(screen.getAllByRole("link", { name: /Омск|Альфа/ })[0].textContent).toContain("Альфа")
  fireEvent.change(screen.getByRole("textbox", { name: "Поиск серверов" }), { target: { value: "ru" } })
  expect(screen.queryByText("Альфа")).toBeNull()
  fireEvent.click(screen.getByRole("link", { name: /Омск/ }))
  await screen.findByText(/1\.2\.3/)
  expect(document.body.textContent).toMatch(/Очередь.*1 КБ.*Потери.*0/)
  await waitFor(() => expect(screen.getAllByRole("slider").length).toBeGreaterThanOrEqual(4))
  const cpu = new URLSearchParams(calls.find(c => c.includes("metric=cpu_percent"))!.split("?")[1])
  expect(Date.parse(cpu.get("to")!) - Date.parse(cpu.get("from")!)).toBe(21600000)
  expect(cpu.get("host_id")).toBe(id)
  fireEvent.mouseDown(screen.getByRole("tab", { name: /Контейнеры/ }), { button: 0 })
  fireEvent.click(await screen.findByRole("link", { name: /panel-1/ }))
  await screen.findByText(docker.fields.instance)
  expect(router.state.location.pathname).toBe(`/monitor/${containerPath}`)
  expect(router.state.location.search).toContain("range=6h")
  expect(router.state.location.search).toContain("q=ru")
  expect(document.body.textContent).toMatch(/panel:1.0/)
  expect(document.body.textContent).toContain("135%")
  expect((await screen.findByRole("slider", { name: "Память" })).getAttribute("aria-valuetext")).toContain("1 МиБ · мин/макс 0 / 2")
  await waitFor(() => expect(calls.some(c => c.includes("metric=container_cpu_percent") && c.includes("container=sylph-panel-1"))).toBe(true))
  await act(() => router.navigate(-1))
  expect(await screen.findByRole("link", { name: /panel-1/ })).toBeTruthy()
})

it.each(["third party", "stale", "superseded inventory", "untrusted", "unsupported", "withdrawn", "wrong host"])("blocks logs for %s", async kind => {
  setup(containerPath, path => {
    if (!path.startsWith("containers/")) return
    return Response.json({ ...docker, stale: kind === "stale", logs_allowed: kind !== "withdrawn",
      host_id: kind === "wrong host" ? sid : id, observed_at: kind === "superseded inventory" ? "2026-12-22T11:30:35Z" : at,
      fields: { ...docker.fields, service: kind === "third party" ? "xray" : "panel",
        trusted: String(kind !== "untrusted"), logs: kind === "unsupported" ? "unsupported" : "eligible" } })
  })
  await screen.findByText(kind === "wrong host" ? "Контейнер не найден" : docker.fields.instance)
  const thirdPartyLogLink = screen.queryByRole("link", { name: "Открыть журнал" })
  expect(thirdPartyLogLink).toBeNull()
})

it("links an authorized instance only while live and drops cached status after 503", async () => {
  let failed = false
  setup(`${containerPath}?from=${at}`, path => failed && path.startsWith("containers/") ? failure() : undefined)
  const href = (await screen.findByRole("link", { name: "Открыть журнал" })).getAttribute("href")!
  expect(href).toContain("/monitor/logs?")
  expect(href).toContain(`host_id=${id}`)
  expect(href).toContain("service=panel")
  expect(new URL(href, location.origin).searchParams.get("from")).toBe(at)
  act(() => onlineManager.setOnline(false))
  expect(screen.queryByRole("link", { name: "Открыть журнал" })).toBeNull()
  failed = true
  act(() => onlineManager.setOnline(true))
  await screen.findByText(/Хранилище мониторинга недоступно/)
  expect(screen.queryByText("Запущен")).toBeNull()
  expect(screen.queryByRole("link", { name: "Открыть журнал" })).toBeNull()
})

it.each([
  [containerPath, `hosts/${id}`],
  [containerPath, `containers/${cid}?host_id=${id}`],
  [`services/${sid}`, "hosts"],
  [`services/${sid}`, "services"],
  [`services/${sid}`, `containers?host_id=${id}`],
])("waits after reconnect on %s for a fresh %s before restoring logs", async (route, delayed) => {
  let hold = false
  let release: (() => void) | undefined
  const { client } = setup(route, path => {
    const reply = () => {
      if (path === "hosts") return list([boundHost])
      if (path === "services") return list([boundService], true)
      if (path === `hosts/${id}`) return Response.json(host)
      if (path === `containers?host_id=${id}`) return list([docker])
      return Response.json(docker)
    }
    if (hold && path === delayed) return new Promise(resolve => { release = () => resolve(reply()) })
    if (path === "hosts" || path === "services") return reply()
  })
  await screen.findByRole("link", { name: "Открыть журнал" })
  act(() => onlineManager.setOnline(false))
  expect(journal()).toBeNull()
  hold = true
  act(() => onlineManager.setOnline(true))
  await waitFor(() => {
    expect(release).toBeDefined()
    expect(client.isFetching()).toBe(1)
  })
  expect(journal()).toBeNull()
  await act(async () => release!())
  await screen.findByRole("link", { name: "Открыть журнал" })
  release = undefined
  refresh()
  await waitFor(() => expect(release).toBeDefined())
  expect(journal()).toBeTruthy()
  await act(async () => release!())
  await waitFor(() => expect(client.isFetching()).toBe(0))
})

it.each([
  [containerPath, `hosts/${id}`],
  [`services/${sid}`, "hosts"],
])("rechecks the host before exposing logs after a short hide on %s", async (route, delayed) => {
  const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible")
  let hold = false
  let release: (() => void) | undefined
  setup(route, path => {
    if (hold && path === delayed) return new Promise(resolve => {
      release = () => resolve(path === "hosts" ? list([boundHost]) : Response.json(host))
    })
    if (path === "hosts") return list([boundHost])
    if (path === "services") return list([boundService], true)
  })
  await screen.findByRole("link", { name: "Открыть журнал" })
  hold = true
  visibility.mockReturnValue("hidden")
  fireEvent(document, new Event("visibilitychange"))
  expect(release).toBeUndefined()
  visibility.mockReturnValue("visible")
  fireEvent(document, new Event("visibilitychange"))
  expect(journal()).toBeNull()
  await waitFor(() => expect(release).toBeDefined())
  expect(journal()).toBeNull()
  await act(async () => release!())
  await screen.findByRole("link", { name: "Открыть журнал" })
})

it("keeps the grant during ordinary polling but ignores late pre-disconnect success if the grant is revoked", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] })
  const pending: ((res: Response) => void)[] = []
  let hold = false
  const { client } = setup(containerPath, path => {
    if (hold && path === `hosts/${id}`) return new Promise(resolve => pending.push(resolve))
  })
  await screen.findByRole("link", { name: "Открыть журнал" })
  hold = true
  await act(() => vi.advanceTimersByTimeAsync(10000))
  expect(pending).toHaveLength(1)
  expect(journal()).toBeTruthy()
  act(() => onlineManager.setOnline(false))
  act(() => onlineManager.setOnline(true))
  await waitFor(() => expect(pending).toHaveLength(2))
  await act(async () => pending[0](Response.json(host)))
  expect(journal()).toBeNull()
  await act(async () => pending[1](Response.json({ ...host, name: "Доступ отозван", logs_allowed: false })))
  await screen.findByRole("link", { name: "Доступ отозван" })
  expect(client.isFetching()).toBe(0)
  expect(journal()).toBeNull()
})

it("hides old host navigation and incidents until the service and role/CN agree again", async () => {
  let linked = true
  const { client } = setup(`services/${sid}`, path => {
    if (path === "hosts") return list([linked ? boundHost : { ...host, bindings: [{ role: "panel", cn: "other" }] }])
    if (path === "services") return list([boundService], true)
    if (path === `incidents?host_id=${id}`) return list([{
      id: cid, status: "open", host_id: id, source: `host:${id}`, object: "cpu", rule: "cpu", opened_at: at,
      duration_sec: 30, problem: { text: "Инцидент в Омске" },
    }])
  })
  await screen.findByText("Инцидент в Омске")
  await screen.findByRole("link", { name: "Открыть журнал" })
  linked = false
  await act(() => client.refetchQueries({ queryKey: ["monitor", "list", "hosts"] }))
  await waitFor(() => expect(journal()).toBeNull())
  expect(screen.queryByRole("link", { name: "Омск" })).toBeNull()
  expect(screen.queryByText("Инцидент в Омске")).toBeNull()
  expect(screen.queryByRole("link", { name: "panel-1" })).toBeNull()
  linked = true
  await act(() => client.refetchQueries({ queryKey: ["monitor", "list", "hosts"] }))
  await screen.findByRole("link", { name: "Омск" })
  await screen.findByText("Инцидент в Омске")
  expect(await screen.findByRole("link", { name: "Открыть журнал" })).toBeTruthy()
})

it.each(["ambiguous", "stale", "new snapshot"])("withholds Docker links on %s until all three sources agree", async reason => {
  const next = "2026-12-22T11:30:55.123456789Z"
  let step = 0
  const { client } = setup(`services/${sid}`, path => {
    if (path === "hosts") return list([{ ...boundHost, inventory_at: step >= 2 ? next : at }])
    if (path === `containers?host_id=${id}`) return list([{ ...docker, observed_at: step >= 3 ? next : at }])
    if (path === "services") {
      const process = step === 1 && reason !== "new snapshot"
        ? { ...processSignal, status: "unknown", observed_at: reason === "ambiguous" ? null : at, reason }
        : { ...processSignal, observed_at: step ? next : at }
      return list([{ ...boundService, process }], true)
    }
  })
  const update = (key: string) => act(() => client.refetchQueries({ queryKey: ["monitor", "list", key] }))
  await screen.findByRole("link", { name: "Открыть журнал" })
  step = 1
  await update("services")
  const process = screen.getByText("Процесс").parentElement!
  await within(process).findByText(reason === "ambiguous" ? "Несколько контейнеров" : reason === "stale" ? "Данные устарели" : /Docker · .*14:30:55/)
  expect(journal()).toBeNull()
  expect(screen.queryByRole("link", { name: "panel-1" })).toBeNull()
  step = 2
  await update("hosts")
  expect(journal()).toBeNull()
  expect(screen.queryByRole("link", { name: "panel-1" })).toBeNull()
  step = 3
  await update(`containers?host_id=${id}`)
  if (reason !== "new snapshot") {
    expect(journal()).toBeNull()
    await update("services")
  }
  expect(await screen.findByRole("link", { name: "Открыть журнал" })).toBeTruthy()
  expect(screen.getByRole("link", { name: "panel-1" })).toBeTruthy()
  expect(screen.getByText("Запущен")).toBeTruthy()
})

it("requires confirmation to re-enroll the restored host under its original UUID", async () => {
  const { calls } = setup(`servers/${id}`, path => {
    if (path === `hosts/${id}`) return Response.json({ ...host, status: "reenroll_required", stale: true, collector: { ...signal, status: "reenroll_required" } })
    if (path.endsWith("/enroll")) return failure()
  })
  await screen.findByText("Требуется повторная регистрация")
  fireEvent.click(button("Повторная регистрация"))
  expect(calls.some(c => c.startsWith("POST"))).toBe(false)
  const dialog = within(screen.getByRole("dialog"))
  expect(dialog.getByText(new RegExp(id))).toBeTruthy()
  fireEvent.click(dialog.getByRole("button", { name: "Подтвердить повторную регистрацию" }))
  await dialog.findByRole("alert")
  expect(calls.filter(c => c.startsWith("POST"))).toEqual([`POST hosts/${id}/enroll`])
})

it("confirms role and CN explicitly, keeps rename and access changes separate, confirms revocation", async () => {
  const changes: unknown[] = []
  const { calls } = setup(`servers/${id}`, (path, init) => {
    if (path === `hosts/${id}` && init.method === "PATCH") {
      changes.push(JSON.parse(String(init.body)))
      return Response.json({ id })
    }
    if (path.endsWith("/revoke")) return new Response(null, { status: 204 })
  })
  fireEvent.click(await screen.findByRole("button", { name: "Привязать роль" }))
  fireEvent.change(screen.getByLabelText("CN сертификата"), { target: { value: "panel.sylph" } })
  fireEvent.change(screen.getByLabelText("Роль"), { target: { value: "panel" } })
  expect(changes).toEqual([])
  fireEvent.click(button("Подтвердить привязку"))
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
  expect(changes).toEqual([{ role: "panel", cn: "panel.sylph", confirmed: true }])
  fireEvent.click(button("Изменить сервер"))
  fireEvent.change(screen.getByLabelText("Название сервера"), { target: { value: "Омск-2" } })
  fireEvent.click(screen.getByRole("switch", { name: "Журналы приложений Sylph" }))
  fireEvent.click(button("Сохранить"))
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
  expect(changes[1]).toEqual({ name: "Омск-2", logs_allowed: false })
  fireEvent.click(button("Отозвать доступ"))
  expect(calls.some(c => c.endsWith("/revoke"))).toBe(false)
  fireEvent.click(button("Подтвердить отзыв"))
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
  expect(calls).toContain(`POST hosts/${id}/revoke`)
})

it("never restores a concurrently withdrawn log grant when saving only the name", async () => {
  let allowed = true
  let patch: unknown
  const { client } = setup(`servers/${id}`, (path, init) => {
    if (path !== `hosts/${id}`) return
    if (init.method === "PATCH") {
      patch = JSON.parse(String(init.body))
      return Response.json({ id })
    }
    return Response.json({ ...host, logs_allowed: allowed })
  })
  fireEvent.click(await screen.findByRole("button", { name: "Изменить сервер" }))
  fireEvent.change(screen.getByLabelText("Название сервера"), { target: { value: "Склад" } })
  allowed = false
  await act(() => client.refetchQueries({ queryKey: ["monitor"], type: "active" }))
  await screen.findByText(/Журналы: отключены/)
  fireEvent.click(button("Сохранить"))
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
  expect(patch).toEqual({ name: "Склад" })
})

it("keeps successful Core calls distinct from missing heartbeat and never binds by IP or name", async () => {
  setup(`services/${sid}`, path => {
    if (path === "services") return list([service])
    if (path === "hosts") return list([{ ...host, name: service.cert_cn, ip: service.cert_cn }])
    if (path.startsWith("containers")) return list([docker])
  })
  await screen.findByText("Нет heartbeat")
  expect(screen.getByText("Успешный запрос к Core").parentElement?.textContent).toContain("14:30:45 МСК")
  expect(screen.queryByRole("link", { name: /192\.0\.2\.8|panel-1|журнал/i })).toBeNull()
  expect(screen.getByText("Сервер").parentElement?.textContent).toContain("Нет привязки")
  expect(screen.getByText("Процесс").parentElement?.textContent).toContain("Нет привязки")
})

it("shows last successful request alongside absent heartbeat in the service list and links by service UUID", async () => {
  setup("services?range=7d", path => path === "services" ? list([service]) : undefined)
  const row = await screen.findByRole("link", { name: /Нет heartbeat/ })
  expect(row.getAttribute("href")).toBe(`/monitor/services/${sid}?range=7d`)
  expect(row.textContent).toContain("Успешный запрос к Core")
  expect(within(row).getByText("Успешный запрос к Core").parentElement?.textContent).toContain("14:30:45 МСК")
})

it("removes service logs when the server withdraws permission before the Docker response changes", async () => {
  let allowed = true
  setup(`services/${sid}`, path => {
    if (path === "hosts") return list([{ ...host, name: allowed ? "До изменения" : "После изменения", logs_allowed: allowed,
      bindings: [{ role: "panel", cn: service.cert_cn }] }])
    if (path === "services") return list([{ ...service, host_id: id, process: { ...signal, source: "docker", status: "running" } }])
  })
  expect(await screen.findByRole("link", { name: "Открыть журнал" })).toBeTruthy()
  allowed = false
  refresh()
  await screen.findByRole("link", { name: "После изменения" })
  expect(screen.queryByRole("link", { name: "Открыть журнал" })).toBeNull()
})

it("retains live Docker and probe during stale Core but withholds all three on a services HTTP failure", async () => {
  let fail = false
  setup(`services/${sid}`, path => path === "services" ? fail ? failure() : list([{
    ...service, host_id: id, stale: true, process: { ...signal, source: "docker", status: "running" },
  }], true) : undefined)
  await screen.findByText("Запущен")
  expect(screen.getByText("Внешняя проверка").parentElement?.textContent).toContain("На связи")
  expect(screen.getByText("Успешный запрос к Core").parentElement?.textContent).toContain("устарели")
  fail = true
  refresh()
  await screen.findByText(/Хранилище мониторинга недоступно/)
  expect(screen.queryByText("Запущен")).toBeNull()
  expect(screen.getByText("Внешняя проверка").parentElement?.textContent).toContain("устарели")
  expect(screen.queryByRole("link", { name: "Открыть журнал" })).toBeNull()
})

it("keeps certificate issuers and local validity visible independently of Core", async () => {
  setup("services/certificates", path => path === "certificates" ? list([
    { id: "cert:core", host_id: "", issuer: "Sylph CA", signal: { ...signal, source: "core", status: "valid" }, expires_at: at, stale: true },
    { id: `collector:${id}`, host_id: id, issuer: "Collector CA", signal: { ...signal, source: "registry", status: "valid" }, expires_at: at, stale: false },
  ], true) : undefined)
  await screen.findByText("Collector CA")
  expect(screen.getByText("Sylph CA")).toBeTruthy()
  expect(screen.getAllByText("Действителен")).toHaveLength(1)
  expect(document.body.textContent).toContain("22.12.2026")
  expect(document.body.textContent).toContain("Реестр")
})
