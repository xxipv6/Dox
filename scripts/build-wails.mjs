// Builds the Go + Wails v3 desktop shell: renderer -> web/dist, then wails3 build.
// Usage: npm run build:wails
import { spawnSync } from 'node:child_process'
import { cpSync, existsSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..')

function run(cmd, args, env = {}) {
  const res = spawnSync(cmd, args, {
    cwd: root,
    stdio: 'inherit',
    env: { ...process.env, ...env }
  })
  if (res.error) {
    console.error(`[build-wails] 无法执行 ${cmd}: ${res.error.message}`)
    process.exit(1)
  }
  if (res.status !== 0) process.exit(res.status ?? 1)
}

const viteBin = resolve(root, 'node_modules/vite/bin/vite.js')
if (!existsSync(viteBin)) {
  console.error('[build-wails] 未找到 node_modules/vite，请先安装项目依赖')
  process.exit(1)
}

const extraArgs = process.argv.slice(2)
const targetArgIndex = extraArgs.findIndex((arg) => arg === '-targets' || arg === '--targets')
const targetValue =
  targetArgIndex >= 0 && extraArgs[targetArgIndex + 1]
    ? extraArgs[targetArgIndex + 1]
    : (extraArgs.find((arg) => arg.startsWith('-targets=') || arg.startsWith('--targets='))?.split('=')[1] ?? '')
const darwinTargets = targetValue.split(',').filter((target) => target.trim().startsWith('darwin/'))
const wantsDMG = extraArgs.some((arg, index) => {
  if (arg === '-formats' || arg === '--formats') return extraArgs[index + 1]?.split(',').includes('dmg')
  if (arg.startsWith('-formats=') || arg.startsWith('--formats=')) return arg.split('=')[1].split(',').includes('dmg')
  return false
})

console.log('[build-wails] 1/2 构建渲染层 -> web/dist')
run(process.execPath, [viteBin, 'build', '--config', 'vite.wails.config.ts'])

console.log('[build-wails] 2/2 wails3 build (v3.1.0)' + (extraArgs.length ? ' ' + extraArgs.join(' ') : ''))
run('go', ['run', 'github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0', 'build', ...extraArgs], {
  WAILS_EXP_USE_WAKE: '1'
})

// Wails v3.1.0 always stages its bundled default Assets.car (the Wails "W"
// icon) and sets CFBundleIconName=appicon, which makes modern macOS prefer
// that catalog over the icons.icns generated from project.icon. Remove both
// from the assembled .app so Finder/Dock use our Dox icons.icns instead.
function patchMacApp(appDir) {
  if (!existsSync(appDir)) return
  rmSync(join(appDir, 'Contents', 'Resources', 'Assets.car'), { force: true })
  const plistPath = join(appDir, 'Contents', 'Info.plist')
  if (existsSync(plistPath)) {
    const before = readFileSync(plistPath, 'utf8')
    const after = before.replace(/\s*<key>CFBundleIconName<\/key>\s*<string>[^<]*<\/string>\s*/g, '\n\t\t')
    if (after !== before) writeFileSync(plistPath, after)
  }
  console.log('[build-wails] patched macOS icon resources:', appDir)
}

if (darwinTargets.length > 0) {
  const built = []
  for (const target of darwinTargets) {
    const [, arch = ''] = target.trim().split('/')
    const buildDir = resolve(root, `.wails/build/default/darwin-${arch || 'arm64'}`)
    const artifactsApp = join(buildDir, 'artifacts', 'dox.app')
    const packageApp = join(buildDir, 'package', 'dmg', 'output', 'dox.app')
    const binApp = resolve(root, 'bin', 'dox.app')

    if (existsSync(artifactsApp)) {
      rmSync(binApp, { recursive: true, force: true })
      cpSync(artifactsApp, binApp, { recursive: true })
    } else if (!existsSync(binApp) && existsSync(packageApp)) {
      cpSync(packageApp, binApp, { recursive: true })
    }
    for (const appDir of [binApp, artifactsApp, packageApp]) patchMacApp(appDir)
    built.push({ arch: arch || 'arm64', buildDir })
  }

  if (wantsDMG) {
    for (const { arch, buildDir } of built) {
      const assetsDir = join(buildDir, 'assets', 'darwin')
      const binDmg = resolve(root, 'bin', 'dox.dmg')
      rmSync(binDmg, { force: true })
      const args = [
        'run',
        'github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0',
        'tool',
        'package',
        '--format',
        'dmg',
        '--name',
        'dox',
        '--out',
        'bin',
        '--window-width',
        '540',
        '--window-height',
        '380'
      ]
      const background = join(assetsDir, 'dmg-background.png')
      const volumeIcon = join(assetsDir, 'icons.icns')
      const fileIcon = join(assetsDir, 'dmg-file-icon.icns')
      if (existsSync(background)) args.push('--background', background)
      if (existsSync(volumeIcon)) args.push('--volume-icon', volumeIcon)
      if (existsSync(fileIcon)) args.push('--file-icon', fileIcon)
      console.log(`[build-wails] 3/3 生成 macOS DMG (patched icons, ${arch})`)
      run('go', args, { WAILS_EXP_USE_WAKE: '1' })
      const artifactDmg = join(buildDir, 'artifacts', 'dox.dmg')
      cpSync(binDmg, artifactDmg)
    }
  }
}
