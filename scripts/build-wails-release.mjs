/**
 * 为 Go + Wails 桌面端生成发布资产：
 *   dist/Dox-<version>-windows-amd64.exe
 *   dist/latest.yml（自更新清单：version/path/sha512/size）
 *   dist/whatsnew.json（更新说明）
 *
 * 前置：已经运行 `node scripts/build-agent.mjs` 与 `npm run build:wails`，
 * 产出 bin/dox.exe。
 */
import { createHash } from 'node:crypto'
import { copyFileSync, existsSync, mkdirSync, readFileSync, statSync, writeFileSync } from 'node:fs'
import { resolve } from 'node:path'

const root = process.cwd()
const pkg = JSON.parse(readFileSync(resolve(root, 'package.json'), 'utf8'))
const version = pkg.version
const exe = resolve(root, 'bin/dox.exe')
if (!existsSync(exe)) {
  throw new Error(`未找到 ${exe}；请先运行 npm run build:wails`)
}
const whatsnew = JSON.parse(readFileSync(resolve(root, 'src/shared/whatsnew.json'), 'utf8'))
const top = whatsnew[0]
if (!top || top.version !== version) {
  throw new Error(`whatsnew.json 首条（${top?.version ?? '无'}）与 package.json（${version}）不一致`)
}
const wailsYaml = readFileSync(resolve(root, 'wails.yaml'), 'utf8')
const wailsVersion = wailsYaml.match(/project:[\s\S]*?\n\s+version:\s*(\S+)/)?.[1]
if (wailsVersion !== version) {
  throw new Error(`wails.yaml version（${wailsVersion ?? '无'}）与 package.json（${version}）不一致`)
}

const dist = resolve(root, 'dist')
mkdirSync(dist, { recursive: true })
const assetName = `Dox-${version}-windows-amd64.exe`
const outExe = resolve(dist, assetName)
copyFileSync(exe, outExe)
const bytes = readFileSync(outExe)
const sha512 = createHash('sha512').update(bytes).digest('base64')
const size = statSync(outExe).size
const manifest = `version: ${version}\npath: ${assetName}\nsha512: ${sha512}\nsize: ${size}\n`
writeFileSync(resolve(dist, 'latest.yml'), manifest)
writeFileSync(resolve(dist, 'whatsnew.json'), JSON.stringify({ version: top.version, notes: top.notes }, null, 2) + '\n')
console.log(`release asset: dist/${assetName} (${size} bytes)`)
console.log(`sha512: ${sha512}`)
console.log(`wrote dist/latest.yml, dist/whatsnew.json (v${version}, ${top.notes.length} notes)`)