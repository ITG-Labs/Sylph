import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { createMemoryRouter, RouterProvider } from "react-router"
import { afterEach, expect, it, vi } from "vitest"
import { NodeRoutingSection } from "@/components/node/NodeRoutingSection"
import type { ClientRoutingView, ClientRule } from "@/lib/clientRouting"
import type { GeoCatalog } from "@/lib/geo"
import { starterDoc, type Profile } from "@/lib/routing"
import type { Node } from "@/lib/types"
import { ClientRoutingPage } from "@/pages/ClientRoutingPage"
import { GeoPage } from "@/pages/GeoPage"
import { ProfilePage } from "@/pages/ProfilePage"
import { RoutingPage } from "@/pages/RoutingPage"

const date = "2026-12-20T08:00:00Z"
const node = { id: 8, name: "Амстердам", profile_id: 2, agent_geo_v2: true } as Node
const lost: ClientRule = { name: "Реклама", action: "block", ip: ["geoip:gone"], disabled: true, disabled_reason: "missing_geo" }
const initial: ClientRoutingView = {
  revision: 5, updated_at: date, rules: [{ name: "Офис", action: "proxy", domain: ["domain:example.net"] }, lost],
  geo: { loaded: true, release: "", fetched_at: null }, missing: [[], ["geoip:gone"]], overlaps: [], issues: [[], []],
}

function profile(id: number, name: string): Profile {
  const doc = starterDoc()
  if (id === 1) doc.outbounds.push({ kind: "cascade", tag: "via", cascade: { node_id: 8 } })
  doc.rules = [{ to: "block", plans: [4] }]
  return { id, name, revision: 7, doc, nodes: id === 2 ? 1 : 0, node_ids: id === 2 ? [8] : [], warnings: [], missing: [[]], created_at: date, updated_at: date }
}

function setup(entry: string, options: {
  node?: Node
  profiles?: Profile[]
  client?: ClientRoutingView
  ready?: boolean
  srs?: GeoCatalog["srs"]
  sourceRevision?: number
  handle?: (path: string, req: RequestInit) => Response | Promise<Response> | undefined
} = {}) {
  const profiles = options.profiles ?? [profile(1, "Главный"), profile(2, "Европа")]
  const client = options.client ?? structuredClone(initial)
  const writes: { path: string; body: ReturnType<typeof JSON.parse> }[] = []
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} })
  HTMLElement.prototype.scrollIntoView = vi.fn()
  vi.stubGlobal("fetch", async (url: string, req: RequestInit) => {
    const path = url.replace("/api/core/v1/admin/", "")
    if (req.method === "PUT" || req.method === "PATCH") writes.push({ path, body: JSON.parse(String(req.body)) })
    const response = options.handle?.(path, req)
    if (response) return response
    if (path.startsWith("geo-sources?scope=")) {
      const scope = path.split("=")[1]
      const ready = options.ready ?? true
      const sources = (scope === "server" ? ["geoip", "geosite", "custom"] : ["geoip", "geosite"]).map((name, i) => ({
        id: i + 1, active_id: i + 1, scope, name, label: name, revision: options.sourceRevision ?? 1, ready, kind: i === 1 ? "domain" : "ip",
        protected: i < 2, dependencies: [], nodes: [], size: 12, checked_at: date, job: null, url: `https://example.net/${name}.dat`,
      }))
      return Response.json({ sources, ready, problems: [], incompatible_nodes: [], srs: options.srs ?? null })
    }
    if (path.endsWith("/categories")) return Response.json({ revision: 1, categories: [{ code: "ru", count: 8 }] })
    if (path === "nodes") return Response.json([options.node ?? node])
    if (path === "plans") return Response.json([{ id: 4, name: "Базовый" }])
    if (path === "profiles") return Response.json(profiles)
    if (path === "client-routing/issues") return Response.json(JSON.parse(String(req.body)).rules.map(() => []))
    if (req.method === "PATCH") return Response.json({ ok: true })
    const data = path === "client-routing" ? client : profiles.find((p) => path === `profiles/${p.id}`)
    if (!data) return Response.json({}, { status: 404 })
    if (req.method === "PUT") {
      Object.assign(data, JSON.parse(String(req.body)), { revision: data.revision + 1 })
      if (data === client) {
        client.missing = client.rules.map((r) => r.ip?.filter((v) => v === "geoip:gone") ?? [])
        client.issues = client.rules.map(() => [])
      }
    }
    return Response.json(data)
  })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const router = createMemoryRouter([
    { path: "/geo", element: <GeoPage scope="server" /> },
    { path: "/geo/clients", element: <GeoPage scope="client" /> },
    { path: "/routing/clients", element: <ClientRoutingPage /> },
    { path: "/routing/:id", element: <ProfilePage /> },
    { path: "/routing", element: <RoutingPage /> },
    { path: "/node", element: <NodeRoutingSection node={options.node ?? node} /> },
  ], { initialEntries: [entry] })
  render(<QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider>)
  return { writes, router, qc }
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  Reflect.deleteProperty(HTMLElement.prototype, "scrollIntoView")
})

