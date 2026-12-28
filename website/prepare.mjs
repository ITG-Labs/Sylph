import { cp, mkdir, writeFile } from 'node:fs/promises'
import MarkdownIt from 'markdown-it'

const markdown = new MarkdownIt({ html: false })
const headers = { Accept: 'application/vnd.github+json' }
if (process.env.GH_TOKEN) headers.Authorization = `Bearer ${process.env.GH_TOKEN}`

const releases = []
for (let page = 1; ; page++) {
  const response = await fetch(`https://api.github.com/repos/ITG-Labs/Sylph/releases?per_page=100&page=${page}`, {
    headers, signal: AbortSignal.timeout(20000)
  })
  if (!response.ok) throw new Error(`GitHub Releases: ${response.status}`)
  const batch = await response.json()
  for (const { tag_name: tag, published_at, body, draft, prerelease } of batch) {
    if (draft || prerelease || !/^v\d+\.\d+\.\d+$/.test(tag)) continue
    releases.push({ tag, date: published_at.slice(0, 10), html: markdown.render(body || '') })
  }
  if (batch.length < 100) break
}
if (!releases.length) throw new Error('В GitHub нет опубликованных версий Sylph')
releases.sort((a, b) => b.tag.localeCompare(a.tag, 'en', { numeric: true }))
await mkdir('.generated', { recursive: true })
await writeFile('.generated/releases.json', JSON.stringify(releases))
await writeFile('.generated/latest.json', JSON.stringify(releases[0].tag))
await cp('../.github/assets', 'public', { recursive: true })
