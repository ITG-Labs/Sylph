import { useEffect, useMemo, useRef, useState } from "react"
import { Check, ListFilter, Minus, Search, X } from "lucide-react"
import { LoadError, LoadingBlock } from "@/components/common/QueryState"
import { Empty } from "@/components/common/Section"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { filterCategories, geoAvailable, geoSourceCaptions, listCategories, type GeoScope, type GeoSource } from "@/lib/geo"
import { useGeoCatalog, useGeoCategories } from "@/lib/queries"
import { cn } from "@/lib/utils"
import { Field } from "./parts"

interface Selection {
  value: string[]
  onChange: (refs: string[]) => void
}

export function CategoryPicker({ scope, initialSource, ...selection }: Selection & { scope: GeoScope; initialSource?: string }) {
  const catalog = useGeoCatalog(scope)
  const [name, choose] = useState(initialSource)
  const allSources = catalog.data?.sources
  const caption = useMemo(() => geoSourceCaptions(allSources ?? [], { showCustomKeys: true }), [allSources])
  if (catalog.isPending) return <LoadingBlock rows={2} />
  if (!catalog.data) return <LoadError error={catalog.error} onRetry={() => void catalog.refetch()} />
  const sources = catalog.data.sources.filter(geoAvailable)
  const source = sources.find((s) => s.name === name) ?? sources[0]
  if (!catalog.data.ready || !source) return <Empty>Нет проверенных геобаз</Empty>
  return (
    <div className="grid min-w-0 grid-cols-1 gap-3">
      <Field label="Геобаза">
        <Select value={source.name} onValueChange={choose}>
          <SelectTrigger aria-label="Геобаза"><SelectValue /></SelectTrigger>
          <SelectContent collisionPadding={12} className="max-w-[calc(100vw-1.5rem)]">
            {sources.map((s) => (
              <SelectItem key={s.id} value={s.name} className="break-all">
                {caption(s).title}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </Field>
      <CategoryList key={source.id} source={source} compact {...selection} />
    </div>
  )
}

function Mark({ checked }: { checked: boolean | "mixed" }) {
  return (
    <span aria-hidden className={cn(
      "grid size-4 shrink-0 place-items-center rounded-[0.32rem] transition-colors",
      checked ? "bg-primary text-primary-foreground shadow-[inset_0_1px_0_oklch(1_0_0/35%)]" : "field border border-white/25 group-hover:border-primary",
    )}>
      {checked === "mixed" ? <Minus className="size-3" /> : checked && <Check className="size-3" strokeWidth={3} />}
    </span>
  )
}

export function CategoryList({ source, value, onChange, compact = false, disabled = false }: Selection & {
  source: GeoSource
  compact?: boolean
  disabled?: boolean
}) {
  const [search, setSearch] = useState("")
  const [only, setOnly] = useState(false)
  const scroll = useRef<HTMLDivElement>(null)
  const { id, revision, kind, name } = source
  const query = useGeoCategories(id, revision)
  const categories = query.data?.revision === revision ? query.data.categories : undefined
  const list = useMemo(() => listCategories({ kind, name }, categories ?? []), [categories, kind, name])
  const filtered = useMemo(() => filterCategories(list, search), [list, search])
  const selected = new Set(value)
  const matches = only ? filtered.filter((c) => selected.has(c.ref)) : filtered
  const count = matches.filter((c) => selected.has(c.ref)).length
  const all = count > 0 && count === matches.length
  const checked = all || (count ? "mixed" : false)
  const locked = disabled || !geoAvailable(source)
  const toggle = (items: typeof matches, add: boolean) => {
    const next = new Set(value)
    for (const item of items) {
      if (add) next.add(item.ref)
      else next.delete(item.ref)
    }
    onChange([...next])
  }
  useEffect(() => {
    if (!value.length) setOnly(false)
  }, [value.length])
  useEffect(() => {
    if (scroll.current) scroll.current.scrollTop = 0
  }, [search, only])

  if (!categories) {
    return (
      <div className={compact ? undefined : "px-4 pb-5 sm:px-5"}>
        {query.isError ? <LoadError error={query.error} onRetry={() => void query.refetch()} /> : <LoadingBlock />}
      </div>
    )
  }
  return (
    <div className="min-w-0">
      <div className={cn("flex flex-wrap items-center gap-3", !compact && "px-4 pb-2 sm:px-5 sm:pb-3")}>
        {!compact && (
          <h2 className="flex items-center gap-2 font-semibold">
            Категории <Badge variant="secondary">{matches.length.toLocaleString("ru-RU")}</Badge>
          </h2>
        )}
        <div className={cn("flex min-w-0 flex-1 items-center gap-2", !compact && "basis-full sm:ml-auto sm:max-w-sm sm:basis-1/2")}>
          <div className="relative min-w-0 flex-1">
            <Search className="pointer-events-none absolute top-2.5 left-3 size-4 text-muted-foreground" />
            <Input
              aria-label="Поиск категорий"
              placeholder={kind === "ip" ? "Страна или код" : "Поиск категорий"}
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              onKeyDown={(e) => { if (e.key === "Enter") e.preventDefault() }}
              className="px-9"
            />
            {search && (
              <Button type="button" size="icon-sm" variant="ghost" aria-label="Очистить поиск" onClick={() => setSearch("")} className="absolute top-0.5 right-0.5">
                <X />
              </Button>
            )}
          </div>
          {(value.length > 0 || only) && (
            <Button type="button" size="icon-sm" title="Только выбранные" aria-label="Только выбранные" aria-pressed={only}
              variant={only ? "default" : "secondary"} onClick={() => setOnly(!only)}>
              <ListFilter />
            </Button>
          )}
        </div>
      </div>
      <div className={cn(compact && "well mt-2 overflow-hidden rounded-xl")}>
        <div className={cn("flex items-center justify-between border-b border-hairline text-xs text-muted-foreground", compact ? "px-3" : "px-4 sm:px-5")}>
          <button type="button" aria-label="Выбрать все" role="checkbox" aria-checked={checked}
            disabled={locked || !matches.length} onClick={() => toggle(matches, !all)}
            className="group flex h-10 items-center gap-3 hover:text-foreground disabled:opacity-50">
            <Mark checked={checked} />
            {all ? "Снять выбор" : "Выбрать все"}
            {compact && ` (${matches.length.toLocaleString("ru-RU")})`}
          </button>
          <span>{kind === "ip" ? "Подсети" : "Записи"}</span>
        </div>
        <div ref={scroll} className={cn(
          "overflow-auto [scrollbar-gutter:stable] [&>button:nth-child(n+18)]:[content-visibility:auto] [&>button:nth-child(n+18)]:[contain-intrinsic-size:auto_44px]",
          compact ? "max-h-[clamp(9rem,26dvh,17rem)] overscroll-contain" : "max-h-[clamp(16rem,100dvh-29rem,40rem)] sm:max-h-[clamp(18rem,100dvh-26rem,44rem)]",
        )}>
          {matches.map((item) => {
            const picked = selected.has(item.ref)
            return (
              <button type="button" role="checkbox" key={item.ref} aria-label={item.ref} aria-checked={picked} disabled={locked}
                onClick={() => toggle([item], !picked)}
                className={cn(
                  "group flex min-h-11 w-full items-center gap-3 border-b border-hairline py-2 text-left text-sm transition-colors outline-none last:border-0 hover:bg-white/5 focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-inset disabled:opacity-60",
                  compact ? "px-3" : "px-4 sm:px-5",
                  picked && "bg-primary/10 hover:bg-primary/15",
                )}>
                <Mark checked={picked} />
                <span className="flex min-w-0 flex-1 flex-wrap items-center gap-x-3 gap-y-1">
                  {item.title ? (
                    <>
                      <span className="min-w-9 rounded-md bg-white/7 px-1.5 py-0.5 text-center font-mono text-xs uppercase text-muted-foreground">{item.code}</span>
                      <span className="break-words">{item.title}</span>
                    </>
                  ) : <span className="break-all">{item.code}</span>}
                </span>
                <span className="text-[13px] text-muted-foreground tabular-nums">{item.count.toLocaleString("ru-RU")}</span>
              </button>
            )
          })}
          {!matches.length && (
            <div className="grid justify-items-center gap-2 px-4 py-10 text-sm text-muted-foreground">
              Категории не найдены
              {(search || only) && (
                <Button type="button" variant="link" onClick={() => { setSearch(""); setOnly(false) }}>
                  Показать все
                </Button>
              )}
            </div>
          )}
        </div>
      </div>
    </div>
  )
}