const button = (name: string) => screen.getByRole<HTMLButtonElement>("button", { name })
const click = (name: string) => fireEvent.click(button(name))
const fill = (name: string, value: string) => fireEvent.change(within(screen.getByRole("dialog")).getByLabelText(name), { target: { value } })
const select = async (label: string, name: string) => {
  fireEvent.keyDown(screen.getByRole("combobox", { name: label }), { key: "Enter" })
  fireEvent.keyDown(await screen.findByRole("option", { name }), { key: "Enter" })
}
const submit = async (name: string) => {
  await waitFor(() => expect(button(name).disabled).toBe(false))
  click(name)
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
}
const create = async () => {
  fireEvent.click(await screen.findByRole("checkbox", { name: "geoip:ru" }))
  click("Создать правило")
  await screen.findByRole("dialog")
}

const directions = (count: number): ClientRoutingView => ({
  ...structuredClone(initial),
  rules: Array.from({ length: count }, (_, i) => ({ name: `Узел ${i+1}`, action: "node", node_id: i+1, domain: ["domain:net.org"] })),
  issues: Array.from({ length: count }, (_, i) => i >= 32 ? [{ client: "simplexray", reason: "limits", skip: true }] : []),
  missing: Array.from({ length: count }, () => []),
})

it("checks one ordered draft after moving, disabling and enabling a direction", async () => {
  const requests: ClientRule[][] = []
  let release!: (response: Response) => void
  const late = new Promise<Response>((resolve) => { release = resolve })
  setup("/routing/clients", { client: directions(33), handle(path, req) {
    if (path !== "client-routing/issues") return
    const { rules } = JSON.parse(String(req.body))
    requests.push(rules)
    if (requests.length === 2) return late
    return Response.json(directions(33).issues)
  } })
  const warning = /SimpleXray:.*32 блока/
  expect((await screen.findByText(warning)).closest("article")?.textContent).toContain("Узел 33")
  fireEvent.keyDown(screen.getByRole("button", { name: "Действия · Узел 33" }), { key: "Enter" })
  fireEvent.click(await screen.findByRole("menuitem", { name: "Выше" }))
  await waitFor(() => expect(requests).toHaveLength(1))
  expect(requests[0].slice(-2).map((r) => r.node_id)).toEqual([33,32])
  expect((await screen.findByText(warning)).closest("article")?.textContent).toContain("Узел 32")
  fireEvent.click(screen.getByRole("switch", { name: "Включить Узел 2" }))
  await waitFor(() => expect(requests).toHaveLength(2))
  expect(requests[1][1].disabled).toBe(true)
  expect(screen.queryByText(warning)).toBeNull()
  fireEvent.click(screen.getByRole("switch", { name: "Включить Узел 2" }))
  await screen.findByText(warning)
  await act(async () => release(Response.json(Array(33).fill([]))))
  expect(screen.getByText(warning).closest("article")?.textContent).toContain("Узел 32")
}, 15000)

it("checks the appended catalog direction against all 32 earlier targets", async () => {
  const seen: ClientRule[][] = []
  setup("/geo/clients", { client: directions(32), handle(path, req) {
    if (path !== "client-routing/issues") return
    seen.push(JSON.parse(String(req.body)).rules)
    return Response.json(directions(33).issues)
  } })
  await create()
  await screen.findByRole("textbox", { name: "Название" })
  fill("Название", "Домой")
  await waitFor(() => expect(seen).toHaveLength(1))
  expect(seen[0]).toEqual([...directions(32).rules, { name: "Домой", action: "direct", ip: ["geoip:ru"] }])
  expect(await within(screen.getByRole("dialog")).findByText(/SimpleXray:.*32 блока/)).toBeTruthy()
})

