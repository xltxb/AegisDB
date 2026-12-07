// 从别处(Cmd+K 全局搜索)要求终端打开某个实例。终端页是保活的:已经挂着就直接通知它;
// 还没挂过就先记下,等它第一次显示、实例清单拉回来之后再取走。
let pending = 0
const subs = new Set<(id: number) => void>()

export function requestTerminalOpen(id: number) {
  pending = id
  subs.forEach((f) => f(id))
}

/** 取走还没处理的请求(取一次就清空)。 */
export function takeTerminalOpen(): number {
  const p = pending
  pending = 0
  return p
}

export function onTerminalOpen(f: (id: number) => void): () => void {
  subs.add(f)
  return () => { subs.delete(f) }
}
