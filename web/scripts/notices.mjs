// Writes the web UI's part of the third-party notices: each package the built UI includes (the runtime dependencies,
// and theirs, and the build tools whose own code the build puts in, intoBundle), with its licence and NOTICE files.
// `npm run build` runs it after Vite; the Go build's internal/tools/notices puts Go and its modules in front of it,
// keeping this section from its heading on.
import { readFileSync, readdirSync, writeFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const web = join(dirname(fileURLToPath(import.meta.url)), '..')
const out = join(web, '../internal/webui/dist/third-party-notices.txt')
const heading = "## The web UI's packages"

// intoBundle are build tools whose own code ends up in the built UI, without their dependencies: Tailwind's base
// styles in the CSS, and Vite's module-preload helper in the JavaScript. Their licence files are cut at a heading
// when the rest is about what the tool bundles for itself, not what it puts in the UI.
const intoBundle = { tailwindcss: undefined, vite: '# Licenses of bundled dependencies' }

// dirOf finds a package's directory as Node resolves it from `from`, by walking up its node_modules.
function dirOf(name, from) {
  const require = createRequire(join(from, 'package.json'))
  for (const base of require.resolve.paths(name) ?? []) {
    try {
      readFileSync(join(base, name, 'package.json'))
      return join(base, name)
    } catch {
      // not in this node_modules
    }
  }
  throw new Error(`${name}: not installed (run npm ci)`)
}

const found = new Map()
function walk(name, from, alone = false, cut = undefined) {
  const dir = dirOf(name, from)
  if (found.has(dir)) return
  const pkg = JSON.parse(readFileSync(join(dir, 'package.json'), 'utf8'))
  const files = readdirSync(dir)
    .filter((f) => /^(licen[cs]e|copying|notice)/i.test(f))
    .sort()
  if (files.length === 0) throw new Error(`${pkg.name} ${pkg.version} has no licence file (${dir})`)
  found.set(dir, { name: pkg.name, version: pkg.version, license: pkg.license, dir, files, cut })
  if (alone) return
  for (const dep of Object.keys(pkg.dependencies ?? {})) walk(dep, dir)
}

const root = JSON.parse(readFileSync(join(web, 'package.json'), 'utf8'))
for (const dep of Object.keys(root.dependencies ?? {})) walk(dep, web)
for (const [tool, cut] of Object.entries(intoBundle)) walk(tool, web, true, cut)

// text is a licence file's text, cut where the package says the rest isn't about what's in the UI.
function text(p, f) {
  const s = readFileSync(join(p.dir, f), 'utf8')
  const i = p.cut ? s.indexOf(p.cut) : -1
  return (i >= 0 ? s.slice(0, i) : s).trimEnd()
}

const parts = [`${heading}\n`]
for (const p of [...found.values()].sort((a, b) => a.name.localeCompare(b.name))) {
  parts.push(`### ${p.name} ${p.version}${p.license ? ` (${p.license})` : ''}\n`)
  for (const f of p.files) parts.push(`${f}:\n\n${text(p, f)}\n`)
}
writeFileSync(out, parts.join('\n') + '\n')
console.log(`notices: ${found.size} packages → ${out}`)
