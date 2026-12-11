// 我的临时角色(权限申请自助化,#477)。
//
// 上半:可申请的角色,填天数与理由提交申请(生成一张只有平台管理员能批的审批单);
// 下半:自己的申请与临时角色 —— 申请中的可撤回,生效中的可续期、可提前放弃。
// 自己设了实例标签的人,角色带的实例范围对他不起作用(以本人的标签为准),页头写明,免得批下来才发现看不到实例。
import { useState } from 'react'
import clsx from 'clsx'
import api from '@/api'
import VButton from '@/components/common/VButton'
import { useUIStore } from '@/stores/ui'
import { useI18n } from '@/hooks/useI18n'
import { useMountEffect } from '@/hooks/effects'
import { confirmAction } from '@/lib/confirm'
import type { MyTempRole, RequestableRoles } from '@/types'
import './TempRolesView.scoped.css'

const stamp = (s: string) => (s ? s.slice(0, 16).replace('T', ' ') : '—')

type Form = { roleId: number; renewOf: number; days: string; reason: string }

export default function TempRolesView() {
  const { t } = useI18n()
  const [req, setReq] = useState<RequestableRoles | null>(null)
  const [mine, setMine] = useState<MyTempRole[]>([])
  const [form, setForm] = useState<Form | null>(null)
  const [busy, setBusy] = useState(false)

  async function load() {
    try {
      const [r, m] = await Promise.all([api.requestableRoles(), api.myTempRoles()])
      setReq(r)
      setMine(m)
    } catch (e) { useUIStore.getState().notifyError(e, t('loadFailed')) }
  }
  useMountEffect(() => { void load() })

  async function submit() {
    if (!form) return
    setBusy(true)
    const ui = useUIStore.getState()
    try {
      const days = Math.round(Number(form.days) || 0)
      const r = form.renewOf ? await api.renewTempRole(form.renewOf, days, form.reason) : await api.applyTempRole(form.roleId, days, form.reason)
      ui.notify(t('trApplied', { ap: r.apNo }), 'success')
      setForm(null)
      await load()
    } catch (e) { ui.notifyError(e, t('actionFailed')) } finally { setBusy(false) }
  }

  async function act(g: MyTempRole, kind: 'cancel' | 'relinquish') {
    const ok = await confirmAction(t(kind === 'cancel' ? 'trCancelConfirm' : 'trRelinquishConfirm', { role: g.roleName }), { danger: kind === 'relinquish' })
    if (!ok) return
    const ui = useUIStore.getState()
    try {
      if (kind === 'cancel') await api.cancelTempRole(g.id)
      else await api.relinquishTempRole(g.id)
      ui.notify(t(kind === 'cancel' ? 'trCancelled' : 'trRelinquished'), 'success')
      await load()
    } catch (e) { ui.notifyError(e, t('actionFailed')) }
  }

  const maxOf = (roleId: number) => req?.roles.find(r => r.id === roleId)?.maxDays ?? req?.maxDaysCap ?? 1
  const formFor = (roleId: number, renewOf = 0) => setForm({ roleId, renewOf, days: String(Math.min(3, maxOf(roleId))), reason: '' })

  const panel = (f: Form) => (
    <div className="trform" data-testid="tr-form">
      <label>{t('trFormDays', { max: maxOf(f.roleId) })}
        <input type="number" min="1" max={maxOf(f.roleId)} value={f.days} onChange={(e) => setForm({ ...f, days: e.target.value })} data-testid="tr-form-days" />
      </label>
      <label className="grow">{t('trFormReason')}
        <input value={f.reason} maxLength={512} onChange={(e) => setForm({ ...f, reason: e.target.value })} data-testid="tr-form-reason" />
      </label>
      <VButton variant="primary" height="32px" disabled={busy || !f.reason.trim()} onClick={submit} data-testid="tr-form-submit">
        {t(f.renewOf ? 'trRenewSubmit' : 'trApplySubmit')}</VButton>
      <VButton variant="secondary" height="32px" onClick={() => setForm(null)}>{t('cancel')}</VButton>
    </div>
  )

  return (
    <div className="scy page">
      <div className="v-head">
        <div className="v-head-l">
          <div className="v-eyebrow">TEMPORARY ROLES</div>
          <div className="v-h1">{t('t_temproles')}</div>
          <div className="v-sub">{t('trSub')}</div>
        </div>
      </div>
      {req?.ownTagsOverride && <div className="note" data-testid="tr-override">{t('trOwnTags')}</div>}

      <div className="card">
        <div className="chead"><div className="ct">{t('trRequestable')}</div></div>
        {req && !req.roles.length && <div className="empty" data-testid="tr-none">{t('trNoRequestable')}</div>}
        {req?.roles.map(r => (
          <div key={r.id} className="rrow" data-testid="tr-role">
            <div className="grow">
              <div className="rn">{r.name}<span className="rmax">{t('trMaxDays', { n: r.maxDays })}</span></div>
              <div className="rd">{r.description || '—'}</div>
              <div className="rtags">{r.tags.map(tg => <span key={tg} className="rtag">{tg}</span>)}</div>
            </div>
            {r.held ? <span className="pill active">{t('trHeld')}</span>
              : r.pending ? <span className="pill pending">{t('trPending')}</span>
                : <VButton variant="secondary" height="30px" onClick={() => formFor(r.id)} data-testid="tr-apply">{t('trApply')}</VButton>}
            {form && !form.renewOf && form.roleId === r.id && panel(form)}
          </div>
        ))}
      </div>

      <div className="card">
        <div className="chead"><div className="ct">{t('trMine')}</div></div>
        {!mine.length && <div className="empty">{t('trMineEmpty')}</div>}
        {mine.filter(g => g.status !== 'merged').map(g => (
          <div key={g.id} className="rrow" data-testid="tr-mine">
            <div className="grow">
              <div className="rn">{g.roleName}<span className={clsx('pill', g.status)}>{t('trSt_' + g.status)}</span></div>
              <div className="rd">
                {/* 申请中 / 驳回 / 撤回的没有起止时间(批准时才定),只说申请了几天 */}
                {['pending', 'rejected', 'cancelled'].includes(g.status) ? t('trDaysN', { n: g.days }) : `${stamp(g.startsAt)} ~ ${stamp(g.endsAt)}`}
                {g.apNo && <span className="mono"> · {g.apNo}</span>}
              </div>
            </div>
            {g.status === 'pending' && <VButton variant="secondary" height="30px" onClick={() => act(g, 'cancel')} data-testid="tr-cancel">{t('trCancel')}</VButton>}
            {g.status === 'active' && (
              <>
                <VButton variant="secondary" height="30px" onClick={() => formFor(g.roleId, g.id)} data-testid="tr-renew">{t('trRenew')}</VButton>
                <VButton variant="secondary" height="30px" onClick={() => act(g, 'relinquish')} data-testid="tr-relinquish">{t('trRelinquish')}</VButton>
              </>
            )}
            {form && form.renewOf === g.id && panel(form)}
          </div>
        ))}
      </div>
    </div>
  )
}
