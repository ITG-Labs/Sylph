import { readFile, writeFile } from "node:fs/promises"
import { expect, test, type Page } from "@playwright/test"
import { totp } from "./totp"

function required(name: string) {
  const value = process.env[name]
  if (!value) throw new Error(`Missing ${name}: run make test-monitor`)
  return value
}

const origin = required("PANEL_URL")
const mode = required("LAB_MODE")
const dir = required("LAB_EXCHANGE")
const width = Number(required("LAB_WIDTH"))
const admin = required("PANEL_ADMIN")
const password = required("PANEL_PASSWORD")
const secret = required("PANEL_TOTP_SECRET")
if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(origin) || !["live", "offline", "plain"].includes(mode) ||
  ![390, 1440].includes(width) || !/\/sylph-monitor-[a-f0-9]{24}\.\w+\/case-\d+\/exchange-\d+$/.test(dir)) {
  throw new Error("Disposable monitoring fixture required")
}

test.use({ viewport: { width, height: width === 390 ? 844 : 960 }, isMobile: width === 390, hasTouch: width === 390 })

async function layout(page: Page) {
  await page.evaluate("document.fonts.ready")
  expect(await page.evaluate("document.documentElement.scrollWidth <= innerWidth")).toBe(true)
}

async function registration(page: Page) {
  await page.goto("/monitor/servers")
  await page.getByRole("button", { name: "Добавить сервер" }).click()
  const dialog = page.getByRole("dialog", { name: "Добавление сервера" })
  await dialog.getByLabel("Название сервера").fill(`Samara-${width}`)
  const created = page.waitForResponse(r => r.url().endsWith("/admin/hosts") && r.request().method() === "POST")
  await dialog.getByRole("button", { name: /создать|получить токен/i }).click()
  const response = await created
  expect(response.status()).toBe(201)
  const invite = await response.json()
  await dialog.getByLabel("Одноразовый токен", { exact: true }).waitFor()
  await layout(page)
  await writeFile(`${dir}/invitation`, JSON.stringify(invite), { mode: 0o600, flag: "wx" })
  await expect.poll(async () => (await readFile(`${dir}/pin`, "utf8").catch(() => "")).length, { timeout: 20_000 }).toBeGreaterThan(0)
  const pin = await readFile(`${dir}/pin`, "utf8")
  await expect(dialog).toContainText(pin, { timeout: 20_000 })
  const visible = await page.evaluate<string>("JSON.stringify([document.body.innerText, location.href, localStorage, sessionStorage])")
  expect(visible.includes(invite.token)).toBe(false)
  const approve = dialog.getByRole("button", { name: "Подтвердить", exact: true })
  await expect(approve).toBeDisabled()
  await dialog.getByRole("checkbox").check()
  await expect(approve).toBeDisabled()
  await dialog.getByLabel("Новый код TOTP").fill(totp(secret, Date.now() + 30_000))
  const approved = page.waitForResponse(r => r.url().endsWith(`/requests/${invite.id}/approve`))
  await approve.click()
  expect((await approved).status()).toBe(204)
  await page.waitForURL(u => u.pathname === `/monitor/servers/${invite.host_id}`)
  await expect(page.getByRole("heading", { name: `Samara-${width}` })).toBeVisible()
}

async function investigate(page: Page) {
  const graph = page.getByRole("slider", { name: /Входящий.*Исходящий/ }).first()
  await expect(graph).toBeVisible({ timeout: 20_000 })
  await graph.press("End")
  await expect(page.getByRole("tooltip")).toContainText("МСК")
  await layout(page)
  await page.locator(".m-host").filter({ hasText: "Kazan" }).click()
  await expect(page.getByRole("heading", { name: "Kazan" })).toBeVisible()
  const host = new URL(page.url()).pathname.split("/").at(-1)
  await page.getByRole("tab", { name: /Контейнеры/ }).click()
  await page.getByRole("link", { name: /lab-core-1/ }).click()
  await expect(page.getByRole("heading", { name: "lab-core-1" })).toBeVisible()
  await layout(page)
  await page.getByRole("link", { name: "Открыть журнал" }).click()
  await expect(page.getByText("starting", { exact: true }).first()).toBeVisible({ timeout: 15_000 })
  expect(new URL(page.url()).searchParams.get("host_id")).toBe(host)
  expect(new URL(page.url()).searchParams.get("service")).toBe("core")
  await layout(page)
  await page.goto("/monitor/incidents")
  await page.getByText(/Kazan: lab-core-1: OOM/).first().click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("link", { name: "Kazan" })).toBeVisible()
  await dialog.getByRole("link", { name: "Журналы" }).click()
  await expect(page.getByText("starting", { exact: true }).first()).toBeVisible()
  const range = new URL(page.url()).searchParams
  expect(range.get("host_id")).toBe(host)
  expect(range.get("service")).toBe("core")
  expect(range.has("from") && range.has("to")).toBe(true)
}

