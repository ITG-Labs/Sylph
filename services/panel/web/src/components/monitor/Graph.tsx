import { useId, useMemo, useState, type KeyboardEvent, type PointerEvent, type ReactElement } from "react"
import { moscow, type Point, type Range, type Series } from "@/lib/monitor"

export const blue = "#60d9f6"
export const violet = "#b39aff"
const colors = [blue, violet, "#4ce2b0", "#ffbd60"]
const numbers = new Intl.NumberFormat("ru-RU", { maximumFractionDigits: 2 })
export const number = (value: number) => value !== 0 && Math.abs(value) < 0.01 ? value.toPrecision(2).replace(".", ",") : numbers.format(value)

export type GraphProps = {
  series: (Series & { color?: string; bounds?: boolean })[]
  range: Range
  unit: string
}

function measured(p?: Point): p is { at: string; min: number; avg: number; max: number } {
  return p?.avg != null && p.min != null && p.max != null
}

function plot(series: GraphProps["series"]) {
  const times = [...new Set(series.flatMap(s => s.points.map(p => Date.parse(p.at))))].sort((a, b) => a - b)
  let peak = 0
  for (const { points } of series) for (const p of points) if (measured(p)) peak = Math.max(peak, p.max)
  const step = peak ? 10 ** Math.floor(Math.log10(peak / 4)) : 1
  const scale = peak ? Math.ceil(peak / 4 / step) * 4 * step : 4
  const x = (i: number) => 600 * i / Math.max(1, times.length - 1)
  const y = (v: number) => 100 - v * 100 / scale
  const lines = series.map((s, k) => {
    const { label, points, color = colors[k % colors.length], bounds } = s
    const byTime = new Map(points.map(p => [Date.parse(p.at), p]))
    const values = times.map(t => byTime.get(t))
    let line = "", area = "", peaks = ""
    let start = 0
    values.forEach((p, i) => {
      if (!measured(p)) return
      const xy = `${x(i)},${y(p.avg)}`
      if (!measured(values[i - 1])) {
        start = i
        line += `M${xy}l0,0`
        area += `M${xy}`
      } else {
        line += `L${xy}`
        area += `L${xy}`
      }
      if (!measured(values[i + 1])) area += `V100H${x(start)}Z`
      if (p.min !== p.max) peaks += `M${x(i)},${y(p.min)}V${y(p.max)}`
    })
    return { label, color, bounds, values, line, area, peaks }
  })
  return { times, lines, scale, y }
}

export function Graph({ series, range, unit }: GraphProps): ReactElement {
  const id = useId()
  const [focus, pick] = useState<number | null>(null)
  const { times, lines, scale, y } = useMemo(() => plot(series), [series])
  if (!lines.some(line => line.line)) return <div className="m-empty">Нет измерений</div>
  const last = times.length - 1
  const index = Math.min(focus ?? last, last)
  const position = index / Math.max(1, last) * 100
  const stamp = (i: number) => new Date(times[i]).toISOString()
  const date = `${moscow(stamp(index), "long")} МСК`
  const readings = lines.map(({ label, color, values, bounds }) => {
    const p = values[index]
    const text = measured(p)
      ? `${number(p.avg)} ${unit} · ${bounds ? "границы" : "мин/макс"} ${number(p.min)} / ${number(p.max)}`
      : "Нет данных"
    return { label, color, text: `${label} · ${text}`, top: measured(p) ? y(p.avg) : null }
  })
  function move(e: PointerEvent<SVGSVGElement>) {
    const rect = e.currentTarget.getBoundingClientRect()
    if (rect.width) pick(Math.max(0, Math.min(last, Math.round((e.clientX - rect.left) * last / rect.width))))
  }
  function key(e: KeyboardEvent) {
    switch (e.key) {
      case "Home": pick(0); break
      case "End": pick(last); break
      case "ArrowLeft": case "ArrowDown": pick(Math.max(0, index - 1)); break
      case "ArrowRight": case "ArrowUp": pick(Math.min(last, index + 1)); break
      case "Escape": pick(null); break
      default: return
    }
    e.preventDefault()
  }
  return <div className="m-graph">
    {[0, 1, 2, 3, 4].map(i => <div key={i} style={{ top: `${i * 25}%` }} className="m-grid" aria-hidden>
      <span>{number(scale * (4 - i) / 4)}</span>
    </div>)}
    <svg viewBox="0 0 600 100" preserveAspectRatio="none" width="100%" height="100%"
      onPointerMove={move} onPointerDown={move} onPointerLeave={e => { if (e.pointerType !== "touch") pick(null) }}
      onKeyDown={key} onFocus={() => pick(current => current ?? last)} onBlur={() => pick(null)}
      tabIndex={0} role="slider" aria-label={lines.map(s => s.label).join(", ")} aria-valuemin={0} aria-valuemax={last}
      aria-valuenow={index} aria-valuetext={[date, ...readings.map(s => s.text)].join("; ")}>
      {lines.map(({ label, color, line, area, peaks }, k) => <g key={label}>
        <defs><linearGradient id={id + k} x1="0" x2="0" y1="0" y2="1">
          <stop stopColor={color} stopOpacity=".33" /><stop offset="1" stopColor={color} stopOpacity=".015" />
        </linearGradient></defs>
        <path d={area} fill={`url(#${id + k})`} />
        <path d={peaks} stroke={color} opacity=".55" vectorEffect="non-scaling-stroke" />
        <path d={line} vectorEffect="non-scaling-stroke" strokeWidth={2} strokeLinejoin="round" strokeLinecap="round" fill="none" stroke={color} />
      </g>)}
    </svg>
    <div className="m-axis" aria-hidden>{[0, 20, 40, 60, 80, 100].map(percent => {
      const at = times[0] + (times[last] - times[0]) * percent / 100
      return <span key={percent} style={{ left: `${percent}%` }}>{moscow(new Date(at).toISOString(), range.endsWith("d") ? "date" : "time")}</span>
    })}</div>
    {focus != null && <div className="m-cross" style={{ left: `${position}%` }}>
      {readings.map(s => s.top != null && <span key={s.label} style={{ top: `${s.top}%`, background: s.color }} />)}
      <div role="tooltip" style={{ transform: `translateX(-${position}%)` }}>
        <b>{date}</b>
        {readings.map(s => <div key={s.label} style={{ color: s.color }}>{s.text}</div>)}
      </div>
    </div>}
  </div>
}
