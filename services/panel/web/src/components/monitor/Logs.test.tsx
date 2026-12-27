import { onlineManager } from "@tanstack/react-query"
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react"
import { expect, it, vi } from "vitest"
import { at, button, click, fill, host, hostId, id, list, setup } from "./operationsTest"

const from = "2026-12-22T11:00:00.000000001Z"
const to = "2026-12-22T11:59:59.999999999Z"
const path = `logs?host_id=${hostId}&service=panel&level=WARN&from=${from}&to=${to}`
const message = "<img src=x onerror=alert(1)>"
const entry = { id: "a", at, message, service: "panel", level: "WARN", fields: { name: "<script>unsafe</script>" } }
const cursor = "1798000245123456789:opaque+=="
const data = (body: BodyInit, truncated = "false") => new Response(body, {
  headers: { "Content-Type": "application/x-ndjson", "X-Sylph-Truncated": truncated, "Content-Disposition": 'attachment; filename="logs.jsonl"' },
})
const download = () => button("Скачать журнал")
function capture() {
  const create = vi.fn(() => "blob:local")
  const revoke = vi.fn()
  vi.stubGlobal("URL", class extends URL { static createObjectURL = create; static revokeObjectURL = revoke })
  const save = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {})
  return { create, revoke, save }
}

it("renders and copies literal JSON from a historical host grant even without live inventory", async () => {
  const copy = vi.fn()
  vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText: copy } })
  setup(path, route => {
    if (route === "hosts") return list([{ ...host, status: "revoked", stale: true, inventory_stale: true }])
    if (route === "logs") return list([entry])
  })
  fireEvent.click(await screen.findByText(message))
  const dialog = within(screen.getByRole("dialog"))
  expect(dialog.getByText(/<script>unsafe/).tagName).toBe("PRE")
  expect(document.querySelector("img[src=x],.m-dialog script")).toBeNull()
  click("Скопировать")
  expect(JSON.parse(copy.mock.calls[0][0])).toEqual(entry)
})

it("preserves private filters, nanoseconds and opaque page on pause, resume and authorized bounded export", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] })
  const { save, revoke } = capture()
  const reads: URLSearchParams[] = []
  let exported: URLSearchParams | undefined
  let options: RequestInit | undefined
  const { router, client } = setup(path, (route, init, params) => {
    if (route === "logs/export") {
      exported = params
      options = init
      return data(JSON.stringify(entry) + "\n", "true")
    }
    if (route === "logs") {
      reads.push(params)
      return params.has("cursor") ? list([{ ...entry, message: "Страница 2" }]) : list([entry], cursor)
    }
  })
  await screen.findByText(message)
  fill("Поиск по журналу", "private+&")
  fill("Request ID", id)
  click("Найти")
  await waitFor(() => expect(reads.at(-1)?.get("request_id")).toBe(id))
  await screen.findByText(message)
  click("Более ранние")
  await screen.findByText("Страница 2")
  click("Пауза")
  const count = reads.length
  const pausedCursor = reads.at(-1)!.get("cursor")
  const visibleFilters = Object.fromEntries(reads.at(-1)!)
  expect(visibleFilters).toEqual({ host_id: hostId, from, to, level: "WARN", service: "panel", text: "private+&", request_id: id, cursor })
  await act(() => vi.advanceTimersByTimeAsync(20010))
  expect(reads).toHaveLength(count)
  fireEvent.click(download())
  await waitFor(() => expect(save).toHaveBeenCalledOnce())
  expect(revoke).toHaveBeenCalledWith("blob:local")
  const exportFilters = Object.fromEntries(exported!)
  expect(exportFilters).toEqual(visibleFilters)
  expect(options).toMatchObject({ method: "GET", credentials: "same-origin", cache: "no-store", redirect: "error" })
  expect(new Headers(options?.headers).get("X-Sylph-Panel")).toBe("1")
  expect(await screen.findByText(/Экспорт ограничен/)).toBeTruthy()
  click("Продолжить")
  await waitFor(() => expect(reads).toHaveLength(count + 1))
  const resumeCursor = reads.at(-1)!.get("cursor")
  expect(resumeCursor).toBe(pausedCursor)
  expect(Object.fromEntries(reads.at(-1)!)).toEqual(visibleFilters)
  expect(JSON.stringify([router.state.location, client.getQueryCache().getAll().map(q => q.queryKey)])).not.toMatch(/private|request_id|opaque/)
  fill("Поиск по журналу", "новый")
  click("Найти")
  await waitFor(() => expect(reads.at(-1)?.get("text")).toBe("новый"))
  expect(reads.at(-1)?.has("cursor")).toBe(false)
})

