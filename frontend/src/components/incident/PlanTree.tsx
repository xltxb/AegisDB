// 执行计划树(.scratch/ai-incident 一期):后端把 MySQL EXPLAIN FORMAT=JSON 与 PG EXPLAIN (FORMAT JSON)
// 归一化成同一种节点,这里缩进画出来,自动标红全表扫描、行数放大、隐式转换等。
import clsx from 'clsx'
import { useI18n } from '@/hooks/useI18n'
import type { PlanNode } from '@/types'
import './PlanTree.scoped.css'

const RED = new Set(['full-scan', 'row-amplification', 'implicit-conversion'])

function Node({ n, depth }: { n: PlanNode; depth: number }) {
  const { t } = useI18n()
  const bad = (n.warn || []).some((w) => RED.has(w))
  return (
    <>
      <div className={clsx('pt-row', bad && 'bad')} style={{ paddingLeft: 8 + depth * 18 }} data-testid="plan-node">
        <span className="pt-op mono">{depth > 0 && '└ '}{n.op}</span>
        {n.table && <span className="pt-tbl mono">{n.table}</span>}
        {n.index && <span className="pt-idx mono">{t('incPlanIndex')} {n.index}</span>}
        {(n.warn || []).map((w) => <span key={w} className={clsx('pt-warn', RED.has(w) && 'red')}>{t('incWarn_' + w)}</span>)}
        <span className="pt-num mono">{t('incPlanRows')} {Math.round(n.rows).toLocaleString()}{n.cost ? ` · ${t('incPlanCost')} ${n.cost.toFixed(1)}` : ''}</span>
        {n.detail && <div className="pt-det mono">{n.detail}</div>}
      </div>
      {(n.children || []).map((c, i) => <Node key={i} n={c} depth={depth + 1} />)}
    </>
  )
}

export default function PlanTree({ plan }: { plan: PlanNode }) {
  return <div className="pt" data-testid="plan-tree"><Node n={plan} depth={0} /></div>
}
