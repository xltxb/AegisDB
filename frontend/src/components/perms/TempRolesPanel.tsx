// 权限 · 临时角色(#477):全部临时角色,可按状态筛;平台管理员可撤销还没结束的。
import { useState } from 'react'
import clsx from 'clsx'
import { Ban } from 'lucide-react'
import api from '@/api'
import { useUIStore } from '@/stores/ui'
import { useI18n } from '@/hooks/useI18n'
import { useEvent } from '@/hooks/useEvent'
import { useMountEffect, useUpdateEffect } from '@/hooks/effects'
import type { TempRoleRow } from '@/types'
import './QueryGrantsPanel.scoped.css'

const STATUSES = ['active', 'expired', 'revoked', ''] as const
const stamp = (s: string) => (s ? s.slice(0, 16).replace('T', ' ') : '—')

export default function TempRolesPanel({ isAdmin }: { isAdmin: boolean }) {
  const { t } = useI18n()
  const [items, setItems] = useState<TempRoleRow[]>([])
  const [loading, setLoading] = useState(true)
  const [status, setStatus] = useState<string>('active')

  const load = useEvent(async () => {
    setLoading(true)
    try { setItems(await api.tempRoles(status)) } catch (e) { useUIStore.getState().notifyError(e, t('loadFailed')) } finally { setLoading(false) }
  })
  useMountEffect(() => { void load() })
  useUpdateEffect(() => { void load() }, [status])

  async function revoke(g: TempRoleRow) {
    const reason = window.prompt(t('trRevokePrompt', { user: g.userName || g.email, role: g.roleName }))
    if (reason === null) return
    const ui = useUIStore.getState()
    try {
      await api.revokeTempRole(g.id, reason.trim())
      ui.notify(t('trRevoked'), 'success')
      await load()
    } catch (e) { ui.notifyError(e, t('actionFailed')) }
  }

  return (
    <div className="qgp" data-testid="temproles-panel">
      <div className="qgf">
        <select value={status} onChange={(e) => setStatus(e.target.value)} className="qgsel" data-testid="tr-status">
          {STATUSES.map((s) => <option key={s} value={s}>{s ? t('trSt_' + s) : t('qgAll')}</option>)}
        </select>
      </div>
      <div className="qgt">
        <div className="qgh"><span>{t('qgColUser')}</span><span>{t('trColRole')}</span><span>{t('trColDays')}</span><span>{t('qgColPeriod')}</span><span>{t('trColSource')}</span><span>{t('qgColStatus')}</span></div>
        {!loading && !items.length && <div className="qgempty">{t('trEmpty')}</div>}
        {items.map((g) => (
          <div key={g.id} className="qgr" data-testid="tr-row">
            <div className="cell"><div className="b nm">{g.userName || g.email}</div><div className="s nm">{g.email}</div></div>
            <div className="cell"><div className="b nm">{g.roleName}</div><div className="s nm">{g.reason}</div></div>
            <div className="cell s">{t('trDaysN', { n: g.days })}</div>
            <div className="cell s">{stamp(g.startsAt)} ~ {stamp(g.endsAt)}</div>
            <div className="cell"><div className="s nm mono">{g.apNo || '—'}</div><div className="s nm">{g.status === 'revoked' ? g.revokedBy : g.approver || '—'}</div></div>
            <div className="cell st">
              <span className={clsx('pill', g.status)}>{t('trSt_' + g.status)}</span>
              {isAdmin && g.status === 'active' && (
                <button className="rv" title={t('trRevoke')} data-testid="tr-revoke" onClick={() => revoke(g)}><Ban size={13} /></button>
              )}
            </div>
          </div>
        ))}
      </div>
    </div>
  )
}
