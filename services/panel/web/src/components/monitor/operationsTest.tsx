import { onlineManager, QueryCache, QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { createMemoryRouter, RouterProvider } from "react-router"
import { afterEach, vi } from "vitest"
import { createQueryErrorReporter } from "@/lib/queryErrors"
import { router as panel } from "@/router"

export const hostId = "7412f8bd-ea11-48f1-b7b4-df42d41bba45"
export const id = "31daace1-4f07-5451-aef5-78134a9c0023"
export const at = "2026-12-22T11:30:45.123456789Z"
export const host = { id: hostId, name: "Омск", status: "active", logs_allowed: true, inventory_at: at, stale: false, inventory_stale: false }
export const list = (items: unknown[], next_cursor = "") => Response.json({ items, next_cursor, observed_at: at, stale: false })
export const button = (name: string) => screen.getByRole("button", { name })
export const fill = (name: string, value: string) => fireEvent.change(screen.getByLabelText(name), { target: { value } })
export const click = (name: string) => fireEvent.click(button(name))

export function setup(path: string, respond: (path: string, init: RequestInit, params: URLSearchParams) => Response | Promise<Response> | undefined) {
  vi.setSystemTime(new Date("2026-12-22T12:00:00Z"))
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} })
  const notify = vi.fn()
  const reporter = createQueryErrorReporter(notify)
  const client = new QueryClient({ queryCache: new QueryCache({ onError: reporter.onError }) })
  const router = createMemoryRouter(panel.routes, { initialEntries: ["/monitor/" + path] })
  const writes: [string, string, unknown][] = []
  vi.stubGlobal("fetch", async (url: string, init: RequestInit) => {
    if (url === "/auth/me") return Response.json({ name: "Иван", monitor_enabled: true })
    const [route, query] = url.replace(/^\/api\/monitor\/v1\/admin\//, "").split("?")
    if (init.method !== "GET") writes.push([init.method!, route, init.body ? JSON.parse(String(init.body)) : undefined])
    const answer = respond(route, init, new URLSearchParams(query))
    if (answer) return answer
    if (route === "overview") return Response.json({ observed_at: at, stale: false })
    if (route === "hosts") return list([host])
    if (route === `hosts/${hostId}`) return Response.json(host)
    return list([])
  })
  render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>)
  return { router, client, writes, notify }
}

afterEach(() => {
  cleanup()
  onlineManager.setOnline(true)
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})
