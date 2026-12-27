import assert from 'node:assert/strict'
import test from 'node:test'
import { DroppedInputRecovery, attachTerminalInputFallback } from './terminalInputFallback.ts'

/** 手动推进的定时器队列，按 (delay, 入队顺序) 模拟浏览器 setTimeout 到期顺序 */
function createManualScheduler() {
  const queue = []
  let seq = 0
  return {
    schedule: (fn, delay = 0) => queue.push({ fn, delay, seq: seq++ }),
    drain: () => {
      queue.sort((a, b) => a.delay - b.delay || a.seq - b.seq)
      while (queue.length > 0) queue.shift().fn()
    }
  }
}

test('xterm 正常在 keydown 发出字符且 preventDefault 时没有 input，不补发', () => {
  const delivered = []
  const timers = createManualScheduler()
  const recovery = new DroppedInputRecovery({ deliver: (t) => delivered.push(t), schedule: timers.schedule })

  recovery.beginKeydown()
  recovery.recordEmitted('?') // xterm keydown 内同步 triggerDataEvent
  timers.drain()
  assert.deepEqual(delivered, [])
})

test('229 差值定时器晚于 input 调度但仍发对了字：核对时已发射则不双发', () => {
  const delivered = []
  const timers = createManualScheduler()
  const recovery = new DroppedInputRecovery({ deliver: (t) => delivered.push(t), schedule: timers.schedule })

  recovery.beginKeydown()
  // 模拟顺序：input 到达（先排 15ms 兜底核对）→ 同一轮里 xterm 排了 0ms 定时器随后发 '@'，
  // 到期顺序上 xterm 的 0ms 定时器先于 15ms 核对执行 → 不应双发
  recovery.handleInsertedText('@')
  timers.schedule(() => recovery.recordEmitted('@'), 0)
  timers.drain()

  assert.deepEqual(delivered, [])
})

test('229 差值因 _isComposing 被吞时兜底补发 ?（系统拼音典型丢字场景）', () => {
  const delivered = []
  const timers = createManualScheduler()
  const recovery = new DroppedInputRecovery({ deliver: (t) => delivered.push(t), schedule: timers.schedule })

  recovery.beginKeydown()
  // xterm 的 keyCode 229 处理返回 false，input 被它忽略，setTimeout 差值因 _isComposing 什么也没发
  recovery.handleInsertedText('?')
  timers.drain()

  assert.deepEqual(delivered, ['?'])
})

test('229 差值算出错（没发或发了空）时兜底补发，不误吞', () => {
  const delivered = []
  const timers = createManualScheduler()
  const recovery = new DroppedInputRecovery({ deliver: (t) => delivered.push(t), schedule: timers.schedule })

  recovery.beginKeydown()
  recovery.handleInsertedText('@')
  timers.schedule(() => { /* xterm diff 为空，triggerDataEvent 未触发 */ })
  timers.drain()

  assert.deepEqual(delivered, ['@'])
})

test('Option 三级修饰键 keypress charCode=0 未发字、input 被拒收时兜底补发', () => {
  const delivered = []
  const timers = createManualScheduler()
  const recovery = new DroppedInputRecovery({ deliver: (t) => delivered.push(t), schedule: timers.schedule })

  recovery.beginKeydown()
  // Option+L（某些布局的 @）_isThirdLevelShift 直接 return true，keypress charCode=0 没发
  recovery.handleInsertedText('@')
  timers.drain()
  assert.deepEqual(delivered, ['@'])
})

test('keypress 已发出字符但浏览器仍触发 input 时按精确匹配去重', () => {
  const delivered = []
  const timers = createManualScheduler()
  const recovery = new DroppedInputRecovery({ deliver: (t) => delivered.push(t), schedule: timers.schedule })

  recovery.beginKeydown()
  // _isThirdLevelShift 走 keypress：xterm 发出了 '@'，但 keypress 未 preventDefault → 又有 input
  recovery.recordEmitted('@')
  recovery.handleInsertedText('@')
  timers.drain()
  assert.deepEqual(delivered, [])
})