it("previews repairs for Incy without counting a disabled rule in the SimpleXray limit", async () => {
  const client = directions(34)
  client.rules[32].disabled = true
  client.issues[32] = []
  const seen: ClientRule[][] = []
  setup("/routing/clients?rule=32", { client, handle(path, req) {
    if (path !== "client-routing/issues") return
    const { rules } = JSON.parse(String(req.body))
    seen.push(rules)
    const issues = directions(34).issues
    issues[32].push({ client: "incy", reason: "node_via_active", skip: false })
    return Response.json(issues)
  } })
  const dialog = within(await screen.findByRole("dialog"))
  await dialog.findByText(/Incy:.*активный сервер/)
  expect(seen[0][32].node_id).toBe(33)
  expect(dialog.queryByText(/SimpleXray:.*32 блока/)).toBeNull()
})

it("resets a cascade, names the affected node and inserts the catalog rule before plan rules", async () => {
  const { writes, router } = setup("/geo")
  await create()
  await screen.findByRole("combobox", { name: "Направление" })
  await select("Направление", "via · Каскад")
  await select("Серверный профиль", "Европа")
  const target = screen.getByRole("combobox", { name: "Направление" }).textContent?.split(" ")[0]
  expect(target).toBe("direct")
  expect(screen.getByRole("dialog").textContent).toMatch(/Амстердам.*соединения прервутся/)
  click("Домены, IP, порты и сеть")
  fill("Домены, IP и подсети", "example.org\n2001:db8::/32\ncustom:!ru\ngeosite:ru@ads")
  expect(screen.getByText(/Домен и IP должны совпасть одновременно/)).toBeTruthy()
  await submit("Добавить правило")
  expect(writes[0].path).toBe("profiles/2")
  expect(writes[0].body).toMatchObject({ revision: 7, doc: { rules: [
    { to: "direct", domain: ["example.org", "geosite:ru@ads"], ip: ["geoip:ru", "2001:db8::/32", "custom:!ru"] },
    { plans: [4], to: "block" },
  ] } })
  expect(router.state.location.pathname).toBe("/routing/2")
})

it("opens the client catalog editor, rejects mixed conditions and ignores late issue responses", async () => {
  let resolve!: (response: Response) => void
  const slow = new Promise<Response>((done) => { resolve = done })
  const seen: ClientRule[] = []
  const { writes, router } = setup("/geo/clients", { client: structuredClone(initial), handle(path, req) {
    if (path !== "client-routing/issues") return
    const rule = JSON.parse(String(req.body)).rules[2]
    seen.push(rule)
    return rule.port ? Response.json([[], [], [
      { client: "incy", reason: "port", skip: true },
      { client: "itgray", reason: "srs_source", skip: false },
      { client: "itgray", reason: "srs_missing", skip: true },
    ]]) : slow
  } })
  await create()
  await screen.findByRole("textbox", { name: "Название" })
  fill("Название", "Домой")
  click("Домены, IP, порты и сеть")
  await waitFor(() => expect(seen).toHaveLength(1))
  fill("Домены, IP и подсети", "example.com")
  expect(button("Добавить правило").disabled).toBe(true)
  expect(screen.getByText(/Разделите IP и домены/)).toBeTruthy()
  fill("Домены, IP и подсети", "::1")
  fill("Порты", "443")
  await screen.findByText(/Incy:.*порт/)
  await act(async () => resolve(Response.json([[], [], []])))
  expect(screen.getByText(/Incy:.*порт/)).toBeTruthy()
  expect(screen.getByText(/ITG Ray:.*runetfreedom/)).toBeTruthy()
  expect(screen.getByText(/ITG Ray:.*пропущено/)).toBeTruthy()
  await submit("Добавить правило")
  expect(writes[0].body).toEqual({ revision: 5, rules: [...initial.rules, { name: "Домой", action: "direct", ip: ["geoip:ru", "::1"], port: "443" }] })
  expect(router.state.location.pathname).toBe("/routing/clients")
  await screen.findByText("Домой")
  expect(screen.queryByRole("button", { name: "Профиль Incy" })).toBeNull()
})

