// 实时推送客户端(.scratch/ai-incident 三期,UI/UX 规范 4.2)。
//
// 后端 GET /api/v1/events 是 SSE。控制台的登录态是 Cookie + 必带的 X-AegisDB-Client 头,EventSource 设不了头,
// 所以用 fetch 读流自己按行解析。全页面共用一条连接:第一个订阅者来时连上,最后一个走时断开;断了按 2s → 30s 退避重连。
// 事件只说"什么变了"(kind / id / status),收到后各页面按自己的接口再取 —— 推送丢了也只是晚几秒,页面另有轮询兜底。
import { useEffect, useRef } from 'react'
import { sessionHeaders } from '@/lib/session'

export interface LiveEvent { kind: 'incident' | 'alert'; id: number; status?: string }
type Listener = (e: LiveEvent) => void

const listeners = new Set<Listener>()
let abort: AbortController | null = null
let retry = 2000
let timer: ReturnType<typeof setTimeout> | null = null

const base = () => `${import.meta.env.VITE_API_BASE || '/api/v1'}`

async function connect() {
  if (abort || !listeners.size) return
  const ac = new AbortController()
  abort = ac
  try {
    const res = await fetch(base() + '/events', { headers: sessionHeaders(), credentials: 'include', signal: ac.signal })
    if (!res.ok || !res.body || !(res.headers.get('content-type') || '').startsWith('text/event-stream')) throw new Error('no stream')
    retry = 2000
    const rd = res.body.getReader()
    const dec = new TextDecoder()
    let buf = ''
    for (;;) {
      const { value, done } = await rd.read()
      if (done) break
      buf += dec.decode(value, { stream: true })
      let i: number
      while ((i = buf.indexOf('\n\n')) >= 0) {
        const block = buf.slice(0, i)
        buf = buf.slice(i + 2)
        const data = block.split('\n').filter((l) => l.startsWith('data: ')).map((l) => l.slice(6)).join('\n')
        if (!data) continue
        try {
          const e = JSON.parse(data) as LiveEvent
          for (const l of [...listeners]) l(e)
        } catch { /* 坏的一条丢掉 */ }
      }
    }
  } catch { /* 断了:下面重连 */ }
  if (abort === ac) abort = null
  if (listeners.size && !ac.signal.aborted) {
    timer = setTimeout(() => { timer = null; void connect() }, retry)
    retry = Math.min(retry * 2, 30000)
  }
}

function subscribe(l: Listener) {
  listeners.add(l)
  if (!abort && !timer) void connect()
  return () => {
    listeners.delete(l)
    if (!listeners.size) {
      abort?.abort()
      abort = null
      if (timer) { clearTimeout(timer); timer = null }
    }
  }
}

/** 订阅实时事件。enabled 为假时不连(没有巡检菜单的人连了也会被拒)。 */
export function useLiveEvents(fn: Listener, enabled = true) {
  const ref = useRef(fn)
  ref.current = fn
  useEffect(() => {
    if (!enabled) return
    return subscribe((e) => ref.current(e))
  }, [enabled])
}
