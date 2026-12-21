import { expect, it } from "vitest"
import { filterCategories, geoURLValid, listCategories, rulePath } from "./geo"

const categories = ["aa", "by", "ru", "ru-blocked", "telegram"].map((code) => ({ code, count: 42 }))
const list = listCategories({ name: "geoip", kind: "ip" }, categories)

it("ranks only published codes and only translates IP regions", () => {
  expect(list.map((c) => c.code)).toEqual(["ru", "by", "telegram", "ru-blocked", "aa"])
  expect(list[0]).toMatchObject({ ref: "geoip:ru", title: "Россия", count: 42 })
  expect(listCategories({ name: "custom", kind: "domain" }, categories).find((c) => c.code === "ru")?.title).toBeUndefined()
})

it("searches a country name, scoped prefix or list of exact codes without crossing sources", () => {
  const search = (q: string) => filterCategories(list, q).map((c) => c.ref)
  expect(search("росс")).toEqual(["geoip:ru"])
  expect(search("GEOIP:ru")).toEqual(["geoip:ru", "geoip:ru-blocked"])
  expect(search("by, geoip:ru custom:telegram")).toEqual(["geoip:ru", "geoip:by"])
  expect(search("custom:ru")).toEqual([])
})

it("links to zero-based rules, including the first client rule", () => {
  expect(rulePath({ rule_index: 0 })).toBe("/routing/clients?rule=0")
  expect(rulePath({ profile_id: 8, rule_index: 3 })).toBe("/routing/8?rule=3")
})

it("requires HTTPS without credentials and enforces the byte limit", () => {
  expect(geoURLValid("https://example.org/data?rev=1")).toBe(true)
  for (const url of ["https://a:b@example.org/data", "http://example.org/data", "https://example.org/" + "я".repeat(510), "xyz"]) {
    expect(geoURLValid(url)).toBe(false)
  }
})
