// 回滚快照面板(数据变更回滚脚本,.scratch/rollback 工单 08)。
//
// 审批单 / 发布单详情里列这张单上 UPDATE / DELETE 执行前做的快照:第几条、哪张表、几行、状态、到期时间。
// 「预览」展开按快照生成的回滚语句(服务端已按脱敏规则打码,最多 200 行);「发起回滚」填原因后生成一张
// 回滚单,按高危审批,批准后在审批页执行。没有快照时整块不显示。
import { useState } from 'react'
import clsx from 'clsx'
import { Undo2, Eye, EyeOff } from 'lucide-react'
import VButton from '@/components/common/VButton'
import api from '@/api'
import { useMountEffect, useUpdateEffect } from '@/hooks/effects'
import { useI18n } from '@/hooks/useI18n'
import { useUIStore } from '@/stores/ui'
import type { RollbackPreview, RollbackSnapshot } from '@/types'
import './RollbackPanel.scoped.css'

interface Props { sourceKind: 'approval' | 'release' | 'terminal'; sourceId: number }

const ACTIVE = new Set(['available', 'pending'])
// 待确认的 INSERT 快照不能回滚:改动是否生效不确定,按整行删除可能删掉别人后来插入的相同行(#440)
const canRollback = (r: RollbackSnapshot) => ACTIVE.has(r.status) && r.sizeBytes > 0 && !(r.status === 'pending' && r.verb === 'INSERT')

export default function RollbackPanel({ sourceKind, sourceId }: Props) {
  const { t } = useI18n()
  const [rows, setRows] = useState<RollbackSnapshot[]>([])
  const [open, setOpen] = useState<Record<number, RollbackPreview | 'loading'>>({})
  const [asking, setAsking] = useState(0)
  const [reason, setReason] = useState('')
  const [busy, setBusy] = useState(false)

  async function load() {
    try {
      setRows(await api.rollbackSnapshots(sourceKind, sourceId))
    } catch { setRows([]) }
  }
  useMountEffect(() => { void load() })
  useUpdateEffect(() => { setOpen({}); setAsking(0); void load() }, [sourceKind, sourceId])

  async function togglePreview(id: number) {
    if (open[id]) {
      setOpen((o) => { const n = { ...o }; delete n[id]; return n })
      return
    }
    setOpen((o) => ({ ...o, [id]: 'loading' }))
    try {
      const p = await api.rollbackPreview(id)
      setOpen((o) => ({ ...o, [id]: p }))
    } catch (e) {
      setOpen((o) => { const n = { ...o }; delete n[id]; return n })
      useUIStore.getState().notifyError(e, t('actionFailed'))
    }
  }

  // id = -1:整单回滚(这张单上所有还能回滚的快照,按执行的倒序)
  async function submit(id: number) {
    if (!reason.trim()) return
    setBusy(true)
    try {
      const r = id === -1
        ? await api.requestRollbackWhole(sourceKind, sourceId, reason.trim())
        : await api.requestRollback(id, reason.trim())
      useUIStore.getState().notify(t('rbRequested', { no: r.approvalNo }), 'success')
      setAsking(0)
      setReason('')
      await load()
    } catch (e) {
      useUIStore.getState().notifyError(e, t('actionFailed'))
    } finally {
      setBusy(false)
    }
  }

  if (!rows.length) return null
  const live = rows.filter(canRollback)
  return (
    <div className="rbpanel" data-testid="rb-panel">
      <div className="rbtop">
        <div className="ml">{t('rbTitle')}</div>
        <span className="rbsp" />
        {live.length >= 2 && asking !== -1 && (
          <VButton variant="danger" height="28px" onClick={() => { setAsking(-1); setReason('') }} data-testid="rb-request-all">
            <Undo2 size={13} />{t('rbRequestAll', { n: live.length })}
          </VButton>
        )}
      </div>
      {asking === -1 && (
        <div className="rbask rbrow">
          <div className="rbhint">{t('rbRequestAllHint')}</div>
          <textarea value={reason} onChange={(e) => setReason(e.target.value)} placeholder={t('rbReasonPh')} data-testid="rb-reason-all" />
          <div className="rbbtns">
            <VButton variant="secondary" height="30px" onClick={() => setAsking(0)}>{t('btnCancel')}</VButton>
            <VButton variant="danger" height="30px" disabled={busy || !reason.trim()} onClick={() => submit(-1)} data-testid="rb-submit-all">{t('rbSubmit')}</VButton>
          </div>
        </div>
      )}
      {rows.map((r) => {
        const pv = open[r.id]
        const table = [r.schemaName, r.tableName].filter(Boolean).join('.')
        return (
          <div key={r.id} className="rbrow" data-testid={'rb-snap-' + r.id}>
            <div className="rbhead">
              <span className="rbwhat">
                {t('rbStmt', { pos: r.stmtPos })} · <b>{r.verb}</b> <code>{table}</code> · {t('rbRows', { n: r.rowCount })}
              </span>
              <span className={clsx('rbst', r.status)} data-testid={'rb-status-' + r.id}>{t('rbSt_' + r.status)}</span>
              {ACTIVE.has(r.status) && <span className="rbexp">{t('rbExpires', { at: r.expiresAt.slice(0, 16).replace('T', ' ') })}</span>}
              <span className="rbsp" />
              {r.sizeBytes > 0 && (
                <VButton variant="secondary" height="28px" onClick={() => togglePreview(r.id)} data-testid={'rb-preview-' + r.id}>
                  {pv ? <EyeOff size={13} /> : <Eye size={13} />}{t(pv ? 'rbHide' : 'rbPreview')}
                </VButton>
              )}
              {canRollback(r) && asking !== r.id && (
                <VButton variant="danger" height="28px" onClick={() => { setAsking(r.id); setReason('') }} data-testid={'rb-request-' + r.id}>
                  <Undo2 size={13} />{t('rbRequest')}
                </VButton>
              )}
            </div>
            {asking === r.id && (
              <div className="rbask">
                <div className="rbhint">{t('rbRequestHint')}</div>
                <textarea value={reason} onChange={(e) => setReason(e.target.value)} placeholder={t('rbReasonPh')} data-testid={'rb-reason-' + r.id} />
                <div className="rbbtns">
                  <VButton variant="secondary" height="30px" onClick={() => setAsking(0)}>{t('btnCancel')}</VButton>
                  <VButton variant="danger" height="30px" disabled={busy || !reason.trim()} onClick={() => submit(r.id)} data-testid={'rb-submit-' + r.id}>{t('rbSubmit')}</VButton>
                </div>
              </div>
            )}
            {pv === 'loading' && <div className="rbhint">{t('rbLoading')}</div>}
            {pv && pv !== 'loading' && (
              <div className="rbpv">
                <div className="rbhint">{t('rbPreviewHint', { n: pv.total })}{pv.truncated ? ' ' + t('rbTruncated', { n: pv.steps.length }) : ''}</div>
                <pre data-testid={'rb-sql-' + r.id}>{pv.steps.map((s) => s.preview + ';').join('\n')}</pre>
              </div>
            )}
          </div>
        )
      })}
    </div>
  )
}
