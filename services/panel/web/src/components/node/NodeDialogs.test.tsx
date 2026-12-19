import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { InboundFormDialog } from "./NodeDialogs"

afterEach(cleanup)

it("requires a fresh destination and SNI when restoring a disabled local site", () => {
  const inbound = {
    id: 1, node_id: 2, tag: "old", port: 443, protocol: "vless", transport: "tcp",
    security: "reality", flow: "", label: "", created_at: "",
    reality: { dest: "selfsteal", server_names: ["old.example.com"], short_ids: ["aabb"], fingerprint: "chrome", public_key: "key" },
  }
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { enabled: false } } })}>
      <InboundFormDialog open onOpenChange={vi.fn()} nodeId={2} inbound={inbound} onDone={vi.fn()} />
    </QueryClientProvider>,
  )
  const dest = screen.getByPlaceholderText<HTMLInputElement>("www.example.com:443")
  const sni = screen.getByPlaceholderText<HTMLTextAreaElement>("www.example.com")
  const save = screen.getByRole<HTMLButtonElement>("button", { name: "Сохранить" })
  expect(dest.value).toBe("")
  expect(sni.value).toBe("")
  fireEvent.change(dest, { target: { value: "external.example.com:443" } })
  expect(save.disabled).toBe(true)
  fireEvent.change(sni, { target: { value: "external.example.com" } })
  expect(save.disabled).toBe(false)
})