test('连续快速输入两个相同字符时按条消费，不会多吞也不会少发', () => {
  const delivered = []
  const timers = createManualScheduler()
  const recovery = new DroppedInputRecovery({ deliver: (t) => delivered.push(t), schedule: timers.schedule })

  // 第一次 xterm 正常发了，input 也被 xterm 正常处理（同步 onData）
  recovery.beginKeydown()
  recovery.recordEmitted('@')
  recovery.handleInsertedText('@')
  timers.drain()

  // 第二次同一周期逻辑：xterm 只发了一次，但出现两次 input（第二次丢了）
  recovery.beginKeydown()
  recovery.recordEmitted('@')
  recovery.handleInsertedText('@')
  recovery.handleInsertedText('@')
  timers.drain()

  // 净效果：第一次消费掉匹配项，第二次发现没有可匹配的剩余发射 → 只补一次
  assert.deepEqual(delivered, ['@'])

  // 连续两个都被 xterm 漏掉：两次都补发
  recovery.beginKeydown()
  recovery.handleInsertedText('?')
  recovery.handleInsertedText('?')
  timers.drain()
  assert.deepEqual(delivered, ['@', '?', '?'])
})

test('拆成多条 onData 发射时按拼接结果去重', () => {
  const delivered = []
  const timers = createManualScheduler()
  const recovery = new DroppedInputRecovery({ deliver: (t) => delivered.push(t), schedule: timers.schedule })

  recovery.beginKeydown()
  recovery.recordEmitted('a')
  recovery.recordEmitted('b')
  recovery.handleInsertedText('ab')
  timers.drain()
  assert.deepEqual(delivered, [])
})

test('dispose 后不再补发', () => {
  const delivered = []
  const timers = createManualScheduler()
  const recovery = new DroppedInputRecovery({ deliver: (t) => delivered.push(t), schedule: timers.schedule })

  recovery.handleInsertedText('@')
  recovery.dispose()
  timers.drain()
  assert.deepEqual(delivered, [])
})

test('DOM 绑定：过滤非文本插入与 composing 中的 input，卸载时移除监听', () => {
  const delivered = []
  const timers = createManualScheduler()
  const listeners = { keydown: [], input: [] }
  const container = {
    addEventListener: (type, fn, capture) => {
      if (type === 'keydown' && capture) listeners.keydown.push(fn)
    },
    removeEventListener: (type, fn, capture) => {
      if (type === 'keydown' && capture) listeners.keydown = listeners.keydown.filter((f) => f !== fn)
    }
  }
  const textarea = {
    addEventListener: (type, fn, capture) => {
      if (type === 'input' && !capture) listeners.input.push(fn)
    },
    removeEventListener: (type, fn, capture) => {
      if (type === 'input' && !capture) listeners.input = listeners.input.filter((f) => f !== fn)
    }
  }

  const handle = attachTerminalInputFallback({
    container,
    terminal: { textarea },
    deliver: (t) => delivered.push(t),
    schedule: timers.schedule
  })
  assert.equal(listeners.keydown.length, 1)
  assert.equal(listeners.input.length, 1)

  const fireInput = (inputType, data, isComposing = false) => {
    for (const fn of listeners.input) fn({ inputType, data, isComposing })
  }

  // 粘贴不经过兜底
  fireInput('insertFromPaste', '@')
  // composition 进行中的 text 交给 xterm CompositionHelper
  fireInput('insertText', '@', true)
  timers.drain()
  assert.deepEqual(delivered, [])

  // 普通 keydown 后被丢弃的插入 → 补发
  for (const fn of listeners.keydown) fn()
  fireInput('insertText', '?')
  timers.drain()
  assert.deepEqual(delivered, ['?'])

  handle.dispose()
  assert.equal(listeners.keydown.length, 0)
  assert.equal(listeners.input.length, 0)
})