it("keeps export disabled until reconnect authorization and clears paused rows on withdrawal", async () => {
  let pending: ((res: Response) => void) | undefined
  let delayed = false
  let reads = 0
  setup(path, route => {
    if (route === "hosts" && delayed) return new Promise(resolve => { pending = resolve })
    if (route === "logs") {
      reads++
      return list([entry])
    }
  })
  await screen.findByText(message)
  click("Пауза")
  expect(download().matches(":disabled")).toBe(false)
  act(() => onlineManager.setOnline(false))
  expect(download().matches(":disabled")).toBe(true)
  delayed = true
  act(() => onlineManager.setOnline(true))
  await waitFor(() => expect(pending).toBeDefined())
  expect(download().matches(":disabled")).toBe(true)
  pending!(list([{ ...host, logs_allowed: false }]))
  await screen.findByText(/Доступ к журналам отключён/)
  expect(screen.queryByText(message)).toBeNull()
  expect(download().matches(":disabled")).toBe(true)
  expect(reads).toBe(1)
})

it.each([false, true])("withholds paused rows until fresh authorization after a short hide (allowed=%s)", async allowed => {
  const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible")
  const pages: string[] = []
  let hold = false
  let release: ((response: Response) => void) | undefined
  setup(path, (route, _, params) => {
    if (hold && route === "hosts") return new Promise(resolve => { release = resolve })
    if (route === "logs") {
      pages.push(params.toString())
      return params.has("cursor") ? list([{ ...entry, message: "Страница на паузе" }]) : list([entry], cursor)
    }
  })
  await screen.findByText(message)
  click("Более ранние")
  await screen.findByText("Страница на паузе")
  click("Пауза")
  fireEvent.click(screen.getByText("Страница на паузе"))
  expect(button("Скопировать")).toBeTruthy()
  hold = true
  visibility.mockReturnValue("hidden")
  fireEvent(document, new Event("visibilitychange"))
  expect(screen.queryByRole("dialog")).toBeNull()
  expect(release).toBeUndefined()
  visibility.mockReturnValue("visible")
  fireEvent(document, new Event("visibilitychange"))
  expect(download().matches(":disabled")).toBe(true)
  await waitFor(() => expect(release).toBeDefined())
  expect(screen.queryByText("Страница на паузе")).toBeNull()
  expect(screen.queryByRole("button", { name: "Скопировать" })).toBeNull()
  expect(download().matches(":disabled")).toBe(true)
  expect(pages).toHaveLength(2)
  await act(async () => release!(list([{ ...host, logs_allowed: allowed }])))
  if (!allowed) {
    await screen.findByText("Доступ к журналам отключён")
    expect(screen.queryByText("Страница на паузе")).toBeNull()
    expect(download().matches(":disabled")).toBe(true)
    expect(pages).toHaveLength(2)
    return
  }
  await screen.findByText("Страница на паузе")
  expect(download().matches(":disabled")).toBe(false)
  expect(pages).toHaveLength(2)
  click("Продолжить")
  await waitFor(() => expect(pages).toHaveLength(3))
  expect(new URLSearchParams(pages[1]).get("cursor")).toBe(cursor)
  expect(pages[2]).toBe(pages[1])
})

