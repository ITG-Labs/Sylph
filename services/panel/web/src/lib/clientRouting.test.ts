import { describe, expect, it } from "vitest"
import { clientLimit, issuesFor, moveRule, putBody, reasonLabels, ruleKey, type ClientRule } from "./clientRouting"
import { ApiError } from "./errors"
import { describeRoutingError, translateRouting } from "./routing"

const a: ClientRule = { name: "a", action: "direct", domain: ["a.ru"] }
const b: ClientRule = { name: "b", action: "block", port: "25" }
const c: ClientRule = { name: "c", action: "node", node_id: 3, ip: ["geoip:ru"] }

describe("moveRule", () => {
  it("moves a rule down", () => {
    expect(moveRule([a, b, c], 0, 2).map((r) => r.name)).toEqual(["b", "c", "a"])
  })
  it("ignores out-of-range moves", () => {
    expect(moveRule([a, b], 0, -1).map((r) => r.name)).toEqual(["a", "b"])
    expect(moveRule([a, b], 1, 2).map((r) => r.name)).toEqual(["a", "b"])
  })
})

describe("clientLimit", () => {
  it("allows Core to normalize 410 expanded IPv6 addresses before enforcing the byte limit", () => {
    const ip = Array.from({ length: 410 }, (_, i) => `2001:0db8:0000:0000:0000:0000:0000:${i.toString(16).padStart(4, "0")}`)
    const rule: ClientRule = { action: "direct", name: "IPv6", ip }
    expect(JSON.stringify([rule]).length).toBe(17262)
    expect(clientLimit([rule])).toBeNull()
    expect(putBody([rule], 5).rules[0].ip).toEqual(ip)
    expect(clientLimit([rule, { ...a, domain: Array(591).fill("a.ru") }])).toContain("1000")
  })
  it("allows CIDR masking but still blocks definite overflows with IP conditions", () => {
    const ip = Array.from({ length: 920 }, (_, i) => `${100 + Math.floor(i / 100)}.${100 + i % 100}.255.255/16`)
    expect(clientLimit([{ ...c, ip }])).toBeNull()
    expect(clientLimit([{ ...c, ip: ip.map((v) => v.split("/")[0]) }])).toContain("16 КиБ")
    expect(clientLimit([{ ...c, ip: [...Array(900).fill("geoip:category-ru"), "::1"] }])).toContain("16 КиБ")
  })
  it("explains the normalized size limit for both draft checks and catalog saves", () => {
    const error = new ApiError(400, "validation", "rules", "the rule set must fit in 16384 bytes")
    expect(translateRouting(error.message)).toContain("16 КиБ")
    expect(describeRoutingError(error)).toContain("16 КиБ")
  })
})

describe("putBody", () => {
  it("distinguishes disabled rules and retains the reason only while disabled", () => {
    const disabled = { ...a, disabled: true, disabled_reason: "missing_geo" as const }
    expect(putBody([disabled, { ...disabled, disabled: false }], 8)).toEqual({ revision: 8, rules: [disabled, a] })
    expect(ruleKey(disabled)).not.toBe(ruleKey(a))
  })
  it("counts disabled rules and normalized values but excludes status from the UTF-8 limit", () => {
    const disabled = { ...a, disabled: true, disabled_reason: "missing_geo" as const }
    expect(clientLimit(Array(65).fill(disabled))).toContain("64")
    expect(clientLimit([{ ...disabled, domain: Array(1001).fill("a.ru") }])).toContain("1000")
    const atLimit = { ...disabled, domain: [...Array(33).fill("keyword:" + "я".repeat(240)), "keyword:" + "a".repeat(127)] }
    expect(clientLimit([atLimit])).toBeNull()
    expect(clientLimit([{ ...atLimit, domain: [...atLimit.domain, "a.ru"] }])).toContain("16")
  })
  it("drops empty values, stray node ids and empty fields", () => {
    const body = putBody([{ name: " p ", action: "proxy", node_id: 5, domain: ["a.ru", " ", ""], ip: [], port: " ", network: "" }], 4)
    expect(body).toEqual({ rules: [{ name: "p", action: "proxy", domain: ["a.ru"] }], revision: 4 })
  })
  it("keeps the node id for node rules", () => {
    expect(putBody([c], 0).rules[0]).toEqual(c)
  })
})

describe("reasonLabels", () => {
  it("covers every reason the core sends", () => {
    for (const r of ["port", "network", "keyword", "regexp", "category_format", "domain_format", "limits", "node_via_active", "full", "prefix", "srs_missing", "srs_unavailable", "srs_stale", "srs_source"]) {
      expect(reasonLabels[r]).toBeTruthy()
    }
  })
})

describe("issuesFor", () => {
  it("matches saved rules by content", () => {
    const saved = { rules: [a, b], issues: [[], [{ client: "happ" as const, skip: true, reason: "port" }]], missing: [[], []] }
    expect(issuesFor(saved, b)).toEqual({ issues: saved.issues[1], missing: [], checked: true })
    expect(issuesFor(saved, { ...b, port: "26" }).checked).toBe(false)
    expect(ruleKey(a)).toBe(ruleKey({ ...a }))
  })
})
