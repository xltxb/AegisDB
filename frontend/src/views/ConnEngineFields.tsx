// 引擎专属的参数与凭据输入框(ADR 0026):按引擎目录的字段定义渲染,新建、编辑共用。
import clsx from 'clsx'
import { useI18n } from '@/hooks/useI18n'
import { extraFields, type ConnDraft } from './connectionForm'

export default function ConnEngineFields({ draft, patch, invalid, editing }: {
  draft: ConnDraft
  patch: (p: Partial<ConnDraft>) => void
  /** Keys to mark as missing. */
  invalid: string[]
  /** Editing an instance: a blank secret keeps the stored one. */
  editing?: boolean
}) {
  const { t } = useI18n()
  return <>
    {extraFields(draft.engine).map((f) => {
      const label = <div className="fl">{t(`ef_${f.key}`)}{f.required && !(editing && f.store === 'secret') && <span className="req">*</span>}</div>
      const cls = clsx(invalid.includes(f.key) && 'invalid')
      const testid = `conn-field-${f.key}`
      if (f.store === 'secret') {
        const ph = editing ? t('connSecretKeep') : ''
        return <div key={f.key} className={clsx(f.kind === 'json' && 'span-all')}>{label}{f.kind === 'json'
          ? <textarea value={draft.secret} onChange={(e) => patch({ secret: e.target.value })} placeholder={ph || '{ "type": "service_account", … }'} rows={4} className={cls} data-testid={testid} autoComplete="off" spellCheck={false} />
          : <input value={draft.secret} onChange={(e) => patch({ secret: e.target.value })} type="password" placeholder={ph || '••••••'} className={cls} data-testid={testid} autoComplete="new-password" />}</div>
      }
      return <div key={f.key}>{label}<input value={draft.options[f.key] ?? ''} onChange={(e) => patch({ options: { ...draft.options, [f.key]: e.target.value } })} className={cls} data-testid={testid} /></div>
    })}
  </>
}
