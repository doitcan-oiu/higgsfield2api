import { createHash } from 'node:crypto'
import { readFileSync } from 'node:fs'

const files = JSON.parse(readFileSync(new URL('./upstream-files.json', import.meta.url), 'utf8'))
for (const [path, expected] of Object.entries(files)) {
  const contents = readFileSync(new URL('../' + path, import.meta.url))
  const actual = createHash('sha256').update(contents).digest('hex')
  if (actual !== expected) throw new Error('Pinned shadcn-admin source differs: ' + path)
}
console.log('Verified ' + Object.keys(files).length + ' pinned shadcn-admin source files.')
