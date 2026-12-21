import { useMemo, useRef, type ReactNode } from "react"
import { Link } from "react-router"
import { Check, Ellipsis, Globe2, Info, LoaderCircle, Network, Pencil, RefreshCw, Trash2, TriangleAlert } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { fmtBytes, fmtDateTime, plural } from "@/lib/format"
import {
  defaultGeoURL, geoAvailable, geoBusy, geoKinds, rulePath, ruleTitle, sourceTitle, type GeoCatalog, type GeoSource,
} from "@/lib/geo"
import { useGeoCategories, useGeoJobs } from "@/lib/queries"
import { cn } from "@/lib/utils"
import type { SourceAction } from "./GeoSourceDialog"

function Warning({ children }: { children: ReactNode }) {
  return (
    <div role="alert" className="tint-rim flex gap-2.5 rounded-xl border border-warning/25 bg-warning/[0.07] p-3 text-sm">
      <TriangleAlert className="mt-0.5 size-4 shrink-0 text-warning" />
      <div className="min-w-0 break-words">{children}</div>
    </div>
  )
}

function CatalogNotices({ catalog }: { catalog: GeoCatalog }) {
  const { ready, incompatible_nodes, problems, srs, sources } = catalog
  const external = sources.some((s) => s.scope === "client" && (s.verified_url || s.url) !== defaultGeoURL(s.name))
  return (
    <>
      {!ready && (
        <Warning>
          Каталог ещё не активирован. Можно обновлять базы и исправлять ссылки.
          {incompatible_nodes.length > 0 && (
            <p>Обновите агенты на нодах: {incompatible_nodes.map((node) => (
              <Link key={node.node_id} className="mr-2 underline" to={`/nodes/${node.node_id}`}>{node.name}</Link>
            ))}</p>
          )}
        </Warning>
      )}
      {problems.length > 0 && (
        <Warning>
          Из-за отсутствующих категорий отключено правил: {problems.length}. Отключение блокировки может разрешить ранее запрещённый трафик.
          <ul className="mt-1 grid gap-1">
            {problems.map((rule) => (
              <li key={rulePath(rule)}>
                <Link to={rulePath(rule)} className="underline">{ruleTitle(rule)}</Link>
                {" — "}{rule.missing.length ? rule.missing.join(", ") : "категории доступны, включите правило вручную"}
              </li>
            ))}
          </ul>
        </Warning>
      )}
      {external && <Warning>ITG Ray использует runetfreedom. Категории могут отличаться.</Warning>}
      {srs && (srs.status === "unavailable" ? (
        <Warning>Список .srs недоступен. ITG Ray получит правила без проверки категорий.</Warning>
      ) : (
        <div className={cn("text-xs text-muted-foreground", srs.status === "stale" && "text-warning")}>
          ITG Ray · {srs.status === "stale" ? "Не удалось обновить .srs, используется список от " : "Список .srs от "}
          <time dateTime={srs.fetched_at ?? undefined}>{fmtDateTime(srs.fetched_at)}</time>
        </div>
      ))}
    </>
  )
}

function SourceStatus({ source: s, busy }: { source: GeoSource; busy: boolean }) {
  if (busy) return <LoaderCircle role="status" aria-label="Идёт проверка" className="size-4 animate-spin text-primary" />
  if (s.last_error || s.job?.state === "failed") return <Badge variant="warning">Ошибка</Badge>
  if (!geoAvailable(s)) return <Badge variant="outline">Ожидание</Badge>
  if (s.scope === "client") return <Badge variant="success">Активна</Badge>
  if (!s.nodes.length) return <Badge variant="outline">Без нод</Badge>
  const applied = s.nodes.filter((n) => n.state === "applied").length
  const done = applied === s.nodes.length
  return (
    <Badge variant={done ? "success" : "warning"}>
      {done && <Check />}
      {done && applied === 1 ? "1 нода" : `${applied} из ${s.nodes.length} нод`}
    </Badge>
  )
}

type OpenDialog = (action: SourceAction, trigger: HTMLButtonElement | null) => void

function cardCaption(source: GeoSource, duplicate: boolean) {
  const base = source.label.trim().replace(/\s+/g, " ")
  const label = duplicate && base !== source.name ? `${base} (${source.name})` : base
  return { label, title: sourceTitle({ kind: source.kind, label }) }
}