it("keeps the disabled reason through reordering and lets the user explicitly enable only after repair", async () => {
  const { writes, router } = setup("/routing/clients", { client: structuredClone(initial) })
  const toggle = () => screen.getByRole<HTMLButtonElement>("switch", { name: "Включить Реклама" })
  fireEvent.keyDown(await screen.findByRole("button", { name: "Действия · Реклама" }), { key: "Enter" })
  fireEvent.click(await screen.findByRole("menuitem", { name: "Выше" }))
  expect(toggle().disabled).toBe(true)
  await act(async () => { await router.navigate("/routing/clients?rule=1") })
  await screen.findByRole("dialog")
  expect(screen.getByDisplayValue("Реклама")).toBeTruthy()
  await submit("Отмена")
  expect(router.state.location.search).toBe("")
  await waitFor(() => expect(button("Сохранить").disabled).toBe(false))
  click("Сохранить")
  await waitFor(() => expect(writes.length).toBe(1))
  const saved = writes[0].body
  expect(saved.rules[0].disabled).toBe(true)
  expect(saved.rules[0].disabled_reason).toBe("missing_geo")
  fireEvent.click(screen.getAllByRole("button", { name: "Изменить правило" })[0])
  click("Убрать geoip:gone")
  fireEvent.click(await screen.findByRole("checkbox", { name: "geoip:ru" }))
  await submit("Сохранить")
  expect(toggle().getAttribute("aria-checked")).toBe("false")
  fireEvent.click(toggle())
  click("Сохранить")
  await waitFor(() => expect(writes.length).toBe(2))
  expect(writes[1].body.rules[0]).toEqual({ name: "Реклама", action: "block", ip: ["geoip:ru"] })
})

it("checks an enabled copy after repair and keeps the Incy port warning on manual enable", async () => {
  const checked: ClientRule[] = []
  const { writes } = setup("/routing/clients?rule=1", { handle(path, req) {
    if (path !== "client-routing/issues") return
    const rule = JSON.parse(String(req.body)).rules[1]
    checked.push(rule)
    return Response.json([[], rule.disabled || !rule.port ? [] : [{ client: "incy", reason: "port", skip: true }]])
  } })
  await screen.findByRole("dialog")
  click("Убрать geoip:gone")
  click("Домены, IP, порты и сеть")
  fill("Порты", "443")
  await screen.findByText(/Incy:.*порт/)
  await submit("Сохранить")
  const toggle = screen.getByRole("switch", { name: "Включить Реклама" })
  expect(toggle.getAttribute("aria-checked")).toBe("false")
  expect(screen.queryByText(/Incy:.*порт/)).toBeNull()
  fireEvent.click(toggle)
  expect(screen.getByText(/Incy:.*порт/)).toBeTruthy()
  expect(checked).toEqual([{ name: "Реклама", action: "block", port: "443" }])
  click("Сохранить")
  await waitFor(() => expect(writes[0].body.rules[1]).toEqual(checked[0]))
})

it("checks a previously disabled rule on direct enable and waits for a successful retry before saving", async () => {
  const client = structuredClone(initial)
  client.rules[1] = { ...lost, ip: ["geoip:ru"], port: "53" }
  client.missing = [[], []]
  const checked: ClientRule[] = []
  const { writes } = setup("/routing/clients", { client, handle(path, req) {
    if (path !== "client-routing/issues") return
    checked.push(JSON.parse(String(req.body)).rules[1])
    if (checked.length === 1) return Response.json({ code: "busy" }, { status: 429 })
    return Response.json([[], [{ client: "incy", reason: "port", skip: true }]])
  } })
  fireEvent.click(await screen.findByRole("switch", { name: "Включить Реклама" }))
  expect(button("Сохранить").disabled).toBe(true)
  fireEvent.click(await screen.findByRole("button", { name: "Повторить" }))
  await screen.findByText(/Incy:.*порт/)
  expect(checked[0]).toEqual({ name: "Реклама", action: "block", ip: ["geoip:ru"], port: "53" })
  expect(checked[1]).toEqual(checked[0])
  expect(button("Сохранить").disabled).toBe(false)
  click("Сохранить")
  await waitFor(() => expect(writes[0].body.rules[1]).toEqual(checked[0]))
})

it("rechecks the open catalog editor on SRS status and release changes and ignores late replies", async () => {
  let resolve!: (response: Response) => void
  const slow = new Promise<Response>((done) => { resolve = done })
  const srs: NonNullable<GeoCatalog["srs"]> = { status: "loaded", release: "1", fetched_at: date, checked_at: date, error: "" }
  let calls = 0
  const { qc } = setup("/geo/clients", { srs, handle(path) {
    if (path !== "client-routing/issues") return
    calls++
    if (srs.release === "2") return slow
    if (srs.status === "stale") return Response.json([[], [], [{ client: "itgray", reason: "srs_stale", skip: false }]])
    return Response.json([[], [], [{ client: "itgray", reason: "srs_missing", skip: true }]])
  } })
  const refresh = () => act(async () => { await qc.invalidateQueries({ queryKey: ["geo-catalog", "client"] }) })
  await create()
  await screen.findByRole("textbox", { name: "Название" })
  fill("Название", "География")
  await screen.findByText(/ITG Ray:.*пропущено/)
  srs.status = "stale"
  await refresh()
  await screen.findByText(/ITG Ray:.*последнему доступному/)
  srs.release = "2"
  await refresh()
  await waitFor(() => expect(calls).toBe(3))
  expect(button("Добавить правило").disabled).toBe(true)
  expect(screen.queryByText(/ITG Ray:/)).toBeNull()
  srs.release = "3"
  await refresh()
  await screen.findByText(/ITG Ray:.*последнему доступному/)
  await act(async () => resolve(Response.json([[], [], [{ client: "itgray", reason: "srs_missing", skip: true }]])))
  expect(screen.queryByText(/ITG Ray:.*пропущено/)).toBeNull()
  expect(button("Добавить правило").disabled).toBe(false)
})

