import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { Graph } from "./Graph"

afterEach(cleanup)

const series = [{
  label: "CPU",
  points: [
    { at: "2026-12-22T21:00:00Z", min: 0, avg: 0, max: 0 },
    { at: "2026-12-22T21:00:10Z", min: null, avg: null, max: null },
    { at: "2026-12-22T21:00:20Z", min: 10, avg: 52, max: 94 },
  ],
}]

it("breaks the SVG line at a gap, distinguishes zero and exposes the original peak by keyboard", () => {
  render(<Graph series={series} range="1h" unit="%" />)
  const graph = screen.getByRole("slider", { name: /CPU/ })
  expect(graph.querySelector('path[stroke-width="2"]')?.getAttribute("d")?.match(/M/g)).toHaveLength(2)
  fireEvent.focus(graph)
  fireEvent.keyDown(graph, { key: "Home" })
  expect(screen.getByRole("tooltip").textContent).toContain("00:00:00 МСК")
  expect(graph.getAttribute("aria-valuetext")).toContain("0 %")
  fireEvent.keyDown(graph, { key: "ArrowRight" })
  expect(screen.getByRole("tooltip").textContent).toContain("Нет данных")
  expect(graph.getAttribute("aria-valuetext")).not.toContain("0 %")
  fireEvent.keyDown(graph, { key: "End" })
  expect(screen.getByRole("tooltip").textContent).toMatch(/52 %.*10.*94/)
  fireEvent.keyDown(graph, { key: "Escape" })
  expect(screen.queryByRole("tooltip")).toBeNull()
})

it("tracks mouse and touch positions and clears a selection on a shorter replacement", () => {
  const { rerender } = render(<Graph series={series} range="7d" unit="%" />)
  const graph = screen.getByRole("slider")
  vi.spyOn(graph, "getBoundingClientRect").mockReturnValue(new DOMRect(10, 0, 100, 100))
  fireEvent.pointerMove(graph, { clientX: 60, pointerType: "mouse" })
  expect(screen.getByRole("tooltip").textContent).toContain("Нет данных")
  fireEvent.pointerDown(graph, { clientX: 110, pointerType: "touch" })
  fireEvent.pointerLeave(graph, { pointerType: "touch" })
  expect(screen.getByRole("tooltip").textContent).toContain("94")
  rerender(<Graph series={[]} range="30d" unit="%" />)
  expect(screen.queryByRole("tooltip")).toBeNull()
  expect(screen.getByText("Нет измерений")).toBeTruthy()
})