async function configure(page: Page) {
  await page.goto("/monitor/checks")
  await page.getByRole("button", { name: "Оповещения", exact: true }).click()
  const dialog = page.getByRole("dialog")
  const threshold = width === 390 ? 91 : 92
  await dialog.getByLabel("Порог · CPU").fill(String(threshold))
  const rules = page.waitForResponse(r => r.url().endsWith("/admin/rules") && r.request().method() === "PUT")
  await dialog.getByRole("button", { name: /Сохранить/ }).click()
  expect(await (await rules).json()).toMatchObject({ id: "cpu", threshold })
  await expect(dialog).toBeHidden()
  await page.getByRole("button", { name: "Добавить проверку" }).click()
  await dialog.getByLabel("Название").fill(`Catalog-${width}`)
  await dialog.getByLabel("URL").fill("https://catalog.example.com")
  const enabled = dialog.getByRole("switch", { name: "Проверка включена" })
  await expect(enabled).toBeChecked()
  await enabled.click()
  await expect(enabled).not.toBeChecked()
  const saved = page.waitForResponse(r => r.url().endsWith("/admin/checks") && r.request().method() === "POST")
  await dialog.getByRole("button", { name: "Добавить", exact: true }).click()
  expect(await (await saved).json()).toMatchObject({ enabled: false })
  await page.reload()
  await expect(page.getByRole("button", { name: `Изменить проверку Catalog-${width}` })).toContainText("Пауза")
  await layout(page)
  const name = `DNS-${width}`
  const active = page.getByRole("button", { name: `Изменить проверку ${name}`, exact: true })
  await expect(active).toContainText("На связи")
  await active.click()
  await expect(enabled).toBeChecked()
  await enabled.click()
  await expect(enabled).not.toBeChecked()
  const patched = page.waitForResponse(r => r.url().includes("/admin/checks/") && r.request().method() === "PATCH")
  await dialog.getByRole("button", { name: "Сохранить", exact: true }).click()
  const response = await patched
  expect(response.status()).toBe(200)
  expect(response.request().postDataJSON()).toEqual({ revision: 1, enabled: false })
  const id = new URL(response.url()).pathname.split("/").at(-1)
  expect(await response.json()).toMatchObject({ id, name, revision: 2, enabled: false })
  await expect(dialog).toBeHidden()
  await page.reload()
  await expect(active).toContainText("Пауза")
  await active.click()
  await expect(enabled).not.toBeChecked()
  await layout(page)
}

test(`monitor ${mode} ${width}`, async ({ page }) => {
  test.setTimeout(120_000)
  page.setDefaultTimeout(15_000)
  const errors: string[] = []
  page.on("pageerror", e => errors.push(e.name))
  await page.route("**/*", route => {
    const url = new URL(route.request().url())
    if (url.origin !== origin || (mode === "live" && url.pathname.startsWith("/api/core/"))) {
      errors.push("unexpected destination")
      return route.abort()
    }
    if (/\/admin\/checks(\/[^/]+)?$/.test(url.pathname) && ["POST", "PATCH"].includes(route.request().method()) && route.request().postDataJSON().enabled !== false) {
      return route.abort()
    }
    return route.continue()
  })
  await page.goto(mode === "plain" ? "/" : "/monitor")
  await page.locator("#name").fill(admin)
  await page.locator("#password").fill(password)
  await page.locator("#code").fill(totp(secret))
  const login = page.waitForResponse(r => r.url() === `${origin}/auth/login`)
  await page.getByRole("button", { name: "Войти", exact: true }).click()
  const result = await login
  expect(result.status()).toBe(200)
  expect(Boolean((await result.json()).monitor_enabled)).toBe(mode !== "plain")
  if (mode === "live") {
    await investigate(page)
    await configure(page)
    await registration(page)
  } else {
    if (mode === "offline") {
      await expect(page.getByRole("alert").filter({ hasText: "Мониторинг недоступен" })).toBeVisible()
      const retry = page.waitForResponse(r => r.url().endsWith("/admin/overview") && r.status() === 502)
      await page.getByRole("button", { name: "Обновить", exact: true }).click()
      await retry
      await layout(page)
    } else {
      await expect(page.getByRole("heading", { name: "Сводка" })).toBeVisible()
    }
    if (width === 390) await page.getByRole("button", { name: "Меню", exact: true }).click()
    const link = page.getByRole("link", { name: "Тарифы", exact: true })
    await expect(link).toBeVisible()
    if (mode === "plain") await expect(page.getByRole("link", { name: "Мониторинг" })).toHaveCount(0)
    const plans = page.waitForResponse(r => r.url().endsWith("/api/core/v1/admin/plans"))
    await link.click()
    const response = await plans
    expect(response.status()).toBe(200)
    const list = await response.json()
    expect(Array.isArray(list)).toBe(true)
    await expect(page.getByRole("heading", { name: "Тарифы", exact: true })).toBeVisible()
    await expect(page.getByText(list.length ? list[0].name : "Тарифов пока нет", { exact: true }).filter({ visible: true }).first()).toBeVisible()
    await layout(page)
  }
  expect(errors).toEqual([])
})