it("refreshes draft and saved warnings when SRS changes independently of source revisions", async () => {
  const client = structuredClone(initial)
  client.rules[0] = { name: "Офис", action: "direct", ip: ["geoip:ru"] }
  client.issues[0] = [{ client: "itgray", reason: "srs_missing", skip: true }]
  const srs: NonNullable<GeoCatalog["srs"]> = { status: "loaded", release: "1", fetched_at: date, checked_at: date, error: "" }
  const { qc } = setup("/routing/clients", { client, srs, handle(path) {
    if (path !== "client-routing/issues") return
    return Response.json([client.issues[0], [], client.geo.srs_status === "unavailable"
      ? [{ client: "itgray", reason: "srs_unavailable", skip: false }]
      : srs.fetched_at === date ? client.issues[0] : []])
  } })
  await screen.findByText("Офис")
  click("Правило")
  fill("Название", "Черновик")
  fireEvent.click(await screen.findByRole("checkbox", { name: "geoip:ru" }))
  await submit("Добавить правило")
  expect(screen.getAllByText(/ITG Ray:.*пропущено/)).toHaveLength(2)
  srs.fetched_at = "2026-12-21T07:00:00Z"
  client.issues[0] = [{ client: "itgray", reason: "srs_source", skip: false }]
  await act(async () => { await qc.invalidateQueries({ queryKey: ["geo-catalog", "client"] }) })
  await screen.findByText(/ITG Ray:.*runetfreedom/)
  await waitFor(() => expect(screen.queryByText(/ITG Ray:.*пропущено/)).toBeNull())
  client.geo.srs_status = "unavailable"
  await act(async () => { await qc.invalidateQueries({ queryKey: ["client-routing"] }) })
  await screen.findByText(/ITG Ray:.*недоступен/)
  expect(screen.getByText("Черновик")).toBeTruthy()
})

it("reuses selected category codes while typing and rechecks them when data, revision or source changes", async () => {
  const p = profile(1, "Главный")
  p.doc.rules = [{ name: "Офис", to: "direct", ip: ["geoip:ru"] }]
  const { qc } = setup("/routing/1?rule=0", { profiles: [p] })
  const key = ["geo-categories", 1, 1]
  let reads = 0
  qc.setQueryData(key, { revision: 1, categories: [{ get code() { reads++; return "ru" }, count: 8 }] })
  await screen.findByRole("dialog")
  await waitFor(() => expect(button("Сохранить").disabled).toBe(false))
  expect(reads).toBeGreaterThan(0)
  const before = reads
  fill("Название", "Офис 1")
  fill("Название", "Офис 12")
  expect(reads).toBe(before)

  const warning = /Замените отсутствующие категории: geoip:ru/
  await act(async () => { qc.setQueryData(key, { revision: 1, categories: [] }) })
  await screen.findByText(warning)
  expect(button("Сохранить").disabled).toBe(true)
  const changeSource = (id: number, codes: string[]) => act(async () => {
    qc.setQueryData(["geo-categories", id, 2], { revision: 2, categories: codes.map((code) => ({ code, count: 8 })) })
    qc.setQueryData<GeoCatalog>(["geo-catalog", "server"], (catalog) => catalog && ({
      ...catalog, sources: catalog.sources.map((s) => s.name === "geoip" ? { ...s, revision: 2, id } : s),
    }))
  })
  await changeSource(1, ["ru"])
  await waitFor(() => expect(button("Сохранить").disabled).toBe(false))
  await changeSource(10, ["de"])
  await screen.findByText(warning)
  expect(button("Сохранить").disabled).toBe(true)
  expect(screen.getByDisplayValue("Офис 12")).toBeTruthy()
})

