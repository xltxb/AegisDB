// 角色详情 · 临时申请(#477):这个角色能不能被临时申请、每次最长几天。只有平台管理员能改;
// 平台管理员 / 审计员 / 能审批 / 没有标签的角色服务端会拒绝,原因照原话显示。
import { useState } from 'react'
import VButton from '@/components/common/VButton'
import VSwitch from '@/components/common/VSwitch'
import api from '@/api'
import { useUIStore } from '@/stores/ui'
import { useI18n } from '@/hooks/useI18n'
import type { RoleDetail } from '@/types'
import './TempRoleRequestableBox.scoped.css'

export default function TempRoleRequestableBox({ detail, isAdmin, onSaved }: { detail: RoleDetail; isAdmin: boolean; onSaved: (d: RoleDetail) => void }) {
  const { t } = useI18n()
  const [on, setOn] = useState(!!detail.requestable)
  const [days, setDays] = useState(String(detail.tempMaxDays || 7))
  const [busy, setBusy] = useState(false)
  const dirty = on !== !!detail.requestable || (on && Number(days) !== (detail.tempMaxDays || 0))

  async function save() {
    setBusy(true)
    const ui = useUIStore.getState()
    try {
      const d = await api.setRoleRequestable(detail.id, on, on ? Math.round(Number(days) || 0) : 0)
      ui.notify(t('trReqSaved'), 'success')
      onSaved(d)
    } catch (e) { ui.notifyError(e, t('actionFailed')) } finally { setBusy(false) }
  }

  return (
    <div className="sec" data-testid="tr-requestable">
      <div className="sechead">
        <span className="eyebrow2">{t('trReqTitle')}</span>
        <span className="secsub" data-testid="tr-req-state">{detail.requestable ? t('trReqOn', { n: detail.tempMaxDays || 0 }) : t('trReqOff')}</span>
      </div>
      {isAdmin && (
        <div className="trreq">
          <label className="trreq-l"><VSwitch value={on} onChange={setOn} data-testid="tr-req-switch" />{t('trReqSwitch')}</label>
          {on && (
            <label className="trreq-l">{t('trReqDays')}
              <input className="trreq-n" type="number" min="1" value={days} onChange={(e) => setDays(e.target.value)} data-testid="tr-req-days" />
            </label>
          )}
          <VButton variant="secondary" height="30px" disabled={!dirty || busy} onClick={save} data-testid="tr-req-save">{t('save')}</VButton>
          <span className="trreq-hint">{t('trReqHint')}</span>
        </div>
      )}
    </div>
  )
}
