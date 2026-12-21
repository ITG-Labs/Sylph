import { useRef, useState } from "react"
import { useNavigate } from "react-router"
import { AnimatePresence, motion } from "motion/react"
import { ArrowRight, Plus, Server, Smartphone, X } from "lucide-react"
import { LoadError, LoadingBlock } from "@/components/common/QueryState"
import { Empty } from "@/components/common/Section"
import { PageHeader } from "@/components/layout/PageHeader"
import { CategoryList } from "@/components/routing/CategoryPicker"
import { GeoSourceDialog, type SourceAction } from "@/components/routing/GeoSourceDialog"
import { GeoSourcesSection } from "@/components/routing/GeoSourcesSection"
import { Button } from "@/components/ui/button"
import { Card } from "@/components/ui/card"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from "@/components/ui/dialog"
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { geoAvailable, type GeoScope } from "@/lib/geo"
import { useGeoCatalog } from "@/lib/queries"

interface GeoPageProps {
  scope: GeoScope
  onCreateRule?: (draft: { scope: GeoScope; refs: string[]; initialSource: string }) => void
}

export function GeoPage(props: GeoPageProps) {
  return <Catalog key={props.scope} {...props} />
}

function Catalog({ scope, onCreateRule }: GeoPageProps) {
  const navigate = useNavigate()
  const query = useGeoCatalog(scope)
  const catalog = query.data
  const [current, choose] = useState<number>()
  const [refs, setRefs] = useState<string[]>([])
  const [dialog, setDialog] = useState<SourceAction>()
  const trigger = useRef<HTMLButtonElement | null>(null)
  const open = (action: SourceAction, button: HTMLButtonElement | null) => {
    trigger.current = button
    setDialog(action)
  }
  const close = () => {
    setDialog(undefined)
    requestAnimationFrame(() => trigger.current?.focus())
  }
  const source = catalog?.sources.find((s) => s.id === current) ?? catalog?.sources[0]
  const available = new Set(catalog?.sources.filter(geoAvailable).map((s) => s.name))
  const canCreate = catalog?.ready && refs.every((ref) => available.has(ref.split(":")[0]))
  return (
    <>
      <div className="max-sm:[&>div]:mb-4 max-sm:[&>div]:flex-row max-sm:[&>div]:items-center max-sm:[&>div]:justify-between max-sm:[&>div>div:last-child]:w-auto">
        <PageHeader title="Геобазы" actions={scope === "server" && (
          <Button className="max-[360px]:px-2 max-[360px]:text-xs" disabled={!catalog?.ready} onClick={(e) => open({ kind: "add" }, e.currentTarget)}>
            <Plus />Добавить базу
          </Button>
        )} />
      </div>
      <div className="grid min-w-0 grid-cols-1 gap-4">
        <Tabs value={scope} onValueChange={(tab) => navigate(tab === "client" ? "/geo/clients" : "/geo")}>
          <TabsList className="max-sm:w-full" aria-label="Геобазы">
            <TabsTrigger value="server"><Server />Серверные</TabsTrigger>
            <TabsTrigger value="client"><Smartphone />Клиентские</TabsTrigger>
          </TabsList>
        </Tabs>
        {query.isPending && <LoadingBlock />}
        {query.isError && <LoadError error={query.error} onRetry={() => void query.refetch()} />}
        {catalog && (
          <>
            <GeoSourcesSection catalog={catalog} selected={source?.id} choose={choose} open={open} />
            {source ? (
              <Card className="gap-0 overflow-hidden pb-0">
                <CategoryList key={source.id} source={source} value={refs} onChange={setRefs} disabled={!catalog.ready} />
              </Card>
            ) : <Empty>Нет доступных геобаз</Empty>}
            {dialog && (
              <GeoSourceDialog action={dialog} catalog={catalog} close={close} onSaved={choose}
                onDeleted={(name) => setRefs((prev) => prev.filter((ref) => !ref.startsWith(`${name}:`)))} />
            )}
          </>
        )}
      </div>
      <AnimatePresence>
        {refs.length > 0 && (
          <motion.div initial={{ opacity: 0, y: 40 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, y: 40 }}
            transition={{ type: "spring", bounce: 0.25, duration: 0.5 }}
            className="glass-strong fixed inset-x-3 bottom-3 z-40 mx-auto flex max-w-3xl flex-wrap items-center gap-2 rounded-3xl p-3 lg:left-[17.5rem]">
            <div className="flex min-w-0 flex-1 items-center gap-2 pl-1 text-sm">
              <Button variant="ghost" size="icon-sm" aria-label="Снять выбор" title="Снять выбор" onClick={() => setRefs([])}><X /></Button>
              <Dialog>
                <DialogTrigger asChild>
                  <button type="button" className="whitespace-nowrap hover:underline" aria-label={`Выбрано: ${refs.length}`}>
                    <span className="hidden min-[380px]:inline">Выбрано: </span>{refs.length.toLocaleString("ru-RU")}
                  </button>
                </DialogTrigger>
                <DialogContent className="grid-cols-1 [overflow-wrap:anywhere]">
                  <DialogHeader>
                    <DialogTitle>Выбранные категории</DialogTitle>
                    <DialogDescription>Выбрано: {refs.length}</DialogDescription>
                  </DialogHeader>
                  <ul className="grid gap-1">
                    {refs.map((ref) => (
                      <li className="well flex items-center justify-between gap-2 rounded-xl px-3 py-1 font-mono text-sm break-all" key={ref}>
                        {ref}
                        <Button variant="ghost" size="icon-sm" aria-label={`Убрать ${ref}`} onClick={() => setRefs(refs.filter((r) => r !== ref))}><X /></Button>
                      </li>
                    ))}
                  </ul>
                </DialogContent>
              </Dialog>
            </div>
            {onCreateRule && source && (
              <Button disabled={!canCreate} onClick={() => onCreateRule({ scope, refs, initialSource: source.name })}>
                Создать правило<ArrowRight />
              </Button>
            )}
          </motion.div>
        )}
      </AnimatePresence>
      {refs.length > 0 && <div className="h-20" />}
    </>
  )
}