it("reports an empty result and rejects invalid search and overlong windows", async () => {
  const reads: string[] = []
  const { router } = setup(path, (route, _, params) => {
    if (route === "logs") {
      reads.push(params.toString())
      return list([])
    }
  })
  await screen.findByText("По заданным фильтрам записей нет")
  expect(download().matches(":disabled")).toBe(true)
  fill("Поиск по журналу", "я".repeat(129))
  click("Найти")
  fill("Поиск по журналу", "")
  fill("Request ID", "secret")
  click("Найти")
  await act(() => router.navigate("/monitor/" + path.replace(from, "2026-12-08T11:59:59.999999998Z")))
  await screen.findByText(/14 дней/)
  expect(reads).toHaveLength(1)
})

it("revalidates paused export without a log read and aborts in-flight download on withdrawal", async () => {
  const { create } = capture()
  let access = true
  let reads = 0
  let signal: AbortSignal | undefined
  let finish!: (response: Response) => void
  const { client } = setup(path, (route, init) => {
    if (route === "hosts") return list([{ ...host, logs_allowed: access }])
    if (route === "logs") {
      reads++
      return list([entry])
    }
    if (route === "logs/export") {
      signal = init.signal!
      return new Promise(resolve => { finish = resolve })
    }
  })
  await screen.findByText(message)
  click("Пауза")
  act(() => onlineManager.setOnline(false))
  act(() => onlineManager.setOnline(true))
  await waitFor(() => expect(download().matches(":disabled")).toBe(false))
  fireEvent.click(download())
  await waitFor(() => expect(signal).toBeDefined())
  access = false
  await act(() => client.refetchQueries({ queryKey: ["monitor"], type: "active" }))
  await screen.findByText(/Доступ к журналам отключён/)
  expect(signal!.aborted).toBe(true)
  await act(async () => finish(data(JSON.stringify(entry))))
  expect(create).not.toHaveBeenCalled()
  expect(reads).toBe(1)
})

it("exports the visible rolling time bounds after pausing and prevents saving echoed errors", async () => {
  const { create } = capture()
  let visible: string | undefined
  let exported: string | undefined
  const { router } = setup(`logs?host_id=${hostId}&log_period=1h`, (route, _, params) => {
    if (route === "logs") {
      visible = params.toString()
      return list([entry])
    }
    if (route === "logs/export") {
      exported = params.toString()
      return new Response("private search", { status: 502 })
    }
  })
  await screen.findByText(message)
  click("Пауза")
  vi.setSystemTime(new Date("2026-12-22T12:15:00Z"))
  fireEvent.click(download())
  await screen.findByText(/Некорректный ответ мониторинга/)
  expect(exported).toBe(visible)
  expect(new URLSearchParams(visible).get("from")).toBe("2026-12-22T11:00:00.000Z")
  expect(create).not.toHaveBeenCalled()
  expect(document.body.textContent).not.toContain("private search")
  expect(router.state.location.pathname).toBe("/monitor/logs")
})

it("rejects oversized JSONL and redacts failed requests without caching search keys", async () => {
  const { create } = capture()
  const errors = vi.spyOn(console, "error").mockImplementation(() => {})
  const { notify, client, router } = setup(path, (route, _, params) => {
    if (route === "logs/export") return data(new Uint8Array(10 * 1024 * 1024 + 1))
    if (route === "logs") return params.has("text") ? Response.json({ code: "private", message: "private", field: "private" }, { status: 503 }) : list([entry])
  })
  await screen.findByText(message)
  fireEvent.click(download())
  await screen.findByText(/10 МиБ/)
  expect(create).not.toHaveBeenCalled()
  fill("Поиск по журналу", "private")
  click("Найти")
  await screen.findByText(/Хранилище мониторинга недоступно/)
  expect(JSON.stringify([router.state.location, notify.mock.calls, errors.mock.calls, client.getQueryCache().getAll().map(q => [q.queryHash, q.state.error])])).not.toContain("private")
})
