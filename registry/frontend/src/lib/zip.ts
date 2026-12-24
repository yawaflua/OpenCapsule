import type { PluginEnvironment } from '../types'

export interface ParsedPluginArchive {
  id: string
  version: string
  name: string
  description: string
  authors: string[]
  licenses: string[]
  environment: PluginEnvironment
  readme: string
}

const EOCD_SIG = 0x06054b50
const CD_SIG = 0x02014b50
const LFH_SIG = 0x04034b50

async function inflateRaw(compressed: Uint8Array): Promise<Uint8Array> {
  const ds = new DecompressionStream('deflate-raw')
  const writer = ds.writable.getWriter()
  await writer.write(compressed as BufferSource)
  await writer.close()
  const chunks: Uint8Array[] = []
  const reader = ds.readable.getReader()
  let total = 0
  for (;;) {
    const { value, done } = await reader.read()
    if (done) break
    chunks.push(value)
    total += value.byteLength
  }
  const out = new Uint8Array(total)
  let offset = 0
  for (const chunk of chunks) {
    out.set(chunk, offset)
    offset += chunk.byteLength
  }
  return out
}

interface ZipEntry {
  name: string
  method: number
  compressedSize: number
  localHeaderOffset: number
}

function listZipEntries(bytes: Uint8Array): ZipEntry[] {
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength)
  const minOffset = Math.max(0, bytes.byteLength - 65557)
  let eocd = -1
  for (let i = bytes.byteLength - 22; i >= minOffset; i--) {
    if (view.getUint32(i, true) === EOCD_SIG) {
      eocd = i
      break
    }
  }
  if (eocd < 0) throw new Error('Архив не является корректным ZIP-файлом.')

  const entryCount = view.getUint16(eocd + 10, true)
  const cdOffset = view.getUint32(eocd + 16, true)
  const decoder = new TextDecoder('utf-8')
  const entries: ZipEntry[] = []
  let pos = cdOffset
  for (let i = 0; i < entryCount && pos + 46 <= bytes.byteLength; i++) {
    if (view.getUint32(pos, true) !== CD_SIG) break
    const method = view.getUint16(pos + 10, true)
    const compressedSize = view.getUint32(pos + 20, true)
    const nameLen = view.getUint16(pos + 28, true)
    const extraLen = view.getUint16(pos + 30, true)
    const commentLen = view.getUint16(pos + 32, true)
    const localHeaderOffset = view.getUint32(pos + 42, true)
    const name = decoder.decode(bytes.subarray(pos + 46, pos + 46 + nameLen))
    entries.push({ name, method, compressedSize, localHeaderOffset })
    pos += 46 + nameLen + extraLen + commentLen
  }
  return entries
}

async function readZipEntryText(bytes: Uint8Array, entry: ZipEntry): Promise<string> {
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength)
  const off = entry.localHeaderOffset
  if (off + 30 > bytes.byteLength || view.getUint32(off, true) !== LFH_SIG) {
    throw new Error('Повреждённый заголовок файла в ZIP-архиве.')
  }
  const nameLen = view.getUint16(off + 26, true)
  const extraLen = view.getUint16(off + 28, true)
  const dataStart = off + 30 + nameLen + extraLen
  const slice = bytes.subarray(dataStart, dataStart + entry.compressedSize)
  let raw: Uint8Array
  if (entry.method === 0) {
    raw = slice
  } else if (entry.method === 8) {
    raw = await inflateRaw(slice)
  } else {
    throw new Error(`Неподдерживаемый метод сжатия ZIP (${entry.method}).`)
  }
  return new TextDecoder('utf-8').decode(raw)
}

function asStringList(value: unknown): string[] {
  if (typeof value === 'string') {
    return value
      .split(',')
      .map((item) => item.trim())
      .filter(Boolean)
  }
  if (Array.isArray(value)) {
    return value
      .filter((item): item is string => typeof item === 'string')
      .map((item) => item.trim())
      .filter(Boolean)
  }
  return []
}

export async function parsePluginArchive(input: ArrayBuffer): Promise<ParsedPluginArchive> {
  const bytes = new Uint8Array(input)
  const entries = listZipEntries(bytes)

  const roots = new Set<string>()
  let manifestEntry: ZipEntry | null = null
  let readmeEntry: ZipEntry | null = null

  for (const entry of entries) {
    const clean = entry.name.replace(/^\.\//, '')
    if (!clean || clean.endsWith('/')) continue
    const slashIdx = clean.indexOf('/')
    roots.add(slashIdx >= 0 ? clean.slice(0, slashIdx) : clean)
    const parts = clean.split('/')
    const base = parts[parts.length - 1]
    if (parts.length === 1 || parts.length === 2) {
      if (base === 'plugin.json' && (!manifestEntry || parts.length === 1)) {
        manifestEntry = entry
      } else if (base.toLowerCase() === 'readme.md' && (!readmeEntry || parts.length === 1)) {
        readmeEntry = entry
      }
    }
  }

  if (!manifestEntry) {
    throw new Error('В архиве не найден plugin.json в корне или в единственной папке.')
  }
  const cleanManifestPath = manifestEntry.name.replace(/^\.\//, '')
  if (cleanManifestPath.includes('/') && roots.size !== 1) {
    throw new Error('plugin.json должен лежать в корне архива или в единственной папке.')
  }

  const rawManifest = await readZipEntryText(bytes, manifestEntry)
  let parsed: Record<string, unknown>
  try {
    parsed = JSON.parse(rawManifest) as Record<string, unknown>
  } catch {
    throw new Error('Не удалось разобрать plugin.json в архиве.')
  }

  const hasServer = parsed.server != null
  const hasAgent = parsed.agent != null
  let environment: PluginEnvironment = 'PLUGIN_ENVIRONMENT_UNSPECIFIED'
  if (hasServer && hasAgent) environment = 'PLUGIN_ENVIRONMENT_BOTH'
  else if (hasServer) environment = 'PLUGIN_ENVIRONMENT_SERVER'
  else if (hasAgent) environment = 'PLUGIN_ENVIRONMENT_AGENT'

  let readme = ''
  if (readmeEntry) {
    try {
      readme = await readZipEntryText(bytes, readmeEntry)
    } catch {
      readme = ''
    }
  }

  return {
    id: typeof parsed.id === 'string' ? parsed.id.trim() : '',
    version: typeof parsed.version === 'string' ? parsed.version.trim() : '',
    name: typeof parsed.name === 'string' ? parsed.name.trim() : '',
    description: typeof parsed.description === 'string' ? parsed.description.trim() : '',
    authors: asStringList(parsed.authors ?? parsed.author),
    licenses: asStringList(parsed.licenses ?? parsed.license),
    environment,
    readme,
  }
}
