import { act, fireEvent, screen, waitFor, within } from "@testing-library/react"
import { expect, it, vi } from "vitest"
import { at, click, fill, host, hostId, id, list, setup } from "./operationsTest"

const incident = {
  id, source: "core-link", object: "core", rule: "connectivity", opened_at: at, duration_sec: 65,
  status: "open", problem: { text: "Сбой связи" }, history: [{ at, kind: "opened", level: 2 }], comments: [],
}
const path = `incidents/${id}`

it("filters by overlap and status, preserving public filters on drilldown and back", async () => {
  const reads: URLSearchParams[] = []
  const { router } = setup(`incidents?range=6h&host_id=${hostId}`, (route, _, params) => {
    if (route === "incidents") {
      reads.push(params)
      return list([incident])
    }
    if (route === path) return Response.json(incident)
  })
  fireEvent.mouseDown(await screen.findByRole("tab", { name: "Активные" }), { button: 0 })
  await waitFor(() => expect(reads.at(-1)?.get("status")).toBe("active"))
  expect(reads.at(-1)?.get("from")).toBe("2026-12-15T12:00:00.000Z")
  expect(reads.at(-1)?.get("to")).toBe("2026-12-22T12:00:00.000Z")
  const link = await screen.findByRole("link", { name: /Сбой связи/ })
  expect(link.textContent).toMatch(/14:30.*1 мин/)
  fireEvent.click(link)
  await screen.findByRole("dialog")
  await act(() => router.navigate(-1))
  expect(router.state.location.search).toContain(`range=6h&host_id=${hostId}&status=active`)
  expect(screen.queryByRole("dialog")).toBeNull()
})

it("uses the actual Core timeline, takes ownership, mutes for 3600 seconds and posts a literal comment", async () => {
  let taken = false, muted = false, posted = false
  const metrics: string[] = []
  const until = "2026-12-22T13:00:00Z"
  const { writes } = setup(path, route => {
    if (route === "series") metrics.push(route)
    if (route === path) return Response.json({ ...incident, status: taken ? "working" : "open", owner: taken ? "Иван" : "",
      muted_until: muted ? until : null, comments: posted ? [{ actor: "Иван", body: "<b>Диагностика</b>", at }] : [] })
    if (route === `${path}/take`) taken = true
    else if (route === `${path}/mute`) muted = true
    else if (route === `${path}/comments`) posted = true
    else return
    return new Response(null, { status: 204 })
  })
  const timeline = await screen.findByRole("list", { name: "История инцидента" })
  expect(timeline.textContent).toMatch(/14:30:45.*Открыт/)
  expect(metrics).toEqual([])
  click("Взять в работу")
  await screen.findByText(/В работе · Иван/)
  click("Без звука на час")
  const message = await screen.findByText(/Без звука до/)
  const muteSeconds = (Date.parse(message.querySelector("time")!.dateTime) - Date.now()) / 1000
  expect(muteSeconds).toBe(3600)
  expect(message.textContent).toContain("16:00:00 МСК")
  fill("Комментарий", " <b>Диагностика</b> ")
  click("Добавить")
  await screen.findByText("<b>Диагностика</b>")
  expect(writes).toEqual([["POST", `${path}/take`, undefined], ["POST", `${path}/mute`, undefined],
    ["POST", `${path}/comments`, { body: "<b>Диагностика</b>" }]])
})

const cid = "206474f6-4d24-58ab-b627-e1586ed73ef1"
const closed = { ...incident, source: "host:" + hostId, host_id: hostId, object: "prod.panel.1", container: "prod.panel.1",
  container_id: cid, rule: "restarts", closed_at: "2026-12-22T11:31:50.123456789Z", status: "resolved", reason: "recovered" }
const container = { id: cid, host_id: hostId, container: closed.container, logs_allowed: true, observed_at: at, stale: false,
  fields: { service: "panel", trusted: "true", instance: "a".repeat(64), logs: "eligible" } }

