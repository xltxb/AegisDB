// 值班排班(#289):管理员配主值班 / 二线的轮值、临时换班、PagerDuty 对接;一眼看到此刻谁在值班、接下来两周谁值班。
//
// 告警与诊断的外发通知找的就是这里算出来的人(第二批接上),所以页面把"此刻是谁、来源是什么(轮值 / 换班 /
// PagerDuty)、为什么退回了内置轮值"摆在最上面。
import { useState } from 'react'
import clsx from 'clsx'
import { CalendarClock, Plus, Pencil, Trash2, ArrowUp, ArrowDown, X, Repeat, ChevronDown, ChevronRight } from 'lucide-react'
import VButton from '@/components/common/VButton'
import VSelect from '@/components/common/VSelect'
import VSwitch from '@/components/common/VSwitch'
import VMultiSelect from '@/components/common/VMultiSelect'
import api from '@/api'
import { confirmAction } from '@/lib/confirm'
import { useMountEffect } from '@/hooks/effects'
import { useI18n } from '@/hooks/useI18n'
import { useUIStore } from '@/stores/ui'
import { useEnvTierStore } from '@/stores/envtier'
import type { OnCallInput, OnCallPerson, OnCallSchedule, OnCallShift, UserView } from '@/types'
import './OnCallView.scoped.css'

const pad = (n: number) => String(n).padStart(2, '0')
const today = () => { const d = new Date(); return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}` }
const localInput = (d: Date) => `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`
const fmt = (s: string) => { const d = new Date(s); return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}` }

const BLANK: OnCallInput = { name: '', tiers: [], rotation: 'weekly', handoffTime: '09:00', startDate: today(), primary: [], secondary: [], pdPrimaryId: '', pdSecondaryId: '', enabled: true }

