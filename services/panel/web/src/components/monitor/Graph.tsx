import { useId, useMemo, useState, type KeyboardEvent, type PointerEvent, type ReactElement } from "react"
import { moscow, type Point, type Range } from "@/lib/monitor"

export const blue = "#60d9f6"
export const violet = "#b39aff"
const colors = [blue, violet, "#4ce2b0", "#ffbd60"]
const numbers = new Intl.NumberFormat("ru-RU", { maximumFractionDigits: 2 })
export const number = (value: number) => value !== 0 && Math.abs(value) < 0.01 ? value.toPrecision(2).replace(".", ",") : numbers.format(value)

export type GraphPoint = Pick<Point, "at" | "avg">

export type GraphProps = {
  series: { label: string; color?: string; points: GraphPoint[] }[]
  range: Range
  unit: string
}

function plot(series: GraphProps["series"]) {
  const times = [...new Set(series.flatMap(s => s.points.map(p => Date.parse(p.at))))].sort((a, b) => a - b)
  const startTime = times[0]
  const duration = times[times.length - 1] - startTime
  const positions = times.map(t => duration ? (t - startTime) * 100 / duration : 0)
  let peak = 0
  for (const { points } of series) for (const p of points) if (p.avg != null) peak = Math.max(peak, p.avg)
  const step = peak ? 10 ** Math.floor(Math.log10(peak / 4)) : 1
  const scale = peak ? Math.ceil(peak / 4 / step) * 4 * step : 4
  const x = (i: number) => positions[i] * 600 / 100
  const y = (v: number) => 100 - v * 100 / scale
  const lines = series.map((s, k) => {
    const { label, points, color = colors[k % colors.length] } = s
    const byTime = new Map(points.map(p => [Date.parse(p.at), p.avg]))
    const values = times.map(t => byTime.get(t))
    let line = "", area = ""
    let start = 0
    values.forEach((avg, i) => {
      if (avg == null) return
      const xy = `${x(i)},${y(avg)}`
      if (values[i - 1] == null) {
        start = i
        line += `M${xy}l0,0`
        area += `M${xy}`
      } else {
        line += `L${xy}`
        area += `L${xy}`
      }
      if (values[i + 1] == null) area += `V100H${x(start)}Z`
    })
    return { label, color, values, line, area }
  })
  const samples = positions.map((position, index) => ({ position, index, time: times[index] }))
    .filter(({ index }) => lines.some(line => line.values[index] != null))
  function nearest(position: number) {
    let low = 0, high = samples.length - 1
    while (low < high) {
      const mid = Math.floor((low + high) / 2)
      if (position < (samples[mid].position + samples[mid + 1].position) / 2) high = mid
      else low = mid + 1
    }
    return low
  }
  return { startTime, duration, samples, nearest, lines, scale, y }
}

export function Graph({ series, range, unit }: GraphProps): ReactElement {
  const data = useMemo(() => plot(series), [series])
  if (!data.samples.length) return <div className="m-empty">Нет измерений</div>
  return <InteractiveGraph data={data} range={range} unit={unit} />
}

function InteractiveGraph({ data, range, unit }: { data: ReturnType<typeof plot>; range: Range; unit: string }) {
  const id = useId()
  const [focus, pick] = useState<number | null>(null)
  const { startTime, duration, samples, nearest, lines, scale, y } = data
  const last = samples.length - 1
  const current = focus == null ? last : nearest(focus)
  const { position, index, time } = samples[current]
  const date = `${moscow(new Date(time).toISOString(), "long")} МСК`
  const readings = lines.map(({ label, color, values }) => {
    const avg = values[index]
    const text = avg == null ? "Нет данных" : `${number(avg)} ${unit}`
    return { label, color, text: `${label} · ${text}`, top: avg == null ? null : y(avg) }
  })
  function move(e: PointerEvent<SVGSVGElement>) {
    const rect = e.currentTarget.getBoundingClientRect()
    if (rect.width) pick((e.clientX - rect.left) * 100 / rect.width)
  }
  function key(e: KeyboardEvent) {
    switch (e.key) {
      case "Home": pick(samples[0].position); break
      case "End": pick(samples[last].position); break
      case "ArrowLeft": case "ArrowDown": pick(samples[Math.max(0, current - 1)].position); break
      case "ArrowRight": case "ArrowUp": pick(samples[Math.min(last, current + 1)].position); break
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
      onKeyDown={key} onFocus={() => pick(value => value ?? samples[last].position)} onBlur={() => pick(null)}
      tabIndex={0} role="slider" aria-label={lines.map(s => s.label).join(", ")} aria-valuemin={0} aria-valuemax={last}
      aria-valuenow={current} aria-valuetext={[date, ...readings.map(s => s.text)].join("; ")}>
      {lines.map(({ label, color, line, area }, k) => <g key={label}>
        <defs><linearGradient id={id + k} x1="0" x2="0" y1="0" y2="1">
          <stop stopColor={color} stopOpacity=".33" /><stop offset="1" stopColor={color} stopOpacity=".015" />
        </linearGradient></defs>
        <path d={area} fill={`url(#${id + k})`} />
        <path d={line} vectorEffect="non-scaling-stroke" strokeWidth={2} strokeLinejoin="round" strokeLinecap="round" fill="none" stroke={color} />
      </g>)}
    </svg>
    <div className="m-axis" aria-hidden>{[0, 20, 40, 60, 80, 100].map(percent => {
      const at = startTime + duration * percent / 100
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
