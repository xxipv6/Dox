/**
 * 终端隐藏 textarea 的「丢字兜底」。
 *
 * 在 macOS WKWebView + 系统自带拼音（尤其中文/中文标点模式）下，`?`（Shift+/）和
 * `@`（Shift+2）经常被输入法接管，走 IME 上屏而不是普通字符 keydown。xterm 6.0
 * 在这条路上有两个丢字漏洞：
 *
 * 1. keydown 的 keyCode === 229（输入法已处理的按键）时，CompositionHelper 不吃这个键，
 *    改在 setTimeout(0) 里对 textarea.value 做差值（_handleAnyTextareaChanges）。一旦此刻
 *    内部 _isComposing 仍为 true（前一个拼音组合还没完全结束，或状态卡住），差值会被静默丢弃。
 * 2. 只要 keydown 没有 preventDefault（`?`/`@` 经 IME 处理、Option 三级修饰键、死键组合后
 *    紧跟的普通字符等），浏览器随后往隐藏 textarea 插入文本并派发 input(insertText)：
 *    若 keypress 没触发或 charCode=0（xterm 的 _keyPress 里 cancel 因 cancelEvents=false
 *    是空操作），而 xterm 的 _inputEvent 又因为 `ev.composed && _keyDownSeen` 拒收这条
 *    input —— 字符就两头都没发出去，永远到不了 term.onData。
 *
 * 这里的做法不改 xterm 内部状态、不拦截正常按键（避免破坏它的快捷键与 readline 控制字符），
 * 只接住「浏览器确实把文本插进了 textarea、但 xterm 没有为此发出对应数据」的那部分：
 *
 * - 每次 keydown（在容器捕获阶段、先于 xterm 的目标监听器）开启一个输入周期；
 * - 通过 term.onData 记录 xterm 自己实际发出的字符串（同步触发）；
 * - 收到 `inputType` 为插入文本且不在 composition 中的 input 事件后，延后到本轮所有
 *   setTimeout(0) 定时器（xterm 的差值 / compositionend 补发）都执行完再核对：
 *     - xterm 已经在这一周期里发过同样的文本 → 视为已处理，不重复发送；
 *     - 没找到对应的发送记录 → 说明 xterm 把它丢了，由兜底补发，并清掉隐藏 textarea
 *       里残留的这段文本，免得污染后续 composition 的位置计算。
 */

export interface DroppedInputRecoveryOptions {
  /** 兜底确认 xterm 丢字后的投递函数（与 term.onData 的发送路径一致） */
  deliver: (text: string) => void
  /**
   * 调度核对用的延时函数。默认 setTimeout(fn, delayMs)：delayMs 取 15ms，按浏览器定时器
   * 以到期时间排序的规则，必然晚于当前事件轮里 xterm 排的 setTimeout(0)（包括 input 之后
   * 才触发的 compositionend 补发），而人手两次击键间隔远大于 15ms，核对周期互不串扰。
   * 测试可注入可控调度器。
   */
  schedule?: (fn: () => void, delayMs: number) => void
}

interface InputCycle {
  /** xterm 在本周期内通过 onData 发出的文本 */
  emissions: string[]
  /** 已被某次 input 核对消费掉的下标，避免连续敲两个相同字符时串账 */
  consumed: boolean[]
}

const DEFAULT_DELAY_MS = 15

export class DroppedInputRecovery {
  private readonly deliver: (text: string) => void
  private readonly schedule: (fn: () => void, delayMs: number) => void
  private currentCycle: InputCycle | null = null
  private disposed = false

  constructor(options: DroppedInputRecoveryOptions) {
    this.deliver = options.deliver
    this.schedule =
      options.schedule ?? ((fn, delayMs) => { setTimeout(fn, delayMs) })
  }

  /** 在新的 keydown 最前面（先于 xterm 的 keydown 处理）开启一个新周期 */
  beginKeydown(): void {
    this.currentCycle = { emissions: [], consumed: [] }
  }

  /** 记录一次 xterm 自身的 onData 发射（由 term.onData 回调调用） */
  recordEmitted(text: string): void {
    if (this.disposed || !text) return
    if (!this.currentCycle) this.currentCycle = { emissions: [], consumed: [] }
    this.currentCycle.emissions.push(text)
    this.currentCycle.consumed.push(false)
  }

  /**
   * 处理隐藏 textarea 上的一次文本插入。
   * 调用方需保证只在 `inputType` 为文本插入且 `!ev.isComposing` 时调用。
   */
  handleInsertedText(text: string): void {
    if (this.disposed || !text) return
    const cycle = this.currentCycle ?? { emissions: [], consumed: [] }
    this.currentCycle = cycle
    this.schedule(() => this.flush(cycle, text), DEFAULT_DELAY_MS)
  }

  dispose(): void {
    this.disposed = true
    this.currentCycle = null
  }

  private flush(cycle: InputCycle, text: string): void {
    if (this.disposed) return

    // 1) 单条发射精确匹配（绝大多数情况：keydown/keypress/229 diff 补发已发出）
    for (let i = 0; i < cycle.emissions.length; i++) {
      if (!cycle.consumed[i] && cycle.emissions[i] === text) {
        cycle.consumed[i] = true
        return
      }
    }

    // 2) 本周期内所有尚未消费的发射拼接后恰好等于插入文本（拆包补发的情况）
    let remaining = ''
    const indices: number[] = []
    for (let i = 0; i < cycle.emissions.length; i++) {
      if (!cycle.consumed[i]) {
        remaining += cycle.emissions[i]
        indices.push(i)
      }
    }
    if (indices.length > 0 && remaining === text) {
      for (const i of indices) cycle.consumed[i] = true
      return
    }

    // 3) xterm 没有发出这段文本 —— 判定为丢字，由兜底补发
    this.deliver(text)
  }
}

export interface AttachInputFallbackOptions extends DroppedInputRecoveryOptions {
  /** 终端外层容器（捕获阶段监听 keydown，先于 xterm 挂在 textarea 上的监听器） */
  container: HTMLElement
  /** 只需暴露 textarea 的最小 Terminal 接口，便于测试 */
  terminal: { readonly textarea: HTMLTextAreaElement | undefined }
}

/**
 * 把 DroppedInputRecovery 挂到 xterm 的 DOM 上，返回解绑函数。
 * 监听器只观察、不 preventDefault / stopPropagation，因此不会干扰 xterm 与系统菜单。
 */
export function attachTerminalInputFallback(options: AttachInputFallbackOptions): {
  recordXtermData: (text: string) => void
  dispose: () => void
} {
  const recovery = new DroppedInputRecovery(options)
  const textarea = options.terminal.textarea

  const onKeydownCapture = (): void => recovery.beginKeydown()
  options.container.addEventListener('keydown', onKeydownCapture, true)

  const onInput = (ev: Event): void => {
    const e = ev as InputEvent
    if (e.inputType !== 'insertText' && e.inputType !== 'insertFromComposition') return
    if (e.isComposing || !e.data) return
    recovery.handleInsertedText(e.data)
  }
  textarea?.addEventListener('input', onInput, false)

  // 不同步清空 textarea：xterm 排在后面的 setTimeout(0) 差值与 composition 补发还要读它。
  // 非 composing 下残留的旧文本也是下次 229 差值的 oldValue 前缀，会被差值自然减掉，不会多发。
  return {
    recordXtermData: (text: string) => recovery.recordEmitted(text),
    dispose: () => {
      recovery.dispose()
      options.container.removeEventListener('keydown', onKeydownCapture, true)
      textarea?.removeEventListener('input', onInput, false)
    }
  }
}
