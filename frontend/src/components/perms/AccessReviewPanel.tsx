// 权限 · 复核(#479):每个人此刻持有的权限 —— 角色、单独设的实例标签、临时角色、查询授权,以及最近登录 / 执行。
// 可只看很久没用的账号、只看快到期的授权;导出 CSV(服务端记审计)。
import { useState } from 'react'
import clsx from 'clsx'
import { Download } from 'lucide-react'
import VButton from '@/components/common/VButton'
import api from '@/api'
import { saveBlob } from '@/lib/download'
import { useUIStore } from '@/stores/ui'
import { useI18n } from '@/hooks/useI18n'
import { useMountEffect } from '@/hooks/effects'
import type { AccessReviewData } from '@/types'
import './AccessReviewPanel.scoped.css'

const day = (s?: string) => (s ? s.slice(0, 10) : '—')
type Filter = 'all' | 'stale' | 'expiring'

export default function AccessReviewPanel() {
  const { t, locale } = useI18n()
  const [data, setData] = useState<AccessReviewData | null>(null)
  const [filter, setFilter] = useState<Filter>('all')
  const [kw, setKw] = useState('')

  useMountEffect(() => {
    api.accessReview().then(setData).catch((e) => useUIStore.getState().notifyError(e, t('loadFailed')))
  })

  async function exportCsv() {
    try {
      saveBlob(await api.accessReviewExport(locale === 'en' ? 'en' : 'zh'), `access-review-${new Date().toISOString().slice(0, 10)}.csv`)
    } catch (e) { useUIStore.getState().notifyError(e, t('exportFailed')) }
  }

  const q = kw.trim().toLowerCase()
  const rows = (data?.rows ?? []).filter((r) =>
    (filter === 'all' || (filter === 'stale' ? r.stale : r.expiring)) &&
    (!q || r.name.toLowerCase().includes(q) || r.email.toLowerCase().includes(q) || r.dept.toLowerCase().includes(q)))

  return (
    <div className="qgp" data-testid="review-panel">
      <div className="qgf">
        <div className="qgsearch"><input value={kw} onChange={(e) => setKw(e.target.value)} placeholder={t('arSearch')} data-testid="ar-search" /></div>
        <div className="archips">
          {(['all', 'stale', 'expiring'] as Filter[]).map((f) => (
            <button key={f} className={clsx('archip', filter === f && 'on')} onClick={() => setFilter(f)} data-testid={'ar-f-' + f}>
              {t('arF_' + f, { n: data?.staleDays ?? 90 })}
              <span className="arn">{f === 'all' ? data?.rows.length ?? 0 : (data?.rows ?? []).filter((r) => (f === 'stale' ? r.stale : r.expiring)).length}</span>
            </button>
          ))}
        </div>
        <VButton variant="secondary" height="32px" className="qgnew" onClick={exportCsv} data-testid="ar-export"><Download size={14} />{t('arExport')}</VButton>
      </div>
      <div className="qgt">
        <div className="qgh arg"><span>{t('arColUser')}</span><span>{t('arColRoles')}</span><span>{t('arColTemp')}</span><span>{t('arColGrants')}</span><span>{t('arColActive')}</span></div>
        {data && !rows.length && <div className="qgempty">{t('arEmpty')}</div>}
        {rows.map((r) => (
          <div key={r.userId} className="qgr arg" data-testid="ar-row">
            <div className="cell">
              <div className="b nm">{r.name}{r.status !== 'active' && <span className="armute">{t('arDisabled')}</span>}</div>
              <div className="s nm">{r.email} · {r.dept || '—'}</div>
            </div>
            <div className="cell">
              <div className="s">{r.roles.join(', ') || '—'}</div>
              {r.tags.length > 0 && <div className="s nm">{t('arOwnTags')}: {r.tags.join(', ')}</div>}
            </div>
            <div className="cell s">{r.tempRoles.length ? r.tempRoles.map((x) => `${x.role}(${day(x.endsAt)})`).join(', ') : '—'}</div>
            <div className="cell s">{r.queryGrants.length ? r.queryGrants.map((x) => `${x.source}/${x.db}(${day(x.endsAt)})`).join(', ') : '—'}</div>
            <div className="cell">
              <div className="s">{t('arLogin')} {day(r.lastLogin)} · {t('arExec')} {day(r.lastExec)}</div>
              <div className="arflags">
                {r.stale && <span className="pill revoked" data-testid="ar-stale">{t('arStale')}</span>}
                {r.expiring && <span className="pill pending" data-testid="ar-expiring">{t('arExpiring')}</span>}
              </div>
            </div>
          </div>
        ))}
      </div>
    </div>
  )
}