function SourceCard({ source: s, duplicate, selected, busy, frozen, choose, open }: {
  source: GeoSource
  duplicate: boolean
  selected: boolean
  busy: boolean
  frozen: boolean
  choose: () => void
  open: OpenDialog
}) {
  const trigger = useRef<HTMLButtonElement>(null)
  const openingDialog = useRef(false)
  const categories = useGeoCategories(s.id, s.revision)
  const count = categories.data?.revision === s.revision ? categories.data.categories.length : undefined
  const Icon = s.kind === "ip" ? Network : Globe2
  const { label, title } = cardCaption(s, duplicate)
  const show = (kind: Exclude<SourceAction["kind"], "add">) => {
    openingDialog.current = true
    open({ kind, source: s }, trigger.current)
  }
  return (
    <div className={cn("glass-thin relative min-w-0 rounded-2xl transition-colors", selected ? "bg-primary/10 ring-1 ring-primary/60" : "hover:bg-white/8")}>
      <button type="button" aria-pressed={selected} aria-label={title} onClick={choose}
        className="flex w-full min-w-0 flex-col gap-3 rounded-2xl p-3 text-left outline-none focus-visible:ring-2 focus-visible:ring-ring sm:p-4">
        <span className="flex w-full min-w-0 items-center gap-3 pr-7">
          <span className={cn("tint-rim hidden size-10 shrink-0 place-items-center rounded-xl sm:grid",
            s.kind === "ip" ? "bg-info/12 text-info" : "bg-primary/15 text-primary")}>
            <Icon className="size-5" />
          </span>
          <span className="min-w-0 flex-1">
            <span className="block font-semibold tracking-tight">{geoKinds[s.kind]}</span>
            <span className={cn("block text-xs text-muted-foreground sm:text-sm", duplicate ? "[overflow-wrap:anywhere]" : "truncate")} title={label}>{label}</span>
          </span>
          <span className="hidden sm:flex"><SourceStatus source={s} busy={busy} /></span>
        </span>
        <span className="flex w-full flex-wrap gap-x-1.5 gap-y-1 text-xs text-muted-foreground max-sm:flex-col sm:items-center">
          <span>{count === undefined ? categories.isError ? "Ошибка загрузки" : "Загрузка…" : `${count.toLocaleString("ru-RU")} ${plural(count, "категория", "категории", "категорий")}`}</span>
          <span className="hidden sm:inline">·</span>
          <span>{s.active_id === null ? "Нет версии" : fmtBytes(s.size)}</span>
          <span className="ml-auto hidden xl:inline">{fmtDateTime(s.checked_at)}</span>
          {(busy || s.last_error || !geoAvailable(s) || s.nodes.some((n) => n.state !== "applied")) && (
            <span className="sm:hidden"><SourceStatus source={s} busy={busy} /></span>
          )}
        </span>
      </button>
      <div className="absolute top-2 right-1 sm:top-5 sm:right-2">
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button ref={trigger} type="button" variant="ghost" size="icon-sm" aria-label={`Действия ${title}`}>
              <Ellipsis className="size-5" />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" collisionPadding={10} onCloseAutoFocus={(e) => {
            if (openingDialog.current) e.preventDefault()
            openingDialog.current = false
          }}>
            <DropdownMenuItem disabled={busy} onSelect={() => show("refresh")}><RefreshCw />Обновить</DropdownMenuItem>
            <DropdownMenuItem onSelect={() => show("info")}><Info />Сведения</DropdownMenuItem>
            <DropdownMenuItem disabled={busy} onSelect={() => show("edit")}><Pencil />Изменить</DropdownMenuItem>
            {s.scope === "server" && !s.protected && (
              <>
                <DropdownMenuSeparator />
                <DropdownMenuItem variant="destructive" disabled={busy || frozen} onSelect={() => show("delete")}>
                  <Trash2 className="text-destructive" />Удалить
                </DropdownMenuItem>
              </>
            )}
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
    </div>
  )
}

export function GeoSourcesSection({ catalog, selected, choose, open }: {
  catalog: GeoCatalog
  selected?: number
  choose: (id: number) => void
  open: OpenDialog
}) {
  const jobs = useGeoJobs()
  const duplicates = useMemo(() => {
    const byTitle = new Map<string, GeoSource>()
    const repeated = new Set<GeoSource>()
    for (const source of catalog.sources) {
      const { title } = cardCaption(source, false)
      const first = byTitle.get(title)
      if (first) {
        repeated.add(first)
        repeated.add(source)
      } else {
        byTitle.set(title, source)
      }
    }
    for (const source of repeated) {
      const collision = byTitle.get(cardCaption(source, true).title)
      if (collision) repeated.add(collision)
    }
    return repeated
  }, [catalog.sources])
  return (
    <>
      <CatalogNotices catalog={catalog} />
      <div className="grid grid-cols-2 gap-2 sm:gap-4">
        {catalog.sources.map((s) => (
          <SourceCard key={s.id} source={s} duplicate={duplicates.has(s)} selected={selected === s.id} choose={() => choose(s.id)} open={open}
            frozen={!catalog.ready || !s.ready} busy={geoBusy(s) || jobs.some((j) => j.id === s.id)} />
        ))}
      </div>
    </>
  )
}