it("refreshes mismatched category revisions and shares the checked result with the picker", async () => {
  const client = structuredClone(initial)
  client.rules[0] = { name: "Офис", action: "direct", ip: ["geoip:ru"] }
  let loads = 0
  const options = { client, sourceRevision: 1, handle(path: string) {
    if (!path.endsWith("/categories")) return
    loads++
    options.sourceRevision = 2
    return Response.json({ revision: 2, categories: loads === 1 ? [] : [{ code: "ru", count: 8 }] })
  } }
  setup("/routing/clients?rule=0", options)
  await screen.findByRole("dialog")
  await waitFor(() => expect(button("Сохранить").disabled).toBe(false))
  fireEvent.click(screen.getByRole("button", { name: /^Категории/ }))
  expect((await screen.findByRole("checkbox", { name: "geoip:ru" })).getAttribute("aria-checked")).toBe("true")
  expect(loads).toBe(2)
})

it("edits a linked profile draft without losing hidden conditions, masks, plans or templates", async () => {
  const p = profile(2, "Европа")
  p.doc.outbounds.push({ kind: "proxy", tag: "out", proxy: { protocol: "socks", address: "example.com", port: 1080, has_secret: true, password: "***" } })
  const rule = { name: "Сети", to: "out", ip: ["geoip:!!ru", "geoip:!!!ru", "geoip:ru", "::1"], domain: ["regexp:x{2,4}", "geosite:ru@ads"], protocol: ["tls"], inbound: ["main"], network: "tcp,udp", port: "443" }
  p.doc.rules.unshift(rule)
  const { writes } = setup("/routing/2?rule=0", { profiles: [p] })
  await screen.findByRole("dialog")
  fill("Название", "Тест")
  click("Домены, IP, порты и сеть")
  await submit("Сохранить")
  fireEvent.keyDown(button("Шаблон"), { key: "Enter" })
  fireEvent.click(await screen.findByRole("menuitem", { name: /Блокировка торрентов/ }))
  click("Правило")
  fireEvent.mouseDown(screen.getByRole("tab", { name: "По тарифу" }), { button: 0 })
  fireEvent.click(await screen.findByRole("checkbox", { name: "Базовый" }))
  await submit("Добавить правило")
  expect(writes).toEqual([])
  click("Сохранить")
  expect(screen.getByRole("dialog").textContent).toContain("Амстердам")
  await submit("Сохранить")
  expect(writes[0].body.doc.rules).toEqual([{ ...rule, name: "Тест" }, { name: "Торренты", to: "block", protocol: ["bittorrent"] }, { plans: [4], to: "block" }, { plans: [4], to: "direct" }])
  expect(writes[0].body.doc.outbounds[2].proxy.password).toBe("***")
})

it("reloads a 409 without replaying the old enabled draft against the new revision", async () => {
  const client = structuredClone(initial)
  const { writes } = setup("/routing/clients", { client, handle(path, req) {
    if (path !== "client-routing" || req.method !== "PUT") return
    client.revision++
    client.rules[0] = { ...lost, name: "Изменено" }
    return Response.json({ code: "conflict", field: "revision" }, { status: 409 })
  } })
  fireEvent.click(await screen.findByRole("switch", { name: "Включить Офис" }))
  await waitFor(() => expect(button("Сохранить").disabled).toBe(false))
  click("Сохранить")
  await screen.findByText(/Правила изменились/)
  expect(button("Сохранить").disabled).toBe(true)
  click("Отменить")
  await screen.findByText("Изменено")
  expect(writes.map((w) => w.body.revision)).toEqual([5])
})

it("keeps the node menu during migration and sends confirmed unassignment only", async () => {
  const { writes } = setup("/node", { ready: false, node: { ...node, agent_geo_v2: false } })
  await screen.findByText(/временно недоступн/)
  await screen.findByText("открыть профиль")
  await select("Профиль маршрутизации", "без профиля — весь трафик напрямую")
  expect(writes).toEqual([])
  await submit("Снять")
  expect(writes).toEqual([{ path: "nodes/8", body: { profile_id: null, confirm_unassign: true } }])
})

it("blocks assignment after activation until the agent supports managed geo", async () => {
  setup("/node", { node: { ...node, agent_geo_v2: false, profile_id: null } })
  await screen.findByText(/Обновите агент/)
  expect(screen.getByRole<HTMLButtonElement>("combobox", { name: "Профиль маршрутизации" }).disabled).toBe(true)
})

