// Builds the Go + Wails v3 desktop shell: renderer -> web/dist, then wails3 build.
// Usage: npm run build:wails
import { spawnSync } from 'node:child_process'
import { existsSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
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

console.log('[build-wails] 1/2 构建渲染层 -> web/dist')
run(process.execPath, [viteBin, 'build', '--config', 'vite.wails.config.ts'])

const extraArgs = process.argv.slice(2)
console.log('[build-wails] 2/2 wails3 build (v3.1.0)' + (extraArgs.length ? ' ' + extraArgs.join(' ') : ''))
run('go', ['run', 'github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0', 'build', ...extraArgs], {
  WAILS_EXP_USE_WAKE: '1'
})