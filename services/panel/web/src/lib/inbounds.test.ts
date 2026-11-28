import { describe, expect, it } from "vitest"
import { agentKnowsSelfsteal, agentKnowsXHTTP, certLine, clientEndpoint, extraProblems, extraToForm, formToExtra, kindFrom, kindLabels, kindOf, olderThan, portProblem, securityFits } from "./inbounds"
import type { InboundTLS } from "./types"

const ownerExtra = {
  noSSEHeader: true,
  xPaddingObfsMode: true,
  xPaddingMethod: "tokenish",
  xPaddingPlacement: "cookie",
  xPaddingKey: "_ym_d",
  seqPlacement: "query",
  seqKey: "part",
  uplinkDataPlacement: "body",
  sessionIDPlacement: "query",
  sessionIDKey: "sid",
}

const tls = (t: Partial<InboundTLS>): InboundTLS => ({ domain: "o.example.ru", decoy: "", address: "", port: 443, sni: "", host: "", alpn: null, fingerprint: "chrome", ...t })

describe("inbound kinds", () => {
  it("are picked as transport first, then security", () => {
    expect(kindFrom("tcp", "reality")).toBe("reality-tcp")
    expect(kindFrom("xhttp", "reality")).toBe("reality-xhttp")
    expect(kindFrom("xhttp", "tls")).toBe("tls-xhttp")
    expect(kindFrom("tcp", "tls")).toBe("reality-tcp")
    expect(securityFits("tcp", "tls")).toBe(false)
    expect(securityFits("xhttp", "tls")).toBe(true)
    expect(Object.values(kindLabels)).toEqual(["TCP · REALITY", "XHTTP · REALITY", "XHTTP · TLS"])
  })
  it("follow transport and security", () => {
    expect(kindOf({ transport: "tcp", security: "reality" })).toBe("reality-tcp")
    expect(kindOf({ transport: "xhttp", security: "reality" })).toBe("reality-xhttp")
    expect(kindOf({ transport: "xhttp", security: "tls" })).toBe("tls-xhttp")
  })
})

describe("xhttp extra form", () => {
  it("round-trips the owner's settings", () => {
    expect(formToExtra(extraToForm(ownerExtra))).toEqual(ownerExtra)
  })
  it("drops empty fields so xray keeps its defaults", () => {
    const form = extraToForm({})
    expect(formToExtra(form)).toEqual({})
    form.xPaddingKey = "  "
    form.scMaxBufferedPosts = ""
    expect(formToExtra(form)).toEqual({})
  })
  it("keeps numbers, ranges, headers and xmux in xray shape", () => {
    const form = extraToForm({})
    form.scMaxBufferedPosts = "30"
    form.xPaddingBytes = "100-1000"
    form.headers = "X-App: 1\n\nbad line\nX-Two:  two "
    form["xmux.maxConnections"] = "2-4"
    form["xmux.hKeepAlivePeriod"] = "30"
    expect(formToExtra(form)).toEqual({
      scMaxBufferedPosts: 30,
      xPaddingBytes: "100-1000",
      headers: { "X-App": "1", "X-Two": "two" },
      xmux: { maxConnections: "2-4", hKeepAlivePeriod: 30 },
    })
    expect(extraToForm(formToExtra(form)).headers).toBe("X-App: 1\nX-Two: two")
  })
})

describe("form checks", () => {
  it("name fields whose numbers xray would not take", () => {
    const form = extraToForm({})
    expect(extraProblems(form)).toEqual([])
    form.scMaxBufferedPosts = "30.5"
    form.xPaddingBytes = "100-"
    form["xmux.hKeepAlivePeriod"] = "-1"
    form["xmux.maxConnections"] = "2-4"
    expect(extraProblems(form)).toEqual(["Размер", "POST в буфере сервера"])
  })
  it("refuse a port that is not 1-65535", () => {
    expect(portProblem("443")).toBe(false)
    expect(portProblem("")).toBe(true)
    expect(portProblem("abc")).toBe(true)
    expect(portProblem("70000")).toBe(true)
  })
})

