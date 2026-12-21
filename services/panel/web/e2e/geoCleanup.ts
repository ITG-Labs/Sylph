import { isDeepStrictEqual } from "node:util"
import type { Page, Request, Response } from "@playwright/test"
import type { ClientRoutingView, ClientRule } from "../src/lib/clientRouting"
import type { Profile } from "../src/lib/routing"

const root = "/api/core/v1/admin"
const options = { headers: { "X-Sylph-Panel": "1" }, failOnStatusCode: true, timeout: 5000 }

function watchWrites(page: Page, record: (response: Response) => void) {
  const pending: Promise<void>[] = []
  const start = (request: Request) => {
    if (!["POST", "PUT", "PATCH"].includes(request.method())) return
    pending.push(request.response().then((response) => {
      if (response?.ok()) record(response)
    }))
  }
  page.on("request", start)
  return async () => {
    page.off("request", start)
    await Promise.all(pending)
  }
}

export function trackClientRule(page: Page, name: string) {
  const path = `${root}/client-routing`
  let created: ClientRule | undefined
  const finish = watchWrites(page, (response) => {
    const request = response.request()
    if (request.method() !== "PUT" || new URL(response.url()).pathname !== path) return
    const { rules }: Pick<ClientRoutingView, "rules"> = request.postDataJSON()
    created = rules.find((r) => r.name === name)
  })
  return async () => {
    await finish()
    if (!created) return
    const { rules, revision }: ClientRoutingView = await (await page.request.get(path, options)).json()
    const matches = rules.filter((r) => r.name === name)
    if (!matches.length) return
    if (matches.length !== 1 || !isDeepStrictEqual(matches[0], created)) throw new Error(`Client rule ${name} changed during test`)
    await page.request.put(path, { ...options, data: { revision, rules: rules.filter((r) => r !== matches[0]) } })
  }
}

export function trackProfile(page: Page, name: string, nodeID: number) {
  const profiles = `${root}/profiles`
  const node = `${root}/nodes/${nodeID}`
  let created: Promise<Profile | null> | undefined
  const updates: { path: string; revision: number }[] = []
  let assigned: number | null = null
  const finish = watchWrites(page, (response) => {
    const request = response.request()
    const path = new URL(response.url()).pathname
    if (request.method() === "POST" && path === profiles && request.postDataJSON().name === name) {
      created = response.json().catch(() => null)
    }
    if (request.method() === "PUT" && path.startsWith(`${profiles}/`) && request.postDataJSON().name === name) {
      updates.push({ path, revision: request.postDataJSON().revision })
    }
    if (request.method() === "PATCH" && path === node) assigned = request.postDataJSON().profile_id
  })
  return async () => {
    await finish()
    if (!created) return
    const original = await created
    if (!original || original.name !== name) throw new Error(`Could not identify created profile ${name}`)
    const path = `${profiles}/${original.id}`
    let revision = original.revision
    for (const update of updates) {
      if (update.path === path && update.revision === revision) revision++
    }
    const read = async (): Promise<Profile | null> => {
      const response = await page.request.get(path, { ...options, failOnStatusCode: false })
      if (response.status() === 404) return null
      if (!response.ok()) throw new Error(`Could not read profile ${name}: HTTP ${response.status()}`)
      const profile: Profile = await response.json()
      if (profile.id !== original.id || profile.name !== name || profile.revision !== revision) {
        throw new Error(`Profile ${name} changed during test`)
      }
      return profile
    }
    let profile = await read()
    if (profile && assigned === original.id && profile.node_ids.includes(nodeID)) {
      await page.request.patch(node, { ...options, data: { profile_id: null, confirm_unassign: true } })
      profile = await read()
    }
    if (!profile) return
    if (profile.node_ids.length) throw new Error(`Profile ${name} is still in use`)
    await page.request.delete(path, options)
  }
}
