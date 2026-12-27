import { act, fireEvent, screen, waitFor, within } from "@testing-library/react"
import { expect, it, onTestFinished, vi } from "vitest"
import { at, button, click, fill, id, list, setup } from "./operationsTest"

declare module "vitest" {
  interface Assertion {
    toBeInvalid(): void
  }
}
expect.extend({ toBeInvalid(element: HTMLInputElement) {
  return { pass: !element.validity.valid, message: () => `Expected an invalid ${element.outerHTML}` }
} })

const probe = {
  name: "Сайт", kind: "https", target: "https://example.com", expected: "200",
  interval_sec: 30, timeout_sec: 5, failures: 3, max_ms: 0, enabled: true,
}
const row = { ...probe, id, revision: 3, signal: { status: "up" }, last: { at, duration_ms: 0, status: "up" },
  availability: 0.5, coverage: 0.2, days: Array.from({ length: 30 }, (_, i) =>
    ({ from: new Date(Date.parse(at) - i * 86400000).toISOString(), executed: i ? 2 : 0, successful: i ? 1 : 0 })) }

it("rejects interval 14, non-final HTTP status, credentials and timeout ≥ interval; posts a typed check", async () => {
  const { writes } = setup("checks", (route, init) => route === "checks" && init.method === "POST" ? Response.json(row, { status: 201 }) : undefined)
  fireEvent.click(await screen.findByRole("button", { name: "Добавить проверку" }))
  fill("Название", probe.name)
  fill("URL", probe.target)
  fill("Интервал, с", "14")
  const interval14 = screen.getByLabelText("Интервал, с")
  expect(interval14).toBeInvalid()
  fill("Интервал, с", "30")
  fill("Таймаут, с", "30")
  expect(screen.getByLabelText("Таймаут, с")).toBeInvalid()
  fill("Таймаут, с", "5")
  fill("Код ответа", "199")
  expect(screen.getByLabelText("Код ответа")).toBeInvalid()
  fill("Код ответа", "2e2")
  click("Добавить")
  expect(writes).toEqual([])
  fill("Код ответа", "200")
  fill("URL", "https://user:pass@example.com")
  click("Добавить")
  expect(writes).toEqual([])
  fill("URL", probe.target)
  click("Добавить")
  await waitFor(() => expect(writes).toEqual([["POST", "checks", probe]]))
})

it("creates a disabled check without ever enabling it and edits only its name", async () => {
  const paused = { ...row, enabled: false, last: null, signal: { status: "paused" } }
  let created = false
  const { writes } = setup("checks", (route, init) => {
    if (init.method === "POST") {
      created = true
      return Response.json(paused, { status: 201 })
    }
    if (init.method === "PATCH") return Response.json({ ...paused, name: "API" })
    if (route === "checks") return list(created ? [paused] : [])
  })
  await screen.findByText("Нет проверок")
  click("Добавить проверку")
  fill("Название", probe.name)
  fill("URL", probe.target)
  fireEvent.click(screen.getByRole("switch", { name: "Проверка включена" }))
  click("Добавить")
  await screen.findByText("Пауза")
  click("Изменить проверку Сайт")
  fill("Название", "API")
  click("Сохранить")
  await waitFor(() => expect(writes).toEqual([
    ["POST", "checks", { ...probe, enabled: false }], ["PATCH", `checks/${id}`, { name: "API", revision: 3 }],
  ]))
})

it.each([
  ["tcp", "example.com", "example.com:443"], ["tls", "example.com:65536", "example.com"],
  ["icmp", "127.0.0.1", "8.8.8.8"], ["dns", "8.8.8.8", "example.com"], ["http", "https://example.com", "http://example.com"],
])("validates %s and clears incompatible expectations", async (kind, invalid, valid) => {
  const { writes } = setup("checks", () => undefined)
  fireEvent.click(await screen.findByRole("button", { name: "Добавить проверку" }))
  fill("Название", "DNS")
  HTMLElement.prototype.scrollIntoView = vi.fn()
  onTestFinished(() => { Reflect.deleteProperty(HTMLElement.prototype, "scrollIntoView") })
  const type = screen.getByRole("combobox", { name: "Тип проверки" })
  fireEvent.keyDown(type, { key: "Enter" })
  const menu = within(await screen.findByRole("listbox"))
  expect(menu.getAllByRole("option").map(option => option.textContent)).toEqual(["HTTPS", "HTTP", "TCP", "DNS", "TLS", "ICMP"])
  fireEvent.keyDown(menu.getByRole("option", { name: kind.toUpperCase() }), { key: "Enter" })
  expect(type.textContent).toBe(kind.toUpperCase())
  const field = screen.getByPlaceholderText(kind === "tcp" ? "example.com:443" : kind === "http" ? "http://example.com" : "example.com")
  if (kind === "dns") fill("Ожидаемый IP", "8.8.8.8")
  fireEvent.change(field, { target: { value: invalid } })
  click("Добавить")
  expect(writes).toHaveLength(0)
  fireEvent.change(field, { target: { value: valid } })
  click("Добавить")
  await waitFor(() => expect(writes[0]?.[2]).toMatchObject({ kind, target: valid, expected: kind === "dns" ? "8.8.8.8" : kind === "http" ? "200" : "" }))
})