it("links a resolved incident to the matching log window, stable series and Docker UUID", async () => {
  const series: URLSearchParams[] = []
  const { router } = setup(`${path}?range=6h&from=2026-12-01T10:00:00Z`, (route, _, params) => {
    if (route === path) return Response.json(closed)
    if (route === `containers/${cid}`) return Response.json(container)
    if (route === "series") {
      series.push(params)
      return list([{ label: closed.container, points: [{ at, min: 0, avg: 1, max: 3 }] }])
    }
  })
  const dialog = within(await screen.findByRole("dialog"))
  expect((await dialog.findByRole("slider")).getAttribute("aria-valuetext")).toMatch(/МСК; Перезапуски · 1 раз$/)
  expect(Object.fromEntries(series[0])).toEqual({ metric: "container_restarts_total", container: closed.container,
    host_id: hostId, from: "2026-12-22T11:00:45.123Z", to: "2026-12-22T12:00:45.123Z" })
  expect(dialog.queryByText("Взять в работу")).toBeNull()
  expect(dialog.getByRole("link", { name: closed.container }).getAttribute("href")).toContain(`servers/${hostId}/containers/${cid}`)
  fireEvent.click(await dialog.findByRole("link", { name: "Журналы" }))
  await waitFor(() => expect(router.state.location.pathname).toBe("/monitor/logs"))
  expect(Object.fromEntries(new URLSearchParams(router.state.location.search))).toMatchObject({
    range: "6h", host_id: hostId, service: "panel", from: "2026-12-22T11:25:45.123456789Z", to: "2026-12-22T11:36:50.123456789Z",
  })
})

it("selects only the affected disk and marks missing history", async () => {
  setup(path, (route, _, params) => {
    if (route === path) return Response.json({ ...incident, object: "sda", rule: "disk", host_id: hostId, history: [] })
    if (route === "series" && params.get("metric") === "disk_used_percent") return list(["sda", "sdb"].map((label, avg) =>
      ({ label, points: [{ at, min: 0, avg, max: 3 }] })))
  })
  const graph = await screen.findByRole("slider")
  expect(graph.getAttribute("aria-valuetext")).toMatch(/sda.*0 %/)
  expect(graph.getAttribute("aria-valuetext")).not.toContain("sdb")
  expect(screen.getByText("Нет истории событий")).toBeTruthy()
})

it("keeps the recovery in the last 14 days of a long incident and does not invent an application", async () => {
  setup(path, route => {
    if (route === path) return Response.json({ ...incident, status: "resolved", host_id: hostId, rule: "silence",
      opened_at: "2026-11-02T11:30:45Z", closed_at: at })
  })
  const link = await screen.findByRole("link", { name: "Журналы" })
  const params = new URL(link.getAttribute("href")!, location.origin).searchParams
  expect(params.get("to")).toBe("2026-12-22T11:35:45.123456789Z")
  expect(params.get("from")).toBe("2026-12-08T11:35:45.123456789Z")
  expect(params.has("service")).toBe(false)
})

it("does not grant logs from mismatched inventory on a container incident", async () => {
  setup(path, route => {
    if (route === path) return Response.json(closed)
    if (route === `containers/${cid}`) return Response.json({ ...container, container: "other", fields: { ...container.fields, name: "Другой" } })
  })
  await screen.findByText("Нет измерений")
  expect(screen.queryByRole("link", { name: "Журналы" })).toBeNull()
})

it("withholds the incident log link after visibility resumes until the host grant is checked", async () => {
  const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible")
  let hold = false
  let release: ((response: Response) => void) | undefined
  const { client } = setup(path, route => {
    if (route === path) return Response.json(closed)
    if (route === `containers/${cid}`) return Response.json(container)
    if (hold && route === `hosts/${hostId}`) return new Promise(resolve => { release = resolve })
  })
  const logs = () => screen.queryByRole("link", { name: "Журналы" })
  await screen.findByRole("link", { name: "Журналы" })
  visibility.mockReturnValue("hidden")
  fireEvent(document, new Event("visibilitychange"))
  hold = true
  vi.setSystemTime(new Date("2026-12-22T12:01:00Z"))
  visibility.mockReturnValue("visible")
  fireEvent(document, new Event("visibilitychange"))
  await waitFor(() => {
    expect(release).toBeDefined()
    expect(client.isFetching()).toBe(1)
  })
  expect(logs()).toBeNull()
  await act(async () => release!(Response.json({ ...host, name: "Сервер без доступа", logs_allowed: false })))
  await screen.findByRole("link", { name: "Сервер без доступа" })
  expect(logs()).toBeNull()
})
