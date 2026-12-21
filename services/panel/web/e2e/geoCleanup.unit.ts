import { EventEmitter } from "node:events"
import type { Page } from "@playwright/test"
import { expect, it, vi } from "vitest"
import { trackClientRule, trackProfile } from "./geoCleanup"
import type { ClientRule } from "../src/lib/clientRouting"

const root = "/api/core/v1/admin"
const own: ClientRule = { name: "e2e-client-14", ip: ["geoip:ru"], action: "block" }
const other: ClientRule = { ...own, name: "Office" }

function setup() {
  const profile = { id: 15, name: "e2e-14", revision: 1, node_ids: [] as number[] }
  const client = { revision: 4, rules: [other, own] }
  const events = new EventEmitter()
  const request = {
    get: vi.fn(async (path: string) => {
      const data = path === `${root}/client-routing` ? client : path === `${root}/profiles/15` ? profile : null
      if (!data) throw new Error(path)
      return { status: () => 200, ok: () => true, json: async () => JSON.parse(JSON.stringify(data)) }
    }),
    patch: vi.fn(async () => { profile.node_ids = [] }),
    delete: vi.fn(),
    put: vi.fn(),
  }
  const page = Object.assign(events, { request }) as unknown as Page
  const write = (method: string, path: string, data: unknown, body: unknown = {}) => {
    const snapshot = JSON.stringify(body)
    const payload = JSON.stringify(data)
    const request = { method: () => method, postDataJSON: () => JSON.parse(payload) }
    const response = { ok: () => true, url: () => `https://example.test${root}/${path}`, json: async () => JSON.parse(snapshot), request: () => request }
    events.emit("request", { ...request, response: async () => response })
  }
  const createProfile = () => {
    const guard = trackProfile(page, profile.name, 8)
    write("POST", "profiles", { name: profile.name }, profile)
    guard.expectUpdate()
    write("PUT", "profiles/15", { name: profile.name, revision: profile.revision++ })
    profile.node_ids = [8]
    write("PATCH", "nodes/8", { profile_id: 15 })
    return guard
  }
  const createRule = () => {
    const guard = trackClientRule(page, own.name)
    write("PUT", "client-routing", client)
    return guard
  }
  return { request, profile, client, write, createRule, createProfile }
}

it("blocks a changed client rule both before UI deletion and during cleanup, even after another observed PUT", async () => {
  const { client, createRule, request, write } = setup()
  const guard = createRule()
  client.rules[1] = { ...own, port: "443" }
  client.revision++
  write("PUT", "client-routing", client)
  await expect(guard.beforeDelete()).rejects.toThrow(/changed/)
  await expect(guard.cleanup()).rejects.toThrow(/changed/)
  expect(request.put).not.toHaveBeenCalled()
})

it("rechecks the rule before saving and never removes ambiguous matches", async () => {
  const { client, createRule, request } = setup()
  const guard = createRule()
  await guard.beforeDelete()
  client.rules.push(own)
  await expect(guard.beforeDelete()).rejects.toThrow(/changed/)
  await expect(guard.cleanup()).rejects.toThrow(/changed/)
  expect(request.put).not.toHaveBeenCalled()
})

it("preserves an external port edit after the UI has staged deletion", async () => {
  const { client, createRule, request } = setup()
  const guard = createRule()
  await guard.beforeDelete()
  client.rules[1] = { ...own, port: "443" }
  client.revision++
  await expect(guard.beforeDelete()).rejects.toThrow(/changed/)
  await expect(guard.cleanup()).rejects.toThrow(/changed/)
  expect(request.put).not.toHaveBeenCalled()
})

it("does not claim a replacement after a successful UI deletion", async () => {
  const { client, createRule, request, write } = setup()
  const guard = createRule()
  await guard.beforeDelete()
  write("PUT", "client-routing", { revision: 4, rules: [other] })
  client.revision = 6
  client.rules = [other, { ...own }]
  await guard.cleanup()
  expect(request.put).not.toHaveBeenCalled()
})

it("removes only the unchanged rule using the latest revision and order after failure", async () => {
  const { client, createRule, request } = setup()
  const guard = createRule()
  const added = { ...own, name: "New" }
  client.rules.unshift(added)
  client.revision++
  await guard.cleanup()
  expect(request.put).toHaveBeenCalledExactlyOnceWith(`${root}/client-routing`, expect.objectContaining({
    data: { revision: 5, rules: [added, other] },
  }))
})

it("blocks an unexpected profile write before unassignment and during cleanup", async () => {
  const { profile, createProfile, request, write } = setup()
  const guard = createProfile()
  write("PUT", "profiles/15", { name: profile.name, revision: profile.revision++, doc: { rules: [{ to: "block" }] } })
  await expect(guard.beforeUnassign()).rejects.toThrow(/changed/)
  await expect(guard.cleanup()).rejects.toThrow(/changed/)
  expect(request.patch).not.toHaveBeenCalled()
  expect(request.delete).not.toHaveBeenCalled()
})

it("rechecks profile revision after UI unassignment before deleting it", async () => {
  const { profile, createProfile, request, write } = setup()
  const guard = createProfile()
  await guard.beforeUnassign()
  profile.node_ids = []
  write("PATCH", "nodes/8", { profile_id: null })
  await guard.beforeDelete()
  profile.revision++
  await expect(guard.beforeDelete()).rejects.toThrow(/changed/)
  await expect(guard.cleanup()).rejects.toThrow(/changed/)
  expect(request.delete).not.toHaveBeenCalled()
})

it("preserves an external profile edit between cleanup unassignment and deletion", async () => {
  const { profile, createProfile, request } = setup()
  const guard = createProfile()
  request.patch.mockImplementationOnce(async () => {
    profile.node_ids = []
    profile.revision++
  })
  await expect(guard.cleanup()).rejects.toThrow(/changed/)
  expect(request.delete).not.toHaveBeenCalled()
})

it("leaves a moved node alone and refuses to delete a profile with another assignment", async () => {
  const { profile, createProfile, request } = setup()
  const guard = createProfile()
  profile.node_ids = [9]
  await expect(guard.beforeUnassign()).rejects.toThrow(/Assignment/)
  await expect(guard.beforeDelete()).rejects.toThrow(/still in use/)
  await expect(guard.cleanup()).rejects.toThrow(/still in use/)
  expect(request.patch).not.toHaveBeenCalled()
  expect(request.delete).not.toHaveBeenCalled()
})

it("unassigns the owned node and verifies the profile again before cleanup deletion", async () => {
  const { createProfile, request } = setup()
  await createProfile().cleanup()
  expect(request.patch).toHaveBeenCalledExactlyOnceWith(`${root}/nodes/8`, expect.objectContaining({
    data: { profile_id: null, confirm_unassign: true },
  }))
  expect(request.get).toHaveBeenCalledTimes(2)
  expect(request.delete).toHaveBeenCalledExactlyOnceWith(`${root}/profiles/15`, expect.anything())
})