it("shows zero latency, gaps and coverage; pauses with revision and confirms deletion", async () => {
  let state = row
  const { writes } = setup("checks", (route, init) => {
    if (route === "checks") return list([state])
    if (init.method === "PATCH") {
      state = { ...row, enabled: false, revision: 4, signal: { status: "paused" } }
      return Response.json(state)
    }
    if (init.method === "DELETE") return new Response(null, { status: 204 })
  })
  await screen.findByText(/0 мс/)
  expect(document.querySelectorAll(".m-beats i")).toHaveLength(30)
  expect(screen.getByTitle(/Нет измерений/)).toBeTruthy()
  expect(screen.getByText(/Покрытие 20%/)).toBeTruthy()
  click("Изменить проверку Сайт")
  fireEvent.click(screen.getByRole("switch", { name: "Проверка включена" }))
  click("Сохранить")
  await screen.findByText("Пауза")
  expect(writes).toEqual([["PATCH", `checks/${id}`, { revision: 3, enabled: false }]])
  click("Изменить проверку Сайт")
  click("Удалить")
  expect(writes).toHaveLength(1)
  click("Подтвердить удаление")
  await waitFor(() => expect(writes[1]).toEqual(["DELETE", `checks/${id}`, { revision: 4 }]))
})

const cpu = { id: "cpu", threshold: 90, delay_sec: 60, enabled: true, revision: 1 }
const watch = { id: "core-watch", threshold_sec: 180, enabled: true, revision: 2 }
const openRules = async () => fireEvent.click(await screen.findByRole("button", { name: "Оповещения" }))

it("announces a 502 inside Rules even when the shell is unreachable", async () => {
  setup("checks", () => Response.json({ code: "monitor_unavailable" }, { status: 502 }))
  await openRules()
  const dialog = within(screen.getByRole("dialog"))
  expect((await dialog.findByRole("alert")).textContent).toContain("Мониторинг недоступен")
  expect(dialog.getAllByRole("alert")).toHaveLength(1)
})

it("keeps an untouched rule live when the other rule is edited and a background poll arrives", async () => {
  let latest = watch
  const { client, writes } = setup("checks", (route, init) => {
    if (route === "rules") return init.method === "GET" ? list([cpu, latest]) : Response.json({ ...cpu, threshold: 88, revision: 2 })
  })
  await openRules()
  await screen.findByLabelText("Порог · CPU")
  fill("Порог · CPU", "88")
  latest = { ...watch, threshold_sec: 209, revision: 3 }
  await act(() => client.refetchQueries({ queryKey: ["monitor"] }))
  await screen.findByDisplayValue("209")
  click("Сохранить правила")
  await waitFor(() => expect(writes).toEqual([["PUT", "rules", { ...cpu, threshold: 88 }]]))
})

it("saves only edited rules with distinct watch fields and shows real audit events", async () => {
  const { writes } = setup("checks", (route, init) => {
    if (route === "audit") return list([{ id: "1", at, actor: "Анна", target: "cpu", action: "rule", outcome: "ok" }])
    if (route === "rules") return init.method === "GET" ? list([cpu, watch, { ...cpu, id: "disk" }])
      : Response.json({ ...JSON.parse(String(init.body)), revision: JSON.parse(String(init.body)).revision + 1 })
  })
  await openRules()
  await screen.findByLabelText("Порог · CPU")
  fill("Порог · CPU", "88")
  fill("Длительность · CPU", "0")
  fill("Порог · Core → Monitor", "200")
  fireEvent.click(screen.getByRole("switch", { name: "Core → Monitor" }))
  click("Аудит")
  await screen.findByText(/Анна/)
  click("Сохранить правила")
  await waitFor(() => expect(writes).toEqual([
    ["PUT", "rules", { ...cpu, threshold: 88, delay_sec: 0 }],
    ["PUT", "rules", { ...watch, threshold_sec: 200, enabled: false }],
  ]))
})

it.each(["poll", "409"])("keeps the original revision and draft on %s and requires explicit conflict resolution", async source => {
  let current = cpu
  const { client, writes } = setup("checks", (route, init) => {
    if (route !== "rules") return
    if (init.method === "GET") return list([current, watch])
    return Response.json({ code: "conflict", field: "revision" }, { status: 409 })
  })
  await openRules()
  await screen.findByLabelText("Порог · CPU")
  fill("Порог · CPU", "92")
  current = { ...cpu, revision: 2, threshold: 81 }
  if (source === "poll") await act(() => client.refetchQueries({ queryKey: ["monitor"] }))
  else click("Сохранить правила")
  await screen.findByText(/Правило изменилось/)
  expect(screen.getByDisplayValue("92")).toBeTruthy()
  expect(button("Сохранить правила").matches(":disabled")).toBe(true)
  expect(writes).toEqual(source === "poll" ? [] : [["PUT", "rules", { ...cpu, threshold: 92 }]])
  click("Загрузить актуальное правило · CPU")
  await screen.findByDisplayValue("81")
})
