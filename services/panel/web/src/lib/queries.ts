import { useEffect } from "react"
import { skipToken, useQueries, useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { core } from "./api"
import type { ClientRoutingView, GeoTags } from "./clientRouting"
import { ApiError } from "./errors"
import { geoBusy, geoFailure, sourceTitle, type GeoAccepted, type GeoCatalog, type GeoCategories, type GeoScope, type GeoSource as ScopedSource } from "./geo"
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

export function trackGeoJob(qc: QueryClient, job: GeoAccepted) {
  qc.setQueryData<GeoAccepted[]>(jobKey, (jobs = []) =>
    jobs.some((j) => j.id === job.id && j.job_id >= job.job_id) ? jobs : [...jobs.filter((j) => j.id !== job.id), job],
  )
}

export function useGeoJobs() {
  return useQuery<GeoAccepted[]>({ queryKey: jobKey, queryFn: skipToken, initialData: [] }).data ?? []
}

export function useGeoJobMonitor(enabled: boolean) {
  const qc = useQueryClient()
  const jobs = useGeoJobs()
  const results = useQueries({
    queries: jobs.map(({ id, job_id }) => ({
      queryKey: ["geo-job", id, job_id],
      queryFn: () => core.get<ScopedSource>(`/v1/admin/geo-sources/${id}`),
      enabled,
      retry: false,
      refetchInterval: 2000,
    })),
  })
  useEffect(() => {
    results.forEach(({ data, error }, i) => {
      const { id, job_id } = jobs[i]
      const gone = error instanceof ApiError && error.status === 404
      if (!gone && (!data?.job || data.job.id < job_id || (data.job.id === job_id && geoBusy(data)))) return
      const pending = qc.getQueryData<GeoAccepted[]>(jobKey)
      if (!pending?.some((j) => j.id === id && j.job_id === job_id)) return
      qc.setQueryData(jobKey, pending.filter((j) => j.id !== id))
      if (data?.job?.id === job_id && !gone) {
        if (data.job.state === "failed") {
          toast.error(`${sourceTitle(data)}: ${geoFailure(data)}${data.active_id !== null ? " Действующая версия сохранена." : ""}`)
        } else {
          toast.success(`Геобаза ${sourceTitle(data)} обновлена`)
        }
      } else if (data?.job && geoBusy(data) && !gone) {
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

export function useGeoCategories(id: number, revision: number) {
  const qc = useQueryClient()
  return useQuery({
    queryKey: ["geo-categories", id, revision],
    queryFn: async () => {
      const result = await core.get<GeoCategories>(`/v1/admin/geo-sources/${id}/categories`)
      if (result.revision !== revision) void qc.invalidateQueries({ queryKey: ["geo-catalog"] })
      return result
    },
    staleTime: Infinity,
  })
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
