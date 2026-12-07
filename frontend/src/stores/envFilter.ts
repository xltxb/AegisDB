import { create } from 'zustand'
import { useEnvTierStore } from '@/stores/envtier'

// 全局环境筛选(.scratch/layout,UI/UX 规范一的"环境切换"):顶栏选一个分层(DEV / TEST / PROD …),
// 以实例为中心的页面按它收窄 —— 终端实例树、巡检、诊断单、告警、知识库。
//
// 只是**视图**的筛选,不是权限:看得见什么仍由后端决定;选"全部"就是今天的样子。记在本机。
const KEY = 'aegisdb_env_filter'

interface EnvFilterState {
  /** 选中的分层代码;'' = 全部 */
  tier: string
  setTier(code: string): void
}

export const useEnvFilter = create<EnvFilterState>()((set) => ({
  tier: (() => { try { return localStorage.getItem(KEY) || '' } catch { return '' } })(),
  setTier(code) {
    try { localStorage.setItem(KEY, code) } catch { /* 隐私模式 */ }
    set({ tier: code })
  },
}))

/** 选中分层下的环境代码;没选(全部)返回 null。分层清单还没加载时返回空数组(先什么都不显示,而不是闪一下全部)。 */
export function envsOfTier(tier: string): string[] | null {
  if (!tier) return null
  return (useEnvTierStore.getState().envsByTier[tier] || []).map((e) => e.code)
}

/** 当前筛选下,某个环境代码是否可见。 */
export function useEnvVisible(): (envCode: string) => boolean {
  const tier = useEnvFilter((s) => s.tier)
  const envsByTier = useEnvTierStore((s) => s.envsByTier)
  if (!tier) return () => true
  const set = new Set((envsByTier[tier] || []).map((e) => e.code))
  return (env) => set.has(env)
}

/** 列表接口用:当前筛选下的环境代码(null = 不筛)和一个可作 effect 依赖的 key。
 *  分层清单还没加载(或加载失败)时先不筛 —— 宁可先多看,也不要整页空着;加载完 key 变了会再拉一次。 */
export function useEnvParam(): { envs: string[] | null; key: string } {
  const tier = useEnvFilter((s) => s.tier)
  const envsByTier = useEnvTierStore((s) => s.envsByTier)
  const loaded = useEnvTierStore((s) => s.tiers.length > 0)
  if (!tier || !loaded) return { envs: null, key: '' }
  const envs = (envsByTier[tier] || []).map((e) => e.code)
  return { envs, key: tier + ':' + envs.join(',') }
}