describe("client endpoint", () => {
  it("defaults to the node's domain", () => {
    expect(clientEndpoint(tls({}))).toEqual({ address: "o.example.ru", port: 443, sni: "o.example.ru", host: "o.example.ru" })
  })
  it("follows a cdn given by name", () => {
    expect(clientEndpoint(tls({ address: "x.cdn.example.net", port: 8443 }))).toEqual({ address: "x.cdn.example.net", port: 8443, sni: "x.cdn.example.net", host: "x.cdn.example.net" })
  })
  it("keeps the domain as sni for a bare ip and lets host follow sni", () => {
    expect(clientEndpoint(tls({ address: "185.31.114.248" }))).toEqual({ address: "185.31.114.248", port: 443, sni: "o.example.ru", host: "o.example.ru" })
    expect(clientEndpoint(tls({ address: "185.31.114.248", sni: "x.cdn.example.net" })).host).toBe("x.cdn.example.net")
  })
})

describe("node readiness", () => {
  it("trusts a node that never synced and a new agent", () => {
    expect(agentKnowsXHTTP({ last_sync_at: null, agent_xhttp: false })).toBe(true)
    expect(agentKnowsXHTTP({ last_sync_at: "2026-10-30T10:00:00Z", agent_xhttp: true })).toBe(true)
    expect(agentKnowsXHTTP({ last_sync_at: "2026-10-30T10:00:00Z", agent_xhttp: false })).toBe(false)
  })
  it("knows which agents serve a local site on each transport", () => {
    const synced = "2026-10-30T10:00:00Z"
    expect(agentKnowsSelfsteal({ last_sync_at: null, agent_selfsteal: false, agent_tcp_selfsteal: false }, "tcp")).toBe(true)
    expect(agentKnowsSelfsteal({ last_sync_at: synced, agent_selfsteal: false, agent_tcp_selfsteal: false }, "xhttp")).toBe(false)
    expect(agentKnowsSelfsteal({ last_sync_at: synced, agent_selfsteal: true, agent_tcp_selfsteal: false }, "xhttp")).toBe(true)
    expect(agentKnowsSelfsteal({ last_sync_at: synced, agent_selfsteal: true, agent_tcp_selfsteal: false }, "tcp")).toBe(false)
    expect(agentKnowsSelfsteal({ last_sync_at: synced, agent_selfsteal: true, agent_tcp_selfsteal: true }, "tcp")).toBe(true)
  })
  it("compares xray versions by numbers", () => {
    expect(olderThan("26.10.10", "26.10.21")).toBe(true)
    expect(olderThan("26.10.21", "26.10.21")).toBe(false)
    expect(olderThan("26.11.1", "26.10.21")).toBe(false)
    expect(olderThan("25.12.31", "26.10.21")).toBe(true)
    expect(olderThan(null, "26.10.21")).toBe(false)
  })
  it("tells whether the certificate is there", () => {
    const now = new Date("2026-10-31T10:00:00Z")
    expect(certLine({ tls_status: null }, "a.ru", now)).toEqual({ ok: false, text: "агент ещё не проверял сертификат" })
    expect(certLine({ tls_status: { "a.ru": { not_after: "2027-01-28T10:00:00Z" } } }, "a.ru", now)).toEqual({ ok: true, text: "выпущен, до 28.01.2027" })
    expect(certLine({ tls_status: { "a.ru": { error: "no certificate" } } }, "a.ru", now)).toEqual({ ok: false, text: "сертификата нет: no certificate" })
  })
  it("warns about a certificate that runs out or already did", () => {
    const now = new Date("2026-10-31T10:00:00Z")
    expect(certLine({ tls_status: { "a.ru": { not_after: "2026-11-10T10:00:00Z" } } }, "a.ru", now)).toEqual({ ok: false, text: "истекает 10.11.2026, продление не выполнено" })
    expect(certLine({ tls_status: { "a.ru": { not_after: "2026-10-01T10:00:00Z", error: "certificate expired at 2026-10-01T10:00:00Z" } } }, "a.ru", now)).toEqual({
      ok: false,
      text: "сертификата нет: certificate expired at 2026-10-01T10:00:00Z",
    })
  })
})