it("allows only unassignment on an old agent and distinguishes staged and applied hashes", async () => {
  const { writes } = setup("/node", { node: { ...node, agent_geo_v2: false, geo_status: {
    geosite: { sha256: "a".repeat(64), applied_sha256: "b".repeat(64), error: "restart failed" },
  } } })
  await screen.findByText("открыть профиль")
  expect(screen.getByText(/Загружено/).textContent).toContain("a".repeat(12))
  expect(screen.getByText(/Применено/).textContent).toContain("b".repeat(12))
  fireEvent.keyDown(screen.getByRole("combobox"), { key: "Enter" })
  expect((await screen.findByRole("option", { name: "Главный" })).getAttribute("aria-disabled")).toBe("true")
  fireEvent.keyDown(screen.getByRole("option", { name: /без профиля/ }), { key: "Enter" })
  await submit("Снять")
  expect(writes[0].body).toEqual({ profile_id: null, confirm_unassign: true })
})

it("permits assignment after agent confirmation", async () => {
  const { writes } = setup("/node", { node: { ...node, profile_id: null } })
  await waitFor(() => expect(screen.getByRole<HTMLButtonElement>("combobox").disabled).toBe(false))
  await select("Профиль маршрутизации", "Европа")
  await submit("Назначить")
  expect(writes[0].body).toEqual({ profile_id: 2 })
})

it("keeps the catalog draft but blocks a write if its selected profile changes while open", async () => {
  const { qc, writes } = setup("/geo")
  await create()
  await screen.findByRole("textbox", { name: "Название" })
  fill("Название", "Черновик")
  await act(async () => {
    qc.setQueryData(["profiles"], [{ ...profile(1, "Главный"), revision: 8 }, profile(2, "Европа")])
  })
  await screen.findByText(/Профиль изменился/)
  expect(screen.getByDisplayValue("Черновик")).toBeTruthy()
  expect(button("Добавить правило").disabled).toBe(true)
  expect(writes).toEqual([])
  await act(async () => { qc.setQueryData(["profiles"], []) })
  await waitFor(() => expect(screen.queryByText("Главный")).toBeNull())
  expect(screen.getByDisplayValue("Черновик")).toBeTruthy()
})

it("keeps the catalog selection on cancel and offers a route to create a missing profile", async () => {
  const { router } = setup("/geo", { profiles: [] })
  await create()
  await screen.findByRole("button", { name: "К профилям" })
  await submit("Отмена")
  expect(screen.getByRole("checkbox", { name: "geoip:ru" }).getAttribute("aria-checked")).toBe("true")
  click("Создать правило")
  await submit("К профилям")
  expect(router.state.location.pathname).toBe("/routing")
})

it("allows retrying a failed draft check without retyping the rule and shows every saved reason", async () => {
  const client = structuredClone(initial)
  client.issues[0] = [
    { client: "itgray", reason: "srs_source", skip: false },
    { client: "itgray", reason: "srs_missing", skip: true },
    { client: "simplexray", reason: "limits", skip: true },
  ]
  let retry = false
  setup("/routing/clients", { client, handle(path) {
    if (path === "client-routing/issues") {
      if (retry) return Response.json([[{ client: "incy", reason: "node_via_active", skip: false }], []])
      retry = true
      return Response.json({ code: "busy" }, { status: 429 })
    }
  } })
  await screen.findByText(/ITG Ray:.*runetfreedom/)
  expect(screen.getByText(/ITG Ray:.*пропущено/)).toBeTruthy()
  fireEvent.click(screen.getAllByRole("button", { name: "Изменить правило" })[0])
  expect(within(screen.getByRole("dialog")).getByText(/SimpleXray:.*32 блока/)).toBeTruthy()
  await select("Направление", "Через ноду")
  await select("Нода", "Амстердам")
  const dialog = within(screen.getByRole("dialog"))
  fireEvent.click(await dialog.findByRole("button", { name: "Повторить" }))
  await dialog.findByText(/Incy:.*активный сервер/)
  expect(dialog.getByDisplayValue("Офис")).toBeTruthy()
  await submit("Сохранить")
  expect(screen.getByText(/Incy:.*активный сервер/)).toBeTruthy()
  expect(screen.queryByText(/SimpleXray:.*32 блока/)).toBeNull()
})

