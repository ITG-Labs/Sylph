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
  return async (finish = false) => {
    if (finish) page.off("request", start)
    await Promise.all(pending)
  }
}

export function trackClientRule(page: Page, name: string) {
  const path = `${root}/client-routing`
  let created: ClientRule | undefined
  let removed = false
  const sync = watchWrites(page, (response) => {
    const request = response.request()
    if (request.method() !== "PUT" || new URL(response.url()).pathname !== path) return
    const { rules }: Pick<ClientRoutingView, "rules"> = request.postDataJSON()
    const rule = rules.find((r) => r.name === name)
    if (created && !rule) removed = true
    created ??= rule
  })
  const read = async () => {
    if (!created || removed) return
    const { rules, revision }: ClientRoutingView = await (await page.request.get(path, options)).json()
    const matches = rules.filter((r) => r.name === name)
    if (!matches.length) return
    if (matches.length !== 1 || !isDeepStrictEqual(matches[0], created)) throw new Error(`Client rule ${name} changed during test`)
    return { revision, rules: rules.filter((r) => r !== matches[0]) }
  }
  return {
    async beforeDelete() {
      await sync()
      if (!await read()) throw new Error(`Missing client rule ${name}`)
    },
    async cleanup() {
      await sync(true)
      const data = await read()
      if (data) await page.request.put(path, { ...options, data })
    },
  }
}

export function trackProfile(page: Page, name: string, nodeID: number) {
  const profiles = `${root}/profiles`
  const node = `${root}/nodes/${nodeID}`
  let created: Promise<Profile | null> | undefined
  const updates: { path: string; revision: number }[] = []
  let expectingUpdate = false
  let assigned: number | null = null
  const sync = watchWrites(page, (response) => {
    const request = response.request()
    const path = new URL(response.url()).pathname
    if (!created && request.method() === "POST" && path === profiles && request.postDataJSON().name === name) {
      created = response.json().catch(() => null)
    }
    if (expectingUpdate && request.method() === "PUT" && path.startsWith(`${profiles}/`) && request.postDataJSON().name === name) {
      expectingUpdate = false
      updates.push({ path, revision: request.postDataJSON().revision })
    }
    if (request.method() === "PATCH" && path === node) assigned = request.postDataJSON().profile_id
  })
  const read = async () => {
    if (!created) return
    const original = await created
    if (!original || original.name !== name) throw new Error(`Could not identify created profile ${name}`)
    const path = `${profiles}/${original.id}`
    let revision = original.revision
    for (const update of updates) {
      if (update.path === path && update.revision === revision) revision++
    }
    const response = await page.request.get(path, { ...options, failOnStatusCode: false })
    if (response.status() === 404) return
    if (!response.ok()) throw new Error(`Could not read profile ${name}: HTTP ${response.status()}`)
    const profile: Profile = await response.json()
    if (profile.id !== original.id || profile.name !== name || profile.revision !== revision) {
      throw new Error(`Profile ${name} changed during test`)
    }
    return profile
  }
  const ownsAssignment = (profile: Profile) => assigned === profile.id && profile.node_ids.includes(nodeID)
  const deletable = async () => {
    const profile = await read()
    if (profile?.node_ids.length) throw new Error(`Profile ${name} is still in use`)
    return profile
  }
  return {
    expectUpdate() {
      expectingUpdate = true
    },
    async beforeUnassign() {
      await sync()
      const profile = await read()
      if (!profile || !ownsAssignment(profile)) throw new Error(`Assignment of ${name} changed during test`)
    },
    async beforeDelete() {
      await sync()
      if (!await deletable()) throw new Error(`Missing profile ${name}`)
    },
    async cleanup() {
      await sync(true)
      const profile = await read()
      if (!profile) return
      if (ownsAssignment(profile)) {
        await page.request.patch(node, { ...options, data: { profile_id: null, confirm_unassign: true } })
      }
      if (await deletable()) await page.request.delete(`${profiles}/${profile.id}`, options)
    },
  }
}
