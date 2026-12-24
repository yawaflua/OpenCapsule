import { describe, expect, test } from 'bun:test'
import { formatBytes, initials, isModerator, projectStatus, slugify } from './utils'
import { setLocale, translate } from './lib/i18n'
import { parsePluginArchive } from './lib/zip'

function makeStoredZip(files: Record<string, string>): ArrayBuffer {
  const enc = new TextEncoder()
  const localParts: Uint8Array[] = []
  const centralParts: Uint8Array[] = []
  let offset = 0

  for (const [name, content] of Object.entries(files)) {
    const nameBytes = enc.encode(name)
    const dataBytes = enc.encode(content)
    const local = new Uint8Array(30 + nameBytes.length + dataBytes.length)
    const lv = new DataView(local.buffer)
    lv.setUint32(0, 0x04034b50, true)
    lv.setUint16(4, 20, true)
    lv.setUint16(8, 0, true)
    lv.setUint32(18, dataBytes.length, true)
    lv.setUint32(22, dataBytes.length, true)
    lv.setUint16(26, nameBytes.length, true)
    local.set(nameBytes, 30)
    local.set(dataBytes, 30 + nameBytes.length)
    localParts.push(local)

    const central = new Uint8Array(46 + nameBytes.length)
    const cv = new DataView(central.buffer)
    cv.setUint32(0, 0x02014b50, true)
    cv.setUint16(4, 20, true)
    cv.setUint16(6, 20, true)
    cv.setUint16(10, 0, true)
    cv.setUint32(20, dataBytes.length, true)
    cv.setUint32(24, dataBytes.length, true)
    cv.setUint16(28, nameBytes.length, true)
    cv.setUint32(42, offset, true)
    central.set(nameBytes, 46)
    centralParts.push(central)

    offset += local.length
  }

  const cdSize = centralParts.reduce((sum, p) => sum + p.length, 0)
  const eocd = new Uint8Array(22)
  const ev = new DataView(eocd.buffer)
  ev.setUint32(0, 0x06054b50, true)
  ev.setUint16(8, centralParts.length, true)
  ev.setUint16(10, centralParts.length, true)
  ev.setUint32(12, cdSize, true)
  ev.setUint32(16, offset, true)

  const total = offset + cdSize + eocd.length
  const out = new Uint8Array(total)
  let pos = 0
  for (const p of [...localParts, ...centralParts, eocd]) {
    out.set(p, pos)
    pos += p.length
  }
  return out.buffer
}

setLocale('ru')

describe('domain presentation helpers', () => {
  test('creates backend-compatible slugs', () => {
    expect(slugify(' World Sync 2 ')).toBe('world-sync-2')
    expect(slugify('Привет Marusya')).toBe('marusya')
  })

  test('formats archive sizes', () => {
    expect(formatBytes(1024)).toBe('1.0 КБ')
    expect(formatBytes(2 * 1024 * 1024)).toBe('2.0 МБ')
  })

  test('switches interface copy and locale-sensitive units to English', () => {
    setLocale('en')
    expect(translate('Каталог')).toBe('Discover')
    expect(translate('Результаты для «{query}»', { query: 'sync' })).toBe('Results for “sync”')
    expect(formatBytes(1024)).toBe('1.0 KB')
    setLocale('ru')
  })

  test('recognises moderation access', () => {
    expect(isModerator(['USER_ROLE_USER'])).toBe(false)
    expect(isModerator(['USER_ROLE_USER', 'USER_ROLE_MODERATOR'])).toBe(true)
    expect(isModerator(['USER_ROLE_ADMIN'])).toBe(true)
  })

  test('covers every project lifecycle state used by the UI', () => {
    expect(projectStatus.PROJECT_STATUS_DRAFT.label).toBe('Черновик')
    expect(projectStatus.PROJECT_STATUS_PENDING_REVIEW.tone).toBe('warning')
    expect(projectStatus.PROJECT_STATUS_PUBLISHED.tone).toBe('success')
    expect(projectStatus.PROJECT_STATUS_REJECTED.tone).toBe('error')
  })

  test('builds compact project initials', () => {
    expect(initials('bridge')).toBe('BR')
    expect(initials('')).toBe('BM')
  })

  test('parses plugin.json and README.md from ZIP archives', async () => {
    const zip = makeStoredZip({
      'plugin.json': JSON.stringify({
        id: 'nikgob',
        version: '0.2.5',
        description: 'music.nikgob integration',
        server: { command: ['./nikgob-server'] },
        agent: { command: ['./nikgob-agent'] },
      }),
      'README.md': '# NikGob\n',
    })
    const parsed = await parsePluginArchive(zip)
    expect(parsed.id).toBe('nikgob')
    expect(parsed.version).toBe('0.2.5')
    expect(parsed.environment).toBe('PLUGIN_ENVIRONMENT_BOTH')
    expect(parsed.readme).toBe('# NikGob\n')
  })
})