it("preserves the server rule index and disabled state after repair and guards a stale profile save", async () => {
  const p = profile(2, "Европа")
  p.doc.rules.unshift({ name: "Доступ", to: "direct", domain: ["geosite:ru@old"], disabled: true, disabled_reason: "missing_geo" }, { name: "DNS", to: "block", port: "53" })
  p.missing = [["geosite:ru@old"], [], []]
  const { router, writes } = setup("/routing/2", { profiles: [p], handle(path, req) {
    if (path !== "profiles/2" || req.method !== "PUT") return
    p.revision++
    return Response.json({ code: "conflict", field: "revision" }, { status: 409 })
  } })
  await screen.findByText("Доступ")
  fireEvent.click(screen.getAllByRole("button", { name: "Ниже" })[0])
  await act(async () => { await router.navigate("/routing/2?rule=0") })
  await screen.findByRole("dialog")
  expect(button("Сохранить").disabled).toBe(true)
  fill("Домены, IP и подсети", "geosite:ru@ads")
  await submit("Сохранить")
  expect(screen.getByRole("switch", { name: "Включить Доступ" }).getAttribute("aria-checked")).toBe("false")
  click("Сохранить")
  click("Сохранить")
  await screen.findByRole("alert")
  expect(writes[0].body.doc.rules[1]).toMatchObject({ name: "Доступ", disabled: true, domain: ["geosite:ru@ads"] })
  expect(button("Сохранить").disabled).toBe(true)
  expect(writes[0].body.revision).toBe(7)
})

it("rechecks manual GeoIP negation against the correct source without confusing IPv6 for a source", async () => {
  setup("/geo")
  await create()
  await screen.findByRole("textbox", { name: "Название" })
  click("Домены, IP, порты и сеть")
  fill("Домены, IP и подсети", "custom:!gone\n::ffff:192.0.2.1")
  await screen.findByText(/Замените отсутствующие категории: custom:!gone/)
  expect(button("Добавить правило").disabled).toBe(true)
  fill("Домены, IP и подсети", "custom:!ru\n::ffff:192.0.2.1")
  await waitFor(() => expect(button("Добавить правило").disabled).toBe(false))
})

it("refreshes the saved rules after activation, leaving a returned category disabled", async () => {
  const client = structuredClone(initial)
  const options = { ready: false, client }
  const { qc } = setup("/routing/clients", options)
  await screen.findByText(/временно недоступн/)
  expect(button("Правило").disabled).toBe(true)
  await screen.findByText("Реклама")
  options.ready = true
  client.rules[1] = { ...lost, name: "После перехода", ip: ["geoip:ru"] }
  client.missing = [[], []]
  client.revision++
  await act(async () => { await qc.invalidateQueries({ queryKey: ["geo-catalog"] }) })
  const toggle = await screen.findByRole<HTMLButtonElement>("switch", { name: "Включить После перехода" })
  expect(toggle.disabled).toBe(false)
  expect(toggle.getAttribute("aria-checked")).toBe("false")
})

it("submits expanded IPs for checking and keeps the draft with the normalized size error on save", async () => {
  const ip = Array.from({ length: 410 }, (_, i) => `2001:0db8:0000:0000:0000:0000:0000:${i.toString(16).padStart(4, "0")}`)
  const client = structuredClone(initial)
  client.rules[0].domain = Array(25).fill("keyword:" + "a".repeat(450))
  const checks: ClientRule[] = []
  const { writes } = setup("/routing/clients", { client, handle(path, req) {
    if (path === "client-routing/issues" && req.method === "POST") checks.push(JSON.parse(String(req.body)).rules[2])
    if (path === "client-routing" && req.method === "PUT") {
      return Response.json({ field: "rules", message: "the rule set must fit in 16384 bytes" }, { status: 400 })
    }
  } })
  await screen.findByText("Офис")
  click("Правило")
  fill("Название", "IPv6")
  click("Домены, IP, порты и сеть")
  fill("Домены, IP и подсети", ip.join("\n"))
  await submit("Добавить правило")
  expect(checks).toEqual([{ action: "direct", name: "IPv6", ip }])
  click("Сохранить")
  expect((await screen.findByRole("alert")).textContent).toContain("16 КиБ")
  expect(writes[0].body.rules[2].ip).toEqual(ip)
  expect(screen.getByRole("switch", { name: "Включить IPv6" })).toBeTruthy()
})

it("keeps a catalog draft visible when the last free client slot is taken", async () => {
  const { qc } = setup("/geo/clients")
  await create()
  await screen.findByRole("textbox", { name: "Название" })
  fill("Название", "Новый регион")
  await act(async () => {
    qc.setQueryData(["client-routing"], { ...initial, revision: 6, rules: Array(64).fill(lost) })
  })
  await waitFor(() => expect(screen.getByRole("dialog").textContent).toContain("64 правил"))
  expect(screen.getByDisplayValue("Новый регион")).toBeTruthy()
  expect(button("Добавить правило").disabled).toBe(true)
})
