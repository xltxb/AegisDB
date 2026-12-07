// 顶栏告警徽标的数据(.scratch/ai-incident 三期):活跃(firing、未静默)告警按级别的计数。
// 只给有巡检菜单的人;实时推送到了就刷新,另每 60 秒兜底拉一次。按钮本身画在 AppLayout 里(用它的样式作用域)。
import { useEffect, useState } from 'react'
import api from '@/api'
import { useEvent } from '@/hooks/useEvent'
import { useLiveEvents } from '@/hooks/useLiveEvents'
import type { AlertSummary } from '@/types'

export function useAlertSummary(enabled: boolean): AlertSummary | null {
  const [s, setS] = useState<AlertSummary | null>(null)
  const load = useEvent(async () => { try { setS(await api.alertsSummary()) } catch { /* 拿不到就不显示 */ } })
  useEffect(() => {
    if (!enabled) return
    void load()
    const p = setInterval(() => void load(), 60_000)
    return () => clearInterval(p)
  }, [enabled, load])
  useLiveEvents((e) => { if (e.kind === 'alert' || e.kind === 'incident') void load() }, enabled)
  return enabled ? s : null
}
