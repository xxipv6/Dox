import { AUTH_DECRYPT_FAILED } from '@shared/types'

/**
 * Electron 把 ipcMain.handle 抛出的错误重新包装后送到渲染进程，message 形如：
 *   Error invoking remote method 'ssh:connect': Error: All configured authentication methods failed
 * Wails 调用同样可能带上 Error: 前缀。直接把这句话显示在界面上是给用户看内部实现。
 * 这里剥掉包装层，只留真正的原因。
 */
const IPC_WRAPPER = /^Error invoking remote method '[^']*':\s*/

function unwrapErrorText(err: unknown): string {
  const raw = err instanceof Error ? err.message : String(err)
  return raw.replace(IPC_WRAPPER, '').replace(/^Error:\s*/, '')
}

/**
 * 面向用户展示的错误文本：内部错误标记（例如已保存凭据解密失败）不暴露给用户。
 * 需要识别错误分类时用 rawErrorText，不要直接展示。
 */
export function errorText(err: unknown): string {
  return unwrapErrorText(err).split(AUTH_DECRYPT_FAILED).join('').trim()
}

/** 保留内部错误标记的原始文本，仅供错误分类/重试流程判断。 */
export function rawErrorText(err: unknown): string {
  return unwrapErrorText(err)
}
