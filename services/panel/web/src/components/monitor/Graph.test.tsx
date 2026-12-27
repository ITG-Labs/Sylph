import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { Graph } from "./Graph"

afterEach(cleanup)

const point = (seconds: number, avg: number | null) => ({
  at: new Date(Date.UTC(2026, 11, 22, 21, 0, seconds)).toISOString(), min: null, avg, max: null,
})
const series = [{ label: "CPU", points: [
  point(0, null), point(10, 0), point(20, null), { ...point(40, 40), min: 10, max: 94 }, point(50, null),
] }]

function selection(left: string, time: string, ...tops: string[]) {
  const tooltip = screen.getByRole("tooltip")
  expect(tooltip.textContent).toContain(`${time} МСК`)
  const cross = tooltip.parentElement!
  expect(cross.style.left).toBe(left)
  expect(tooltip.style.transform).toBe(`translateX(${-parseFloat(left)}%)`)
  expect(Array.from(cross.querySelectorAll("span"), dot => dot.style.top)).toEqual(tops)
}

it("anchors monthly ticks to the same fractions when intermediate labels are hidden", () => {
  const points = [1, 31].map(day => ({ at: new Date(Date.UTC(2026, 11, day)).toISOString(), min: 1, avg: 1, max: 1 }))
  const { container } = render(<Graph series={[{ label: "CPU", points }]} range="30d" unit="%" />)
  const ticks = Array.from(container.querySelectorAll<HTMLElement>(".m-axis span"))
  expect(ticks.map(t => [t.textContent, t.style.left])).toEqual([
    ["01.12", "0%"], ["07.12", "20%"], ["13.12", "40%"], ["19.12", "60%"], ["25.12", "80%"], ["31.12", "100%"],
  ])
})

it("scales only the averages and breaks both the line and fill across missing readings", () => {
  const { container } = render(<Graph series={series} range="1h" unit="%" />)
  expect(container.querySelector(".m-grid span")?.textContent).toBe("40")
  const paths = screen.getByRole("slider").querySelectorAll("path")
  expect(paths).toHaveLength(2)
  for (const path of paths) {
    expect(path.getAttribute("d")?.match(/M[^lVLZ]+/g)).toEqual(["M120,100", "M480,0"])
    expect(path.getAttribute("d")).not.toContain("L")
  }
})

it("navigates only measured timestamps including zero and skips empty edges", () => {
  render(<Graph series={series} range="1h" unit="%" />)
  const graph = screen.getByRole("slider", { name: /CPU/ })
  expect(graph.getAttribute("aria-valuemax")).toBe("1")
  expect(graph.getAttribute("aria-valuetext")).toMatch(/00:00:40 МСК; CPU · 40 %$/)
  fireEvent.focus(graph)
  selection("80%", "00:00:40", "0%")
  expect(screen.getByRole("tooltip").textContent).toMatch(/CPU · 40 %$/)
  fireEvent.keyDown(graph, { key: "Home" })
  selection("20%", "00:00:10", "100%")
  expect(graph.getAttribute("aria-valuetext")).toMatch(/CPU · 0 %$/)
  fireEvent.keyDown(graph, { key: "ArrowRight" })
  selection("80%", "00:00:40", "0%")
  expect(graph.getAttribute("aria-valuenow")).toBe("1")
  fireEvent.keyDown(graph, { key: "ArrowLeft" })
  expect(graph.getAttribute("aria-valuenow")).toBe("0")
  selection("20%", "00:00:10", "100%")
  fireEvent.keyDown(graph, { key: "End" })
  selection("80%", "00:00:40", "0%")
  fireEvent.keyDown(graph, { key: "Escape" })
  expect(screen.queryByRole("tooltip")).toBeNull()
})

it("snaps pointer and touch by elapsed time on either side of a gap", () => {
  render(<Graph series={series} range="7d" unit="%" />)
  const graph = screen.getByRole("slider")
  vi.spyOn(graph, "getBoundingClientRect").mockReturnValue(new DOMRect(10, 0, 100, 100))
  fireEvent.pointerMove(graph, { clientX: 59, pointerType: "mouse" })
  selection("20%", "00:00:10", "100%")
  fireEvent.pointerMove(graph, { clientX: 61, pointerType: "mouse" })
  selection("80%", "00:00:40", "0%")
  fireEvent.pointerLeave(graph, { pointerType: "mouse" })
  expect(screen.queryByRole("tooltip")).toBeNull()
  fireEvent.pointerDown(graph, { clientX: 110, pointerType: "touch" })
  selection("80%", "00:00:40", "0%")
  fireEvent.pointerMove(graph, { clientX: 10, pointerType: "touch" })
  fireEvent.pointerLeave(graph, { pointerType: "touch" })
  selection("20%", "00:00:10", "100%")
})

it("selects a timestamp measured by just one series without filling in the other", () => {
  const ram = { label: "RAM", points: [point(20, 20), point(40, 10)] }
  render(<Graph series={[...series, ram]} range="1h" unit="%" />)
  const graph = screen.getByRole("slider")
  fireEvent.focus(graph)
  selection("80%", "00:00:40", "0%", "75%")
  fireEvent.keyDown(graph, { key: "ArrowDown" })
  selection("40%", "00:00:20", "50%")
  expect(graph.getAttribute("aria-valuetext")).toMatch(/CPU · Нет данных; RAM · 20 %$/)
  fireEvent.keyDown(graph, { key: "ArrowUp" })
  selection("80%", "00:00:40", "0%", "75%")
})

it("snaps to a new reading under the stationary pointer when a gap fills", () => {
  const { rerender } = render(<Graph series={series} range="1h" unit="%" />)
  const graph = screen.getByRole("slider")
  vi.spyOn(graph, "getBoundingClientRect").mockReturnValue(new DOMRect(10, 0, 100, 100))
  fireEvent.pointerMove(graph, { clientX: 50, pointerType: "mouse" })
  selection("20%", "00:00:10", "100%")
  const points = series[0].points.map((p, i) => i === 2 ? point(20, 20) : p)
  rerender(<Graph series={[{ label: "CPU", points }]} range="1h" unit="%" />)
  selection("40%", "00:00:20", "50%")
})

it("re-snaps on replacement, supports one sample and clears selection when measurements disappear", () => {
  const { rerender } = render(<Graph series={series} range="1h" unit="%" />)
  fireEvent.focus(screen.getByRole("slider"))
  rerender(<Graph series={[{ label: "CPU", points: [point(0, null), point(10, 5), point(40, null)] }]} range="1h" unit="%" />)
  selection("25%", "00:00:10", "37.5%")
  rerender(<Graph series={[{ label: "CPU", points: [point(20, 0)] }]} range="1h" unit="%" />)
  fireEvent.keyDown(screen.getByRole("slider"), { key: "ArrowRight" })
  selection("0%", "00:00:20", "100%")
  rerender(<Graph series={[{ label: "CPU", points: [point(10, null)] }]} range="1h" unit="%" />)
  expect(screen.queryByRole("slider")).toBeNull()
  expect(screen.queryByRole("tooltip")).toBeNull()
  expect(screen.getByText("Нет измерений")).toBeTruthy()
  rerender(<Graph series={series} range="1h" unit="%" />)
  expect(screen.queryByRole("tooltip")).toBeNull()
  rerender(<Graph series={[]} range="30d" unit="%" />)
  expect(screen.queryByRole("tooltip")).toBeNull()
  expect(screen.getByText("Нет измерений")).toBeTruthy()
})
