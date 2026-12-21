import { useEffect, useRef } from "react"
import { queryOptions, skipToken, useQueries, useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { core } from "./api"
import type { ClientRoutingView, GeoTags } from "./clientRouting"
import { ApiError } from "./errors"
import { geoBusy, geoFailure, sourceTitle, type GeoAccepted, type GeoCatalog, type GeoCategories, type GeoJobStatus, type GeoScope, type GeoSource as ScopedSource } from "./geo"
import { normalizeDoc, type GeoSource, type Profile } from "./routing"
import type { Group, InboundRef, Node, NodeAddress, Plan } from "./types"

export function usePlans() {
  return useQuery({ queryKey: ["plans"], queryFn: () => core.get<Plan[]>("/v1/admin/plans"), staleTime: 60_000 })
}

export function useGroups() {
  return useQuery({ queryKey: ["groups"], queryFn: () => core.get<Group[]>("/v1/admin/groups"), staleTime: 60_000 })
}

export function useInboundRefs() {
  return useQuery({ queryKey: ["inbounds"], queryFn: () => core.get<InboundRef[]>("/v1/admin/inbounds"), staleTime: 15_000 })
}

export function useNodes() {
  return useQuery({ queryKey: ["nodes"], queryFn: () => core.get<Node[]>("/v1/admin/nodes"), staleTime: 15_000 })
}

export function useProfiles() {
  return useQuery({
    queryKey: ["profiles"],
    queryFn: async () => (await core.get<Profile[]>("/v1/admin/profiles")).map((p) => ({ ...p, doc: normalizeDoc(p.doc) })),
    staleTime: 15_000,
  })
}

export function useClientRouting() {
  return useQuery({ queryKey: ["client-routing"], queryFn: () => core.get<ClientRoutingView>("/v1/admin/client-routing") })
}

export function useGeoTags() {
  return useQuery({ queryKey: ["client-geo-tags"], queryFn: () => core.get<GeoTags>("/v1/admin/client-routing/geo-tags"), staleTime: 600_000 })
}

export function useGeoSources() {
  return useQuery({ queryKey: ["geo-sources"], queryFn: () => core.get<GeoSource[]>("/v1/admin/geo-sources"), staleTime: 60_000 })
}

const jobKey = ["geo-jobs"]
type GeoJobs = { active: GeoAccepted[]; stopped: Record<number, number> }
const emptyJobs: GeoJobs = { active: [], stopped: {} }

export function trackGeoJob(qc: QueryClient, job: GeoAccepted) {
  qc.setQueryData<GeoJobs>(jobKey, (jobs = emptyJobs) => {
    if (jobs.stopped[job.id] >= job.job_id || jobs.active.some((j) => j.id === job.id && j.job_id >= job.job_id)) return jobs
    return { ...jobs, active: [...jobs.active.filter((j) => j.id !== job.id), job] }
  })
}

export function useGeoJobs() {
  return useQuery<GeoJobs>({ queryKey: jobKey, queryFn: skipToken, initialData: emptyJobs }).data?.active ?? []
}

async function geoJobStatus(id: number): Promise<GeoJobStatus | "denied" | "gone" | "unavailable"> {
  try {
    return await core.get<GeoJobStatus>(`/v1/admin/geo-sources/${id}?status=1`)
  } catch (err) {
    if (err instanceof ApiError && (err.status === 401 || err.status === 403)) return "denied"
    if (err instanceof ApiError && err.status === 404) return "gone"
    return "unavailable"
  }
}

export function useGeoJobMonitor(enabled: boolean) {
  const qc = useQueryClient()
  const jobs = useGeoJobs()
  const unavailable = useRef(new Set<number>())
  const results = useQueries({
    queries: jobs.map(({ id, job_id }) => ({
      queryKey: ["geo-job", id, job_id],
      queryFn: () => geoJobStatus(id),
      enabled,
      retry: false,
      refetchInterval: 2000,
    })),
  })
  useEffect(() => {
    results.forEach(({ data }, i) => {
      if (!data) return
      const { id, job_id } = jobs[i]
      const current = qc.getQueryData<GeoJobs>(jobKey)
      if (!current?.active.some((j) => j.id === id && j.job_id === job_id)) return
      if (data === "unavailable") {
        if (!unavailable.current.has(id)) toast.error(`Не удалось получить статус проверки геобазы №${id}. Повторяем запрос.`)
        unavailable.current.add(id)
        return
      }
      unavailable.current.delete(id)
      if (typeof data !== "string" && (!data.job || data.job.id < job_id || (data.job.id === job_id && geoBusy(data)))) return
      qc.setQueryData<GeoJobs>(jobKey, {
        active: current.active.filter((j) => j.id !== id),
        stopped: { ...current.stopped, [id]: job_id },
      })
      if (data === "denied") {
        toast.error(`Нет доступа к статусу проверки геобазы №${id}. Отслеживание остановлено.`)
      } else if (data === "gone") {
        toast.error(`Геобаза №${id} больше не найдена. Отслеживание остановлено.`)
      } else if (data.job?.id === job_id) {
        if (data.job.state === "failed") {
          toast.error(`${sourceTitle(data)}: ${geoFailure(data)}${data.active_id !== null ? " Действующая версия сохранена." : ""}`)
        } else {
          toast.success(`Геобаза ${sourceTitle(data)} обновлена`)
        }
      } else if (data.job && geoBusy(data)) {
        trackGeoJob(qc, { id, job_id: data.job.id })
      }
      for (const key of ["geo-catalog", "geo-sources", "profiles", "profile", "profile-preview", "nodes", "client-routing", "client-geo-tags", "audit"]) {
        void qc.invalidateQueries({ queryKey: [key] })
      }
      void qc.invalidateQueries({ queryKey: ["geo-categories", id] })
    })
  }, [jobs, qc, results])
}

export function useGeoCatalog(scope: GeoScope) {
  const qc = useQueryClient()
  return useQuery({
    queryKey: ["geo-catalog", scope],
    queryFn: async () => {
      const catalog = await core.get<GeoCatalog>(`/v1/admin/geo-sources?scope=${scope}`)
      for (const source of catalog.sources) {
        if (source.job && geoBusy(source)) trackGeoJob(qc, { id: source.id, job_id: source.job.id })
      }
      const rank = (s: ScopedSource) => s.name === "geoip" ? 0 : s.name === "geosite" ? 1 : 2
      catalog.sources.sort((a, b) => rank(a) - rank(b))
      return catalog
    },
    staleTime: 0,
    refetchInterval: ({ state: { data } }) =>
      data && (!data.ready || data.sources.some((s) => s.nodes.some((n) => n.state === "pending"))) ? 10_000 : false,
  })
}

export function geoCategoriesQuery(id: number, revision: number) {
  return queryOptions({
    queryKey: ["geo-categories", id, revision],
    queryFn: async ({ client }) => {
      const result = await core.get<GeoCategories>(`/v1/admin/geo-sources/${id}/categories`)
      if (result.revision !== revision) void client.invalidateQueries({ queryKey: ["geo-catalog"] })
      return result
    },
    staleTime: Infinity,
  })
}

export function useGeoCategories(id: number, revision: number) {
  return useQuery(geoCategoriesQuery(id, revision))
}

export function useAddresses() {
  return useQuery({
    queryKey: ["addresses"],
    queryFn: async () => (await core.get<{ addresses: NodeAddress[] }>("/v1/admin/addresses")).addresses,
    refetchInterval: 30_000,
  })
}

export function useInvalidate() {
  const qc = useQueryClient()
  return (...keys: unknown[][]) => Promise.all(keys.map((k) => qc.invalidateQueries({ queryKey: k })))
}