export default function OnCallView() {
  const { t } = useI18n()
  const notify = useUIStore((s) => s.notify)
  const notifyError = useUIStore((s) => s.notifyError)
  const envtier = useEnvTierStore()
  const [list, setList] = useState<OnCallSchedule[] | null>(null)
  const [users, setUsers] = useState<UserView[]>([])
  const [pdSet, setPdSet] = useState(false)
  const [pdToken, setPdToken] = useState('')
  const [pageOn, setPageOn] = useState(true)
  const [escMin, setEscMin] = useState('10')
  const [edit, setEdit] = useState<{ id: number; form: OnCallInput } | null>(null)
  const [ov, setOv] = useState<{ id: number; layer: 'primary' | 'secondary'; userId: string; startsAt: string; endsAt: string; note: string } | null>(null)
  const [preview, setPreview] = useState<Record<number, OnCallShift[]>>({})
  const [busy, setBusy] = useState(false)

  async function load() {
    try { setList(await api.onCallSchedules()) } catch (e) { notifyError(e, t('loadFailed')) }
  }
  useMountEffect(() => {
    void load()
    envtier.load().catch(() => {})
    api.users().then((u) => setUsers((u || []).filter((x) => x.status === 'active'))).catch(() => {})
    api.settings().then((s) => {
      setPdSet(!!s.secretsSet?.['oncall.pagerdutyToken'])
      const val = (k: string) => { try { return JSON.parse(s.settings[k]) } catch { return undefined } }
      if (val('oncall.pageEnabled') === false) setPageOn(false)
      const m = val('oncall.escalateMinutes')
      if (typeof m === 'number') setEscMin(String(m))
    }).catch(() => {})
  })

  const userName = (id: number) => users.find((u) => u.id === id)?.name || `#${id}`
  const userOptions = users.map((u) => ({ v: String(u.id), label: `${u.name} · ${u.email}` }))
  const tierOptions = envtier.tiers.map((x) => ({ v: x.code, label: envtier.tierLabel(x.code, t) }))

  async function savePD() {
    setBusy(true)
    try {
      await api.saveSettings({ 'oncall.pagerdutyToken': pdToken.trim() })
      setPdSet(!!pdToken.trim()); setPdToken(''); notify(t('saved'), 'success'); void load()
    } catch (e) { notifyError(e, t('saveFailed')) } finally { setBusy(false) }
  }

  async function savePaging(on: boolean, minutes: string) {
    const n = Math.round(Number(minutes))
    if (!(n >= 1 && n <= 120)) { notify(t('ocEscRange'), 'error'); return }
    setBusy(true)
    try { await api.saveSettings({ 'oncall.pageEnabled': on, 'oncall.escalateMinutes': n }); setPageOn(on); notify(t('saved'), 'success') }
    catch (e) { notifyError(e, t('saveFailed')) } finally { setBusy(false) }
  }

  function openEdit(s?: OnCallSchedule) {
    setEdit(s ? {
      id: s.id, form: { name: s.name, tiers: s.tiers, rotation: s.rotation, handoffTime: s.handoffTime, startDate: s.startDate,
        primary: s.primary.map((m) => m.userId), secondary: s.secondary.map((m) => m.userId), pdPrimaryId: s.pdPrimaryId, pdSecondaryId: s.pdSecondaryId, enabled: s.enabled },
    } : { id: 0, form: { ...BLANK, startDate: today() } })
  }
  const setForm = (p: Partial<OnCallInput>) => setEdit((e) => (e ? { ...e, form: { ...e.form, ...p } } : e))

  async function save() {
    if (!edit) return
    setBusy(true)
    try { await api.onCallSave(edit.id, edit.form); setEdit(null); notify(t('saved'), 'success'); setPreview({}); void load() }
    catch (e) { notifyError(e, t('saveFailed')) } finally { setBusy(false) }
  }

  async function remove(s: OnCallSchedule) {
    if (!(await confirmAction(t('ocDeleteBody'), { title: t('ocDeleteTitle', { name: s.name }), danger: true }))) return
    try { await api.onCallDelete(s.id); void load() } catch (e) { notifyError(e, t('actionFailed')) }
  }

  async function addOverride() {
    if (!ov) return
    setBusy(true)
    try {
      await api.onCallAddOverride(ov.id, { layer: ov.layer, userId: Number(ov.userId), startsAt: new Date(ov.startsAt).toISOString(),
        endsAt: new Date(ov.endsAt).toISOString(), note: ov.note })
      setOv(null); setPreview({}); void load()
    } catch (e) { notifyError(e, t('saveFailed')) } finally { setBusy(false) }
  }

  async function togglePreview(id: number) {
    if (preview[id]) { setPreview(({ [id]: _, ...rest }) => rest); return }
    try { const p = await api.onCallPreview(id, 14); setPreview((x) => ({ ...x, [id]: p })) } catch (e) { notifyError(e, t('loadFailed')) }
  }

  const person = (p?: OnCallPerson) => p
    ? <span className="who"><b>{p.name}</b><span className={clsx('src', p.source)}>{t('ocSrc_' + p.source)}</span></span>
    : <span className="nobody">{t('ocNobody')}</span>

  return (
    <div className="page" data-testid="oncall-page">
      <div className="card">
        <div className="chead">
          <div className="cic"><CalendarClock size={17} /></div>
          <div className="grow"><div className="ct">{t('ocTitle')}</div><div className="cs">{t('ocHowTo')}</div></div>
          <VButton height="34px" onClick={() => openEdit()} data-testid="oc-new"><Plus size={15} />{t('ocNew')}</VButton>
        </div>
        <div className="pdrow">
          <span className="pdl">{t('ocPdToken')}</span>
          <input type="password" value={pdToken} onChange={(e) => setPdToken(e.target.value)} placeholder={pdSet ? t('ocPdSet') : t('ocPdUnset')}
            autoComplete="new-password" data-testid="oc-pd-token" />
          <VButton variant="secondary" height="32px" disabled={busy} onClick={savePD}>{pdToken.trim() ? t('btnSave') : pdSet ? t('ocPdClear') : t('btnSave')}</VButton>
          <span className="pdhint">{t('ocPdHint')}</span>
        </div>
        <div className="pdrow" data-testid="oc-paging">
          <VSwitch value={pageOn} onChange={(v) => savePaging(v, escMin)} data-testid="oc-page-on" />
          <span className="pdl">{t('ocPageOn')}</span>
          <span className="pdhint">{t('ocEscBefore')}</span>
          <input className="num" type="number" min={1} max={120} value={escMin} onChange={(e) => setEscMin(e.target.value)} data-testid="oc-esc-min" />
          <span className="pdhint">{t('ocEscAfter')}</span>
          <VButton variant="secondary" height="32px" disabled={busy} onClick={() => savePaging(pageOn, escMin)} data-testid="oc-esc-save">{t('btnSave')}</VButton>
        </div>
      </div>

      {list && !list.length && <div className="empty">{t('ocNone')}</div>}
      {list?.map((s) => (
        <div key={s.id} className={clsx('card', !s.enabled && 'off')} data-testid="oc-schedule">
          <div className="chead">
            <div className="grow">
              <div className="ct">{s.name}{!s.enabled && <span className="offtag">{t('ocDisabled')}</span>}</div>
              <div className="cs">
                {s.tiers.length ? s.tiers.map((c) => envtier.tierLabel(c, t)).join('、') : t('ocAllTiers')} · {t('ocRot_' + s.rotation)} · {t('ocHandoff', { at: s.handoffTime })}
                {(s.pdPrimaryId || s.pdSecondaryId) && <> · PagerDuty</>}
              </div>
            </div>
            <VButton variant="secondary" height="32px" onClick={() => setOv({ id: s.id, layer: 'primary', userId: '', startsAt: localInput(new Date()),
              endsAt: localInput(new Date(Date.now() + 8 * 3600e3)), note: '' })} data-testid="oc-override"><Repeat size={14} />{t('ocOverride')}</VButton>
            <VButton variant="secondary" height="32px" onClick={() => openEdit(s)} data-testid="oc-edit"><Pencil size={14} />{t('edit')}</VButton>
            <VButton variant="secondary" height="32px" onClick={() => remove(s)}><Trash2 size={14} /></VButton>
          </div>
          <div className="now" data-testid="oc-now">
            <div><span className="lab">{t('ocPrimary')}</span>{person(s.now.primary)}</div>
            <div><span className="lab">{t('ocSecondary')}</span>{person(s.now.secondary)}</div>
            {s.now.notes?.map((n) => <div key={n} className="warn">{n}</div>)}
          </div>
          <div className="rows">
            <div><span className="lab">{t('ocPrimaryRot')}</span>{s.primary.length ? s.primary.map((m, i) => <span key={m.userId} className={clsx('chip', !m.active && 'gone')}>{i + 1}. {m.name || '#' + m.userId}</span>) : <span className="muted">—</span>}</div>
            <div><span className="lab">{t('ocSecondaryRot')}</span>{s.secondary.length ? s.secondary.map((m, i) => <span key={m.userId} className={clsx('chip', !m.active && 'gone')}>{i + 1}. {m.name || '#' + m.userId}</span>) : <span className="muted">—</span>}</div>
            {!!s.overrides.length && (
              <div className="ovs">
                <span className="lab">{t('ocOverrides')}</span>
                {s.overrides.map((o) => (
                  <span key={o.id} className="ovchip" data-testid="oc-ov">
                    {t(o.layer === 'primary' ? 'ocPrimary' : 'ocSecondary')} · {userName(o.userId)} · {fmt(o.startsAt)} → {fmt(o.endsAt)}{o.note && ` · ${o.note}`}
                    <button onClick={async () => { try { await api.onCallDeleteOverride(o.id); setPreview({}); void load() } catch (e) { notifyError(e, t('actionFailed')) } }}
                      aria-label={t('delete')}><X size={12} /></button>
                  </span>
                ))}
              </div>
            )}
          </div>
          <button className="pvbtn" onClick={() => togglePreview(s.id)} data-testid="oc-preview">
            {preview[s.id] ? <ChevronDown size={14} /> : <ChevronRight size={14} />}{t('ocPreview')}
          </button>
          {preview[s.id] && (
            <div className="pv">
              {preview[s.id].map((sh) => (
                <div key={sh.start} className="pvr">
                  <span className="mono">{fmt(sh.start)} → {fmt(sh.end)}</span>
                  <span>{person(sh.primary)}</span>
                  <span>{person(sh.secondary)}</span>
                </div>
              ))}
            </div>
          )}
        </div>
      ))}

      {edit && (
        <div className="ovl">
          <div className="mask" onClick={() => setEdit(null)} />
          <div className="modal wide" data-testid="oc-editor">
            <div className="mhead">{edit.id ? t('ocEditTitle') : t('ocNew')}</div>
            <div className="mbody form">
              <label className="fl">{t('ocName')}<input value={edit.form.name} maxLength={64} onChange={(e) => setForm({ name: e.target.value })} data-testid="oc-name" /></label>
              <div className="fl">{t('ocTiers')}
                <VMultiSelect value={edit.form.tiers} onChange={(v) => setForm({ tiers: v })} options={tierOptions} placeholder={t('ocAllTiers')} summary={t('ocTiersN')} />
              </div>
              <div className="grid3">
                <div className="fl">{t('ocRotation')}
                  <VSelect value={t('ocRot_' + edit.form.rotation)} onChange={(v) => setForm({ rotation: v === t('ocRot_daily') ? 'daily' : 'weekly' })}
                    options={[t('ocRot_weekly'), t('ocRot_daily')]} height="36px" />
                </div>
                <label className="fl">{t('ocHandoffTime')}<input type="time" value={edit.form.handoffTime} onChange={(e) => setForm({ handoffTime: e.target.value })} /></label>
                <label className="fl">{t('ocStartDate')}<input type="date" value={edit.form.startDate} onChange={(e) => setForm({ startDate: e.target.value })} /></label>
              </div>
              {(['primary', 'secondary'] as const).map((layer) => (
                <div key={layer} className="fl">
                  {t(layer === 'primary' ? 'ocPrimaryRot' : 'ocSecondaryRot')}
                  <div className="mlist" data-testid={'oc-members-' + layer}>
                    {edit.form[layer].map((id, i) => (
                      <div key={id} className="mrow">
                        <span className="idx">{i + 1}</span><span className="grow">{userName(id)}</span>
                        <button disabled={i === 0} onClick={() => { const l = [...edit.form[layer]];[l[i - 1], l[i]] = [l[i], l[i - 1]]; setForm({ [layer]: l }) }}><ArrowUp size={13} /></button>
                        <button disabled={i === edit.form[layer].length - 1} onClick={() => { const l = [...edit.form[layer]];[l[i + 1], l[i]] = [l[i], l[i + 1]]; setForm({ [layer]: l }) }}><ArrowDown size={13} /></button>
                        <button onClick={() => setForm({ [layer]: edit.form[layer].filter((x) => x !== id) })}><X size={13} /></button>
                      </div>
                    ))}
                    <VSelect value="" searchable placeholder={'+ ' + t('ocAddMember')} searchPlaceholder={t('ocAddMember')} height="34px" data-testid={'oc-add-' + layer}
                      options={['', ...userOptions.filter((o) => !edit.form[layer].includes(Number(o.v))).map((o) => o.label)]}
                      onChange={(v) => { const o = userOptions.find((x) => x.label === v); if (o) setForm({ [layer]: [...edit.form[layer], Number(o.v)] }) }} />
                  </div>
                </div>
              ))}
              <div className="grid2">
                <label className="fl">{t('ocPdPrimary')}<input value={edit.form.pdPrimaryId} placeholder="PXXXXXX" onChange={(e) => setForm({ pdPrimaryId: e.target.value.trim().toUpperCase() })} /></label>
                <label className="fl">{t('ocPdSecondary')}<input value={edit.form.pdSecondaryId} placeholder="PXXXXXX" onChange={(e) => setForm({ pdSecondaryId: e.target.value.trim().toUpperCase() })} /></label>
              </div>
              <div className="note">{t('ocPdNote')}</div>
              <div className="swrow"><VSwitch value={edit.form.enabled} onChange={(v) => setForm({ enabled: v })} />{t('ocEnabled')}</div>
            </div>
            <div className="mfoot">
              <VButton variant="secondary" height="34px" onClick={() => setEdit(null)}>{t('btnCancel')}</VButton>
              <VButton height="34px" disabled={busy || !edit.form.name.trim()} onClick={save} data-testid="oc-save">{t('btnSave')}</VButton>
            </div>
          </div>
        </div>
      )}

      {ov && (
        <div className="ovl">
          <div className="mask" onClick={() => setOv(null)} />
          <div className="modal" data-testid="oc-ov-editor">
            <div className="mhead">{t('ocOverride')}</div>
            <div className="mbody form">
              <div className="fl">{t('ocLayer')}
                <VSelect value={t(ov.layer === 'primary' ? 'ocPrimary' : 'ocSecondary')} options={[t('ocPrimary'), t('ocSecondary')]} height="36px"
                  onChange={(v) => setOv({ ...ov, layer: v === t('ocSecondary') ? 'secondary' : 'primary' })} />
              </div>
              <div className="fl">{t('ocWho')}
                <VSelect value={userOptions.find((o) => o.v === ov.userId)?.label || ''} searchable height="36px" data-testid="oc-ov-user"
                  options={['', ...userOptions.map((o) => o.label)]} onChange={(v) => setOv({ ...ov, userId: userOptions.find((o) => o.label === v)?.v || '' })} />
              </div>
              <div className="grid2">
                <label className="fl">{t('ocFrom')}<input type="datetime-local" value={ov.startsAt} onChange={(e) => setOv({ ...ov, startsAt: e.target.value })} /></label>
                <label className="fl">{t('ocTo')}<input type="datetime-local" value={ov.endsAt} onChange={(e) => setOv({ ...ov, endsAt: e.target.value })} /></label>
              </div>
              <label className="fl">{t('ocNote')}<input value={ov.note} maxLength={200} onChange={(e) => setOv({ ...ov, note: e.target.value })} /></label>
            </div>
            <div className="mfoot">
              <VButton variant="secondary" height="34px" onClick={() => setOv(null)}>{t('btnCancel')}</VButton>
              <VButton height="34px" disabled={busy || !ov.userId} onClick={addOverride} data-testid="oc-ov-save">{t('btnSave')}</VButton>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
