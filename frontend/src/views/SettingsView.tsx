import { useState, type InputHTMLAttributes, type ReactNode } from 'react'
import { Link } from 'react-router'
import clsx from 'clsx'
import { EyeOff, Shield, GitPullRequestArrow, Lock, Bell, Palette, ImageUp, KeyRound, Webhook, DatabaseZap, SearchCode, FolderKanban, Sparkles, type LucideIcon } from 'lucide-react'
import VButton from '@/components/common/VButton'
import VSwitch from '@/components/common/VSwitch'
import VSelect from '@/components/common/VSelect'
import MfaModal from '@/components/modals/MfaModal'
import IpAllowlistModal from '@/components/modals/IpAllowlistModal'
import WebhookPanel from '@/components/settings/WebhookPanel'
import ApiClientsPanel from '@/components/settings/ApiClientsPanel'
import SensitiveColumnsPanel from '@/components/settings/SensitiveColumnsPanel'
import ProjectsPanel from '@/components/settings/ProjectsPanel'
import BrandPanel from '@/components/settings/BrandPanel'
import BrandMark from '@/components/BrandMark'
import ChatChannelsPanel from './ChatChannelsPanel'
import { brandText } from '@/lib/brand'
import { APPROVAL_TIMEOUT_FALLBACK, APPROVAL_TIMEOUT_KEYS, CHAT_LANG_KEYS, CHAT_REGION_KEYS, CHAT_SECRETS, SESSION_TTL_KEYS, labelOf, keyOf, keyForLabel } from '@/lib/settingOptions'
import { confirmAction } from '@/lib/confirm'
import { useUIStore } from '@/stores/ui'
import { useAuthStore } from '@/stores/auth'
import { useBrand } from '@/hooks/useBrand'
import { useI18n } from '@/hooks/useI18n'
import { nav, useRoute } from '@/hooks/useNav'
import { useMountEffect, useUpdateEffect } from '@/hooks/effects'
import { useStateRef } from '@/hooks/useStateRef'
import { useUnsavedFlag } from '@/hooks/useUnsavedFlag'
import api from '@/api'
import type { Member } from '@/types'
import './SettingsView.scoped.css'

// Tabbed sections — only the active panel shows, so the page stays compact. 页签按主题分组
// 竖排在左侧:十个页签横排一行放不下,折到第二行的那一个像是漏掉的。
// own = 这一页自己保存(独立接口)或即时生效,底部的「保存设置」对它不起作用,就不显示,
// 免得人以为按一下能保存那一页的改动。
interface Tab { id: string; icon: LucideIcon; label: string; own?: boolean }
const tabGroups: { label: string; tabs: Tab[] }[] = [
  { label: 'setGrpCore', tabs: [
    { id: 'gateway', icon: Shield, label: 'setGw' },
    { id: 'approval', icon: GitPullRequestArrow, label: 'setAppr' },
    { id: 'meta', icon: DatabaseZap, label: 'setMeta' },
    { id: 'brand', icon: ImageUp, label: 'setBrand', own: true },
  ] },
  { label: 'setGrpSec', tabs: [
    { id: 'security', icon: Lock, label: 'setSec' },
    { id: 'sensitive', icon: EyeOff, label: 'sensTitle', own: true },
  ] },
  { label: 'setGrpBiz', tabs: [
    { id: 'bizquery', icon: SearchCode, label: 'setBiz' },
    { id: 'projects', icon: FolderKanban, label: 'prTitle', own: true },
  ] },
  { label: 'setGrpInteg', tabs: [
    { id: 'notify', icon: Bell, label: 'setNotify' },
    { id: 'webhook', icon: Webhook, label: 'setWebhookTab', own: true },
    { id: 'openapi', icon: KeyRound, label: 'setOpenApi', own: true },
    { id: 'ai', icon: Sparkles, label: 'setAi' },
  ] },
  { label: 'setGrpPersonal', tabs: [
    { id: 'appearance', icon: Palette, label: 'setAppearance', own: true },
  ] },
]
const allTabs = tabGroups.flatMap((g) => g.tabs)

// 每天的时刻 HH:MM;不合法(旧值、手改)就回到默认,不让一次保存因此整包被拒
const validHHMM = (v: unknown) => (typeof v === 'string' && /^([01]\d|2[0-3]):[0-5]\d$/.test(v) ? v : '03:00')
const bizInt = (v: unknown, def: number) => { const n = Math.round(Number(v)); return Number.isFinite(n) ? n : def }


/** 数字输入框的值:清空时是 ''(不是 0)—— 保存时由各自的 clamp 兜底。 */
type Num = number | ''
const num = (n: number): Num => n

const INITIAL = {
  apprTimeout: APPROVAL_TIMEOUT_FALLBACK as string,
  allowSelf: false,
  ttl: '8h' as string,
  idle: true,
  idleMinutes: num(15),
  // 管理后台空闲多少分钟退回用户后台(工单 09);后端再按会话空闲锁定时长封顶
  adminIdleMinutes: num(5),
  mfa: true,
  // Force every account to enrol before it may touch PROD. Off by default: turning
  // it on blocks production work for anyone not yet enrolled, so it is a rollout
  // decision rather than a default.
  mfaMandatory: false,
  // How long one PROD step-up vouches for a session on that instance.
  mfaGrace: 30,
  // IP allowlist
  ipAllowEnabled: false,
  ipAllow: '',
  // 公司 SSO(OIDC,只做认证)。存 tbl_setting 的 sso.*,即改即生效。
  ssoEnabled: false,
  ssoIssuer: '',
  ssoClientId: '',
  ssoClientSecret: '', // 从不回显:空着 = 不改
  ssoRedirectUrl: '',
  ssoScopes: 'openid email profile',
  ssoEmailClaim: 'email',
  // AI 辅助(ADR 0025)。默认关;密钥从不回显:空着 = 不改
  aiEnabled: false,
  aiProvider: 'anthropic' as 'anthropic' | 'openai',
  aiBaseUrl: '',
  aiModel: '',
  aiApiKey: '',
  aiTimeout: num(15),
  aiRiskJudge: false,
  aiRiskTiers: 'prod',
  aiReviewAssist: false,
  aiInspectAssist: false,
  lark: true,
  // Lark (飞书) channel config — the approval card is pushed to this bot webhook.
  larkWebhook: '',
  larkSecret: '',
  consoleURL: '',
  execTimeout: num(30), // command execution timeout, seconds
  // Web 命令行每批显示多少行;超出的"加载更多"(后端暂存,一条查询最多读 5 万行)
  resultPageSize: num(1000),
  approvalExecTimeout: num(3600), // 审批单执行每条语句的时限(秒),与终端的分开
  // 在线变更(生产大表加 / 删索引):多大的表改走在线变更、拷贝的块大小、库端繁忙时暂停的阈值
  oscMinRows: num(1000000),
  oscMinGB: num(1), // 界面按 GB 填,存的是字节
  oscMaxThreads: num(50),
  oscMaxLag: num(10), // 从库复制延迟阈值(秒),0 = 不看
  oscChunk: num(1000),
  scriptPath: '',
  // AI 巡检报告保存路径(.scratch/inspection-report);留空则不接收报告
  inspectionPath: '',
  exportPath: '',
  exportMaxRows: num(5000000), // per-job export caps; 0 = unlimited
  exportMaxBytes: num(2000000000),
  exportTimeout: num(1800), // per-job export execution budget, seconds
  exportRetention: num(3), // 归档在服务器上保留几天,0 = 永久保留
  // 回滚快照(数据变更回滚脚本):单条语句最多备份几行、保留几天、存放目录、总容量上限(MB)
  rbMaxRows: num(10000),
  rbRetention: num(7),
  rbPath: '',
  rbMaxTotalMB: num(10240),
  rbUserQuotaPct: num(20),
  // 元数据同步。默认**关着** —— 打开它意味着这台网关会周期性地登录每一台实例,
  // 那必须是一次明确的决定,不能因为升级了一个版本就自己开始跑。
  metaEnabled: false,
  metaIntervalHrs: num(24),
  metaConcurrency: num(2),
  // 连通性巡检。也默认**关着** —— 它同样会周期性地登录每一台实例,只是比抓元数据轻。
  connCheckEnabled: false,
  connCheckInterval: num(10),
  connCheckConcurrency: num(4),
  // 定期巡检(.scratch/db-inspect)。也默认**关着** —— 每天登录每一台支持巡检的实例采集运行状态。
  inspectEnabled: false,
  inspectDailyAt: '03:00',
  inspectConcurrency: num(2),
  // 慢查询与风险语句周报(#465):定时生成默认关着;周几(1 = 周一)、几点、慢语句阈值、每个列表几条、保留几周
  weeklyEnabled: false,
  weeklyWeekday: num(1),
  weeklyAt: '06:00',
  weeklySlowMs: num(1000),
  weeklyTopN: num(20),
  weeklyRetention: num(52),
  // 权限复核与临时角色(#489):很久没用 / 临时角色快到期 / 查询授权快到期的天数,临时角色每次最长天数的全局上限
  reviewStaleDays: num(90),
  reviewTempDays: num(3),
  reviewGrantDays: num(7),
  tempRoleMaxDays: num(30),
  // 诊断单二期:止血单有效期、止血后复检延迟(分钟)
  incidentKillTtl: num(5),
  incidentRecheck: num(3),
  // 业务方数据查询的全局值。保存时服务端整体校验(默认不超过上限、上限不超过硬边界),
  // 不合法的一项都不存 —— 这里只做输入框层面的整数处理,范围以服务端为准。
  bizDefaultMaxRows: num(1000),
  bizMaxRowsCap: num(10000),
  bizDefaultTimeoutSec: num(30),
  bizTimeoutCapSec: num(300),
  bizMaxGrantDays: num(90),
  bizMaxConcurrentPerUser: num(2),
  bizMaxConcurrentPerSource: num(5),
  bizMaxDailyPerUser: num(0),
  bizExportEnabled: false,
  // 申请数据查询权限的方式:internal = 在网关里提交审批单(默认);external = 跳外部系统(bizApplyUrl)
  bizApplyMode: 'internal' as 'internal' | 'external',
  bizApplyUrl: '',
  // 聊天审批机器人。默认值与后端的种子、以及读不到键时的默认值一致:老库第一次整包保存只会把它们存下来,
  // 不会顺手打开。
  chatCardLang: 'zh' as string,
  chatLarkEnabled: false,
  chatLarkRegion: 'feishu' as string,
  chatLarkAppId: '',
  chatLarkAppSecret: '',
  chatTelegramEnabled: false,
  chatTelegramBotToken: '',
  chatTelegramIncludeSql: false,
  chatTelegramProxy: '', // 键名是 proxyToken:代理地址可能带口令,按密钥存
}
export type SettingsForm = typeof INITIAL
type Form = SettingsForm
/** 表单里取值为某一类型的那些字段 */
type KeysOf<V> = { [K in keyof Form]: Form[K] extends V ? (V extends Form[K] ? K : never) : never }[keyof Form]

/** 这一页上的机密:设置键 → 表单里的字段 */
const SECRETS = { 'notify.larkSecret': 'larkSecret', 'sso.clientSecret': 'ssoClientSecret', 'ai.apiKey': 'aiApiKey', ...CHAT_SECRETS } as const satisfies Record<string, KeysOf<string>>

// 数值设置的读与存都过它:默认值和上下界各只写一次。以前每个数值设置把默认值写在
// 三处(ref 初始化、读取、保存)、上下界写在两处(保存、模板的 min/max),漏改一处就
// 悄悄不一致 —— 而服务端还会再夹一遍,这里夹是为了让人当场看见被改成了什么。
function clampInt(v: unknown, def: number, min: number, max: number) {
  return Math.max(min, Math.min(max, Math.round(Number(v) || def)))
}

function parse<T>(raw: string | undefined, def: T): T {
  if (raw === undefined) return def
  try { return JSON.parse(raw) as T } catch { return def }
}

/** 服务端存着的那份设置 → 表单。两个 IP 白名单之外的密钥类字段一律留空(见各处注释)。 */
function formOf(g: Record<string, string | undefined>): Form {
  return {
    allowSelf: parse(g['approval.allowSelfApprove'], false),
    mfa: parse(g['security.requireMFA'], true),
    mfaMandatory: parse(g['security.mfaMandatory'], false),
    mfaGrace: Number(parse(g['security.mfaGraceMinutes'], 30)) || 30,
    idle: parse(g['security.idleLock'], true),
    idleMinutes: Number(parse(g['security.idleMinutes'], 15)) || 15,
    adminIdleMinutes: Number(parse(g['security.adminIdleMinutes'], 5)) || 5,
    lark: parse(g['notify.lark'], true),
    larkWebhook: parse<string>(g['notify.larkWebhook'], ''),
    // The secret is never returned; keep the field blank (blank on save == keep
    // unchanged) and just remember whether one is on file. (R3)
    larkSecret: '',
    consoleURL: parse<string>(g['notify.consoleURL'], ''),
    apprTimeout: keyOf(parse<string>(g['approval.onTimeout'], ''), APPROVAL_TIMEOUT_KEYS, APPROVAL_TIMEOUT_FALLBACK),
    ttl: keyOf(parse<string>(g['security.sessionTTL'], '8h'), SESSION_TTL_KEYS, '8h'),
    ipAllow: parse<string>(g['security.ipAllowlist'], ''),
    ipAllowEnabled: parse<boolean>(g['security.ipAllowEnabled'], false),
    ssoEnabled: parse<boolean>(g['sso.enabled'], false),
    ssoIssuer: parse<string>(g['sso.issuer'], ''),
    ssoClientId: parse<string>(g['sso.clientId'], ''),
    ssoClientSecret: '',
    ssoRedirectUrl: parse<string>(g['sso.redirectUrl'], ''),
    ssoScopes: parse<string>(g['sso.scopes'], 'openid email profile') || 'openid email profile',
    ssoEmailClaim: parse<string>(g['sso.emailClaim'], 'email') || 'email',
    aiEnabled: parse<boolean>(g['ai.enabled'], false),
    aiProvider: parse<string>(g['ai.provider'], 'anthropic') === 'openai' ? 'openai' : 'anthropic',
    aiBaseUrl: parse<string>(g['ai.baseUrl'], ''),
    aiModel: parse<string>(g['ai.model'], ''),
    aiApiKey: '',
    aiTimeout: clampInt(parse(g['ai.timeoutSec'], 15), 15, 3, 120),
    aiRiskJudge: parse<boolean>(g['ai.riskJudge'], false),
    aiRiskTiers: parse<string>(g['ai.riskTiers'], 'prod'),
    aiReviewAssist: parse<boolean>(g['ai.reviewAssist'], false),
    aiInspectAssist: parse<boolean>(g['ai.inspectAssist'], false),
    scriptPath: parse<string>(g['script.savePath'], ''),
    inspectionPath: parse<string>(g['inspection.savePath'], ''),
    exportPath: parse<string>(g['export.savePath'], ''),
    exportMaxRows: Number(parse(g['export.maxRows'], 5000000)),
    exportMaxBytes: Number(parse(g['export.maxBytes'], 2000000000)),
    exportTimeout: Number(parse(g['export.execTimeout'], 1800)) || 1800,
    // `|| 3` 会把用户设的 0(永久保留)悄悄改回 3,所以这里不能用它兜底。
    exportRetention: Math.max(0, Number(parse(g['export.retentionDays'], 3))),
    rbMaxRows: Math.max(1, Number(parse(g['rollback.maxRows'], 10000))),
    rbRetention: Math.max(1, Number(parse(g['rollback.retentionDays'], 7))),
    rbPath: parse<string>(g['rollback.savePath'], ''),
    rbMaxTotalMB: Math.max(1, Number(parse(g['rollback.maxTotalMB'], 10240))),
    rbUserQuotaPct: Math.min(100, Math.max(1, Number(parse(g['rollback.userQuotaPct'], 20)))),
    execTimeout: clampInt(parse(g['gateway.execTimeout'], 30), 30, 1, 3600),
    resultPageSize: clampInt(parse(g['terminal.resultPageSize'], 1000), 1000, 100, 50000),
    approvalExecTimeout: clampInt(parse(g['gateway.approvalExecTimeout'], 3600), 3600, 1, 86400),
    oscMinRows: Math.max(1, Number(parse(g['osc.minRows'], 1000000)) || 1000000),
    oscMinGB: Math.max(0.01, Number(parse(g['osc.minBytes'], 1 << 30)) / (1 << 30) || 1),
    oscMaxThreads: clampInt(parse(g['osc.maxThreadsRunning'], 50), 50, 0, 10000),
    oscMaxLag: clampInt(parse(g['osc.maxReplicaLagSec'], 10), 10, 0, 86400),
    oscChunk: clampInt(parse(g['osc.chunkSize'], 1000), 1000, 1, 100000),
    metaEnabled: parse(g['meta.sync.enabled'], false),
    metaIntervalHrs: clampInt(parse(g['meta.sync.intervalHours'], 24), 24, 1, 720),
    bizDefaultMaxRows: bizInt(parse(g['bizQuery.defaultMaxRows'], 1000), 1000),
    bizMaxRowsCap: bizInt(parse(g['bizQuery.maxRowsCap'], 10000), 10000),
    bizDefaultTimeoutSec: bizInt(parse(g['bizQuery.defaultTimeoutSec'], 30), 30),
    bizTimeoutCapSec: bizInt(parse(g['bizQuery.timeoutCapSec'], 300), 300),
    bizMaxGrantDays: bizInt(parse(g['bizQuery.maxGrantDays'], 90), 90),
    bizMaxConcurrentPerUser: bizInt(parse(g['bizQuery.maxConcurrentPerUser'], 2), 2),
    bizMaxConcurrentPerSource: bizInt(parse(g['bizQuery.maxConcurrentPerSource'], 5), 5),
    bizMaxDailyPerUser: bizInt(parse(g['bizQuery.maxDailyPerUser'], 0), 0),
    bizExportEnabled: parse(g['bizQuery.exportEnabled'], false),
    bizApplyMode: parse<string>(g['bizQuery.applyMode'], 'internal') === 'external' ? 'external' : 'internal',
    bizApplyUrl: parse<string>(g['bizQuery.applyUrl'], ''),
    metaConcurrency: clampInt(parse(g['meta.sync.concurrency'], 2), 2, 1, 8),
    connCheckEnabled: parse(g['conn.check.enabled'], false),
    connCheckInterval: clampInt(parse(g['conn.check.intervalMinutes'], 10), 10, 1, 1440),
    connCheckConcurrency: clampInt(parse(g['conn.check.concurrency'], 4), 4, 1, 16),
    inspectEnabled: parse(g['inspect.enabled'], false),
    inspectDailyAt: validHHMM(parse<string>(g['inspect.dailyAt'], '03:00')),
    inspectConcurrency: clampInt(parse(g['inspect.concurrency'], 2), 2, 1, 8),
    reviewStaleDays: clampInt(parse(g['review.staleDays'], 90), 90, 1, 3650),
    reviewTempDays: clampInt(parse(g['review.tempExpiringDays'], 3), 3, 1, 90),
    reviewGrantDays: clampInt(parse(g['review.grantExpiringDays'], 7), 7, 1, 365),
    tempRoleMaxDays: clampInt(parse(g['tempRole.maxDays'], 30), 30, 1, 365),
    weeklyEnabled: parse(g['weekly.enabled'], false),
    weeklyWeekday: clampInt(parse(g['weekly.weekday'], 1), 1, 1, 7),
    weeklyAt: validHHMM(parse<string>(g['weekly.at'], '06:00')),
    weeklySlowMs: clampInt(parse(g['weekly.slowMs'], 1000), 1000, 1, 3600000),
    weeklyTopN: clampInt(parse(g['weekly.topN'], 20), 20, 1, 200),
    weeklyRetention: clampInt(parse(g['weekly.retentionWeeks'], 52), 52, 1, 520),
    incidentKillTtl: clampInt(parse(g['incident.killTtlMinutes'], 5), 5, 1, 30),
    incidentRecheck: clampInt(parse(g['incident.recheckMinutes'], 3), 3, 1, 30),
    chatCardLang: keyOf(parse<string>(g['chat.cardLang'], ''), CHAT_LANG_KEYS, 'zh'),
    chatLarkEnabled: parse<boolean>(g['chat.lark.enabled'], false),
    chatLarkRegion: keyOf(parse<string>(g['chat.lark.region'], ''), CHAT_REGION_KEYS, 'feishu'),
    chatLarkAppId: parse<string>(g['chat.lark.appId'], ''),
    chatLarkAppSecret: '', // 密钥不回显,留空 = 不改
    chatTelegramEnabled: parse<boolean>(g['chat.telegram.enabled'], false),
    chatTelegramBotToken: '',
    chatTelegramIncludeSql: parse<boolean>(g['chat.telegram.includeSql'], false),
    chatTelegramProxy: '',
  }
}

// 底部「保存设置」要存的那一整份。保存与"改没改过"(管理后台空闲锁屏,2026-10-26 回归排查 10)共用它。
function settingsPayload(f: Form) {
  // The model holds the stored key, so saving needs no reverse lookup against
  // the current language (EF11).
  const onTimeout = keyOf(f.apprTimeout, APPROVAL_TIMEOUT_KEYS, APPROVAL_TIMEOUT_FALLBACK)
  const ttlKey = keyOf(f.ttl, SESSION_TTL_KEYS, '8h')
  return {
    'approval.onTimeout': onTimeout,
    'approval.allowSelfApprove': f.allowSelf,
    'gateway.execTimeout': clampInt(f.execTimeout, 30, 1, 3600),
    'terminal.resultPageSize': clampInt(f.resultPageSize, 1000, 100, 50000),
    'gateway.approvalExecTimeout': clampInt(f.approvalExecTimeout, 3600, 1, 86400),
    'osc.minRows': Math.max(1, Math.round(Number(f.oscMinRows) || 1000000)),
    'osc.minBytes': Math.max(1 << 20, Math.round((Number(f.oscMinGB) || 1) * (1 << 30))),
    'osc.maxThreadsRunning': clampInt(f.oscMaxThreads, 50, 0, 10000),
    'osc.maxReplicaLagSec': clampInt(f.oscMaxLag, 10, 0, 86400),
    'osc.chunkSize': clampInt(f.oscChunk, 1000, 1, 100000),
    'script.savePath': f.scriptPath.trim(),
    'inspection.savePath': f.inspectionPath.trim(),
    'export.savePath': f.exportPath.trim(),
    // 0 = unlimited; negative input is meaningless, clamp to 0
    'export.maxRows': Math.max(0, Math.round(Number(f.exportMaxRows) || 0)),
    'export.maxBytes': Math.max(0, Math.round(Number(f.exportMaxBytes) || 0)),
    'export.execTimeout': Math.max(1, Math.round(Number(f.exportTimeout) || 1800)),
    // 0 = 永久保留,和 maxRows 的 0=不限一致;负数是笔误,归零
    'export.retentionDays': Math.max(0, Math.round(Number(f.exportRetention) || 0)),
    'rollback.maxRows': Math.max(1, Math.round(Number(f.rbMaxRows) || 10000)),
    'rollback.retentionDays': Math.max(1, Math.round(Number(f.rbRetention) || 7)),
    'rollback.savePath': f.rbPath.trim(),
    'rollback.maxTotalMB': Math.max(1, Math.round(Number(f.rbMaxTotalMB) || 10240)),
    'rollback.userQuotaPct': Math.min(100, Math.max(1, Math.round(Number(f.rbUserQuotaPct) || 20))),
    'meta.sync.enabled': f.metaEnabled,
    'meta.sync.intervalHours': clampInt(f.metaIntervalHrs, 24, 1, 720),
    'bizQuery.defaultMaxRows': bizInt(f.bizDefaultMaxRows, 1000),
    'bizQuery.maxRowsCap': bizInt(f.bizMaxRowsCap, 10000),
    'bizQuery.defaultTimeoutSec': bizInt(f.bizDefaultTimeoutSec, 30),
    'bizQuery.timeoutCapSec': bizInt(f.bizTimeoutCapSec, 300),
    'bizQuery.maxGrantDays': bizInt(f.bizMaxGrantDays, 90),
    'bizQuery.maxConcurrentPerUser': bizInt(f.bizMaxConcurrentPerUser, 2),
    'bizQuery.maxConcurrentPerSource': bizInt(f.bizMaxConcurrentPerSource, 5),
    'bizQuery.maxDailyPerUser': bizInt(f.bizMaxDailyPerUser, 0),
    'bizQuery.exportEnabled': f.bizExportEnabled,
    'bizQuery.applyMode': f.bizApplyMode,
    'bizQuery.applyUrl': (f.bizApplyUrl || '').trim(),
    'meta.sync.concurrency': clampInt(f.metaConcurrency, 2, 1, 8),
    'conn.check.enabled': f.connCheckEnabled,
    'conn.check.intervalMinutes': clampInt(f.connCheckInterval, 10, 1, 1440),
    'conn.check.concurrency': clampInt(f.connCheckConcurrency, 4, 1, 16),
    'inspect.enabled': f.inspectEnabled,
    'inspect.dailyAt': validHHMM(f.inspectDailyAt),
    'inspect.concurrency': clampInt(f.inspectConcurrency, 2, 1, 8),
    'review.staleDays': clampInt(f.reviewStaleDays, 90, 1, 3650),
    'review.tempExpiringDays': clampInt(f.reviewTempDays, 3, 1, 90),
    'review.grantExpiringDays': clampInt(f.reviewGrantDays, 7, 1, 365),
    'tempRole.maxDays': clampInt(f.tempRoleMaxDays, 30, 1, 365),
    'weekly.enabled': f.weeklyEnabled,
    'weekly.weekday': clampInt(f.weeklyWeekday, 1, 1, 7),
    'weekly.at': validHHMM(f.weeklyAt),
    'weekly.slowMs': clampInt(f.weeklySlowMs, 1000, 1, 3600000),
    'weekly.topN': clampInt(f.weeklyTopN, 20, 1, 200),
    'weekly.retentionWeeks': clampInt(f.weeklyRetention, 52, 1, 520),
    'incident.killTtlMinutes': clampInt(f.incidentKillTtl, 5, 1, 30),
    'incident.recheckMinutes': clampInt(f.incidentRecheck, 3, 1, 30),
    'security.sessionTTL': ttlKey,
    'security.requireMFA': f.mfa,
    'security.mfaMandatory': f.mfaMandatory,
    'security.mfaGraceMinutes': f.mfaGrace,
    'security.idleLock': f.idle,
    'security.idleMinutes': Math.max(1, Math.round(Number(f.idleMinutes) || 15)),
    'security.adminIdleMinutes': Math.max(1, Math.round(Number(f.adminIdleMinutes) || 5)),
    'security.ipAllowlist': f.ipAllow,
    'security.ipAllowEnabled': f.ipAllowEnabled,
    'sso.enabled': f.ssoEnabled,
    'sso.issuer': f.ssoIssuer.trim(),
    'sso.clientId': f.ssoClientId.trim(),
    'sso.clientSecret': f.ssoClientSecret.trim(),
    'sso.redirectUrl': f.ssoRedirectUrl.trim(),
    'sso.scopes': f.ssoScopes.trim() || 'openid email profile',
    'sso.emailClaim': f.ssoEmailClaim.trim() || 'email',
    'ai.enabled': f.aiEnabled,
    'ai.provider': f.aiProvider,
    'ai.baseUrl': f.aiBaseUrl.trim(),
    'ai.model': f.aiModel.trim(),
    'ai.apiKey': f.aiApiKey.trim(),
    'ai.timeoutSec': clampInt(f.aiTimeout, 15, 3, 120),
    'ai.riskJudge': f.aiRiskJudge,
    'ai.riskTiers': f.aiRiskTiers.trim(),
    'ai.reviewAssist': f.aiReviewAssist,
    'ai.inspectAssist': f.aiInspectAssist,
    'notify.lark': f.lark,
    'notify.larkWebhook': f.larkWebhook.trim(),
    'notify.larkSecret': f.larkSecret.trim(),
    'notify.consoleURL': f.consoleURL.trim(),
    'chat.cardLang': keyOf(f.chatCardLang, CHAT_LANG_KEYS, 'zh'),
    'chat.lark.enabled': f.chatLarkEnabled,
    'chat.lark.region': keyOf(f.chatLarkRegion, CHAT_REGION_KEYS, 'feishu'),
    'chat.lark.appId': f.chatLarkAppId.trim(),
    'chat.lark.appSecret': f.chatLarkAppSecret.trim(),
    'chat.telegram.enabled': f.chatTelegramEnabled,
    'chat.telegram.botToken': f.chatTelegramBotToken.trim(),
    'chat.telegram.includeSql': f.chatTelegramIncludeSql,
    'chat.telegram.proxyToken': f.chatTelegramProxy.trim(),
  }
}
// 改没改过:和读进来 / 上次保存时的那一份比。两个 IP 白名单在各自的弹窗里即存即生效,不算在内。
function dirtyView(f: Form) {
  const p: Record<string, unknown> = settingsPayload(f)
  delete p['security.ipAllowlist']
  delete p['security.ipAllowEnabled']
  return JSON.stringify(p)
}

/** 数字输入框:能解析就是数字,清空就是 '';失焦时把 "007" 这类写法收成 "7"。 */
function NumInput({ value, onChange, ...rest }: Omit<InputHTMLAttributes<HTMLInputElement>, 'value' | 'onChange'> & { value: Num; onChange: (v: Num) => void }) {
  return (
    <input
      {...rest} type="number" className="lkin" value={value}
      onChange={(e) => { const n = parseFloat(e.target.value); onChange(isNaN(n) ? '' : n) }}
      onBlur={(e) => { if (e.target.value !== String(value)) e.target.value = String(value) }}
    />
  )
}

/** 一行设置:左边标题 + 说明(词条 key),右边控件。 */
function Row({ title, desc, last, children, ...rest }: { title: string; desc?: string; last?: boolean; children?: ReactNode; 'data-testid'?: string }) {
  const { t } = useI18n()
  return (
    <div {...rest} className={clsx('srow', last && 'last')}>
      <div className="grow"><div className="rt">{t(title)}</div>{desc && <div className="rd">{t(desc)}</div>}</div>
      {children}
    </div>
  )
}

/** 一张设置卡的页眉。 */
function Head({ icon: Icon, title, desc }: { icon: LucideIcon; title: string; desc: string }) {
  const { t } = useI18n()
  return (
    <div className="shead"><div className="sic"><Icon size={17} color="var(--accent-text)" /></div><div><div className="st">{t(title)}</div><div className="ss">{t(desc)}</div></div></div>
  )
}

// The approval chain is the "DBA 负责人" role membership — managed on the
// Permissions page, not here (settings only displays it).
function goPerms() { void nav.push('/admin/permissions') }

export default function SettingsView() {
  const { t } = useI18n()
  const route = useRoute()
  const { notify, notifyError, setLang, setTheme } = useUIStore.getState()
  const lang = useUIStore((s) => s.lang)
  const theme = useUIStore((s) => s.theme)
  const { logo: brandLogo } = useBrand()

  // 当前页签记在地址里(?tab=),刷新、分享链接都回到同一页。
  const [activeTab, setActiveTab] = useState(() => {
    const initial = String(route.query.tab || '')
    return allTabs.some((tb) => tb.id === initial) ? initial : 'gateway'
  })
  useUpdateEffect(() => {
    if (route.query.tab !== activeTab) void nav.replace({ query: { ...route.query, tab: activeTab } })
  }, [activeTab])
  // 已在本页时改地址(浏览器后退、点站内链接)不会重建组件,要跟着地址切页签。
  useUpdateEffect(() => {
    const q = route.query.tab
    if (typeof q === 'string' && allTabs.some((tb) => tb.id === q)) setActiveTab(q)
  }, [route.query.tab])
  const showSave = !allTabs.find((tb) => tb.id === activeTab)?.own
  /** 面板一直挂着、只切显隐:切走再切回来,没保存的改动还在。 */
  const showOn = (id: string) => (activeTab === id ? undefined : { display: 'none' })

  // per-user MFA enrollment (distinct from the requireMFA policy toggle)
  const [mfaModalOpen, setMfaModalOpen] = useState(false)
  const mfaBound = useAuthStore((s) => s.me?.mfaEnabled ?? false)
  async function onMfaChanged() {
    try { await useAuthStore.getState().fetchMe() } catch { /* ignore */ }
  }

  const [f, setF, fRef] = useStateRef<Form>(INITIAL)
  // 线上设置读成功之前,表单里只是默认值:这时任何保存都会拿默认值盖掉线上设置(包括 IP 白名单、
  // 强制 MFA)。读取中与读失败一律不让存;读失败要说出来,给一个重试。
  const [loadState, setLoadState, loadStateRef] = useStateRef<'loading' | 'ok' | 'err'>('loading')
  function notReady() {
    if (loadStateRef.current === 'ok') return false
    notify(t('setNotLoadedSave'), 'error')
    return true
  }
  const patch = (p: Partial<Form>) => setF((v) => ({ ...v, ...p }))
  const setter = <K extends keyof Form>(k: K) => (v: Form[K]) => patch({ [k]: v } as Pick<Form, K>)

  // 部署配置里拉了 SSO 总闸:这里存什么都不生效,所有人走口令登录。
  const [ssoForcedOff, setSsoForcedOff] = useState(false)
  const [ipModalOpen, setIpModalOpen] = useState(false)
  // 管理后台 IP 白名单(工单 08):只作用于管理接口;列表为空不限制,本机始终放行。
  const [adminIpEnabled, setAdminIpEnabled] = useState(false)
  const [adminIpList, setAdminIpList] = useState('')
  const [adminIpModalOpen, setAdminIpModalOpen] = useState(false)
  // 部署配置拉了总闸(AEGISDB_ADMIN_IP_ALLOWLIST_DISABLED):这里存什么都不生效
  const [adminIpForcedOff, setAdminIpForcedOff] = useState(false)
  // 两个白名单都是**先存、存成了再改界面**。从前反过来:先把徽标改成「已启用」、关掉弹窗,再去存,
  // 存失败也不报 —— 页面说白名单开着,其实一条都没生效(2026-10 审查)。失败时弹窗留着,改动不丢。
  async function onAdminIpSave(payload: { enabled: boolean; list: string }) {
    if (notReady()) return
    try {
      await api.saveSettings({ 'security.adminIpAllowEnabled': payload.enabled, 'security.adminIpAllowlist': payload.list })
    } catch (e) {
      notifyError(e, t('saveFailed'))
      return
    }
    setAdminIpEnabled(payload.enabled)
    setAdminIpList(payload.list)
    setAdminIpModalOpen(false)
    notify(t('settingsSaved'), 'success')
  }
  async function onIpSave(payload: { enabled: boolean; list: string }) {
    if (notReady()) return
    try {
      await api.saveSettings({ 'security.ipAllowEnabled': payload.enabled, 'security.ipAllowlist': payload.list })
    } catch (e) {
      notifyError(e, t('saveFailed'))
      return
    }
    patch({ ipAllowEnabled: payload.enabled, ipAllow: payload.list })
    setIpModalOpen(false)
    notify(t('settingsSaved'), 'success')
  }

  const [secretsSet, setSecretsSet] = useState<Record<string, boolean>>({})
  const [larkTest, setLarkTest, larkTestRef] = useStateRef<{ state: 'idle' | 'sending' | 'ok' | 'err'; msg: string }>({ state: 'idle', msg: '' })
  async function testLark() {
    if (larkTestRef.current.state === 'sending') return
    if (notReady()) return
    setLarkTest({ state: 'sending', msg: '' })
    try {
      await api.saveSettings({ 'notify.larkWebhook': f.larkWebhook.trim(), 'notify.larkSecret': f.larkSecret.trim(), 'notify.consoleURL': f.consoleURL.trim() })
      const r = await api.testLark()
      setLarkTest({ state: r.ok ? 'ok' : 'err', msg: r.message })
    } catch { setLarkTest({ state: 'err', msg: t('larkTestFail') }) }
  }
  // 测试 AI 设置:用表单里现在填的值(没保存也能测);密钥留空 = 用已保存的
  const [aiTest, setAiTest, aiTestRef] = useStateRef<{ state: 'idle' | 'sending' | 'ok' | 'err'; msg: string }>({ state: 'idle', msg: '' })
  async function testAI() {
    if (aiTestRef.current.state === 'sending') return
    setAiTest({ state: 'sending', msg: '' })
    try {
      const r = await api.testAI({ provider: f.aiProvider, baseUrl: f.aiBaseUrl.trim(), model: f.aiModel.trim(), apiKey: f.aiApiKey.trim() })
      setAiTest({ state: 'ok', msg: t('setAiTestOk', { model: r.model, ms: r.latencyMs }) })
    } catch (e) { setAiTest({ state: 'err', msg: (e instanceof Error && e.message) || t('setAiTestFail') }) }
  }
  // 清除一个已配置的密钥(工单 02 第 8 条):后端约定 null = 清除,"" = 不改。即点即存,不等底部的保存 ——
  // 清除是一个明确的动作,与"这次没填"是两回事。
  async function clearSecret(key: keyof typeof SECRETS) {
    if (notReady()) return
    if (!(await confirmAction(t('secretClearConfirm')))) return
    try {
      await api.saveSettings({ [key]: null })
      setSecretsSet((v) => ({ ...v, [key]: false }))
      setter(SECRETS[key])('')
      notify(t('secretCleared'), 'success')
    } catch (e) {
      notifyError(e, t('saveFailed'))
    }
  }
  const [saved, setSaved] = useState(false)
  const [saves, setSaves] = useState(0) // 存成过几次:审批机器人据此马上重取状态
  const [approvers, setApprovers] = useState<Member[]>([])

  const [baseline, setBaseline] = useState('')
  const takeBaseline = () => setBaseline(dirtyView(fRef.current))
  useUnsavedFlag(!!baseline && dirtyView(f) !== baseline)

  async function load() {
    setLoadState('loading')
    try {
      const s = await api.settings()
      setF(formOf(s.settings || {}))
      setSecretsSet(s.secretsSet ?? {})
      setAdminIpEnabled(parse<boolean>(s.settings?.['security.adminIpAllowEnabled'], false))
      setAdminIpList(parse<string>(s.settings?.['security.adminIpAllowlist'], ''))
      setAdminIpForcedOff(!!(s as any).adminIpAllowlistForcedOff)
      api.ssoConfig().then((c) => { setSsoForcedOff(!!c.forcedOff) }).catch(() => { /* 读不到就不提示 */ })
    } catch {
      setLoadState('err')
      return
    }
    takeBaseline()
    setLoadState('ok')
  }
  useMountEffect(() => {
    void load()
    void (async () => {
      try { setApprovers((await api.approvalChain()).chain ?? []) } catch { /* ignore */ }
    })()
  })

  async function save() {
    if (notReady()) return
    try {
      const p = settingsPayload(fRef.current)
      await api.saveSettings(p)
      // 存进去的密钥不留在页面里
      for (const key of Object.keys(CHAT_SECRETS) as (keyof typeof CHAT_SECRETS)[]) {
        if (!p[key]) continue
        setSecretsSet((v) => ({ ...v, [key]: true }))
        setter(CHAT_SECRETS[key])('')
      }
      takeBaseline()
      setSaves((v) => v + 1)
      setSaved(true)
      setTimeout(() => setSaved(false), 2200)
      notify(t('settingsSaved'), 'success')
    } catch (e) {
      notifyError(e, t('saveFailed')) // R28: no more silent failure
    }
  }

  // 表单字段 → 控件的绑定
  const n = (k: KeysOf<Num>) => ({ value: f[k] as Num, onChange: setter(k) as (v: Num) => void })
  // 回调地址的建议值:按这个页面所在的位置推出网关的访问地址(网关可能挂在子路径下)。
  // 它要原样登记到身份服务的允许回调列表里。
  const ssoCallbackSuggestion = window.location.origin + window.location.pathname.replace(/\/?$/, '/') + 'api/v1/auth/oidc/callback'
  const sw = (k: KeysOf<boolean>) => ({ value: f[k] as boolean, onChange: setter(k) as (v: boolean) => void })
  const tx = (k: KeysOf<string>) => ({ value: (f[k] as string) ?? '', onChange: (e: { target: { value: string } }) => setter(k)(e.target.value) })

  return (
    <div className="scy page">
      {/* Tab bar: switch between setting groups instead of one long scroll.
          刻意放在 .col 外面 —— 见 SettingsView.scoped.css 里 .tabs 的注释。 */}
      <div className="v-head">
        <div className="v-head-l">
          <div className="v-eyebrow">SETTINGS</div>
          <div className="v-h1">{t('t_settings')}</div>
        </div>
      </div>
      <div className="layout">
        <nav className="tabs">
          {tabGroups.map((g) => (
            <TabGroup key={g.label} label={g.label} tabs={g.tabs} active={activeTab} onPick={setActiveTab} />
          ))}
          {/* About */}
          <div className="about">
            <div className={clsx('alogo', !!brandLogo && 'custom')}><BrandMark size={15} /></div>
            <div><div className="an">{brandText(lang)}</div><div className="av">{t('verLabel')} 2.4.1</div><div className="av">{t('buildLabel')} 20260624</div></div>
          </div>
        </nav>
        <div className="col">
          {loadState === 'err' && (
            <div className="loaderr" role="alert" data-testid="settings-load-failed">
              <span className="grow">{t('setLoadFailed')}</span>
              <VButton height="30px" onClick={() => void load()}>{t('setLoadRetry')}</VButton>
            </div>
          )}

          {/* Gateway */}
          <section style={showOn('gateway')} className="card">
            <Head icon={Shield} title="setGw" desc="setGwSub" />
            {/* 无 WHERE 的 DELETE / UPDATE 按分层开关(迁移 0030),开关在【环境分层】页 ——
                判定的另外两层也在那套按分层的规则里,不该有第二个能改同一件事的地方。 */}
            <Row title="setStrict" desc="setStrictD"><Link className="srlink" to="/admin/env-tiers">{t('pStrictGo')}</Link></Row>
            <Row title="setTimeout" desc="setTimeoutD"><div className="w160"><NumInput {...n('execTimeout')} min="1" max="3600" /></div></Row>
            <Row title="setPageSize" desc="setPageSizeD"><div className="w160"><NumInput {...n('resultPageSize')} min="100" max="50000" data-testid="result-page-size" /></div></Row>
            <Row title="setApprovalTimeout" desc="setApprovalTimeoutD"><div className="w160"><NumInput {...n('approvalExecTimeout')} min="1" max="86400" data-testid="set-approval-timeout" /></div></Row>
            <Row title="setOscMinRows" desc="setOscMinRowsD"><div className="w160"><NumInput {...n('oscMinRows')} min="1" data-testid="set-osc-rows" /></div></Row>
            <Row title="setOscMinGB" desc="setOscMinGBD"><div className="w160"><NumInput {...n('oscMinGB')} min="0.01" step="0.1" data-testid="set-osc-gb" /></div></Row>
            <Row title="setOscThreads" desc="setOscThreadsD"><div className="w160"><NumInput {...n('oscMaxThreads')} min="0" data-testid="set-osc-threads" /></div></Row>
            <Row title="setOscLag" desc="setOscLagD"><div className="w160"><NumInput {...n('oscMaxLag')} min="0" data-testid="set-osc-lag" /></div></Row>
            <Row title="setOscChunk" desc="setOscChunkD"><div className="w160"><NumInput {...n('oscChunk')} min="1" data-testid="set-osc-chunk" /></div></Row>
            <Row title="setScriptPath" desc="setScriptPathD"><input {...tx('scriptPath')} className="pathinput" placeholder={t('setScriptPathPlaceholder')} /></Row>
            <Row title="setInspectionPath" desc="setInspectionPathD"><input {...tx('inspectionPath')} className="pathinput" data-testid="inspection-path" placeholder={t('setInspectionPathPlaceholder')} /></Row>
            <Row title="setExportPath" desc="setExportPathD"><input {...tx('exportPath')} className="pathinput" placeholder={t('setExportPathPlaceholder')} /></Row>
            <Row title="setExportMaxRows" desc="setExportMaxRowsD"><div className="w160"><NumInput {...n('exportMaxRows')} min="0" /></div></Row>
            <Row title="setExportMaxBytes" desc="setExportMaxBytesD"><div className="w160"><NumInput {...n('exportMaxBytes')} min="0" /></div></Row>
            <Row title="setExportTimeout" desc="setExportTimeoutD"><div className="w160"><NumInput {...n('exportTimeout')} min="1" /></div></Row>
            <Row title="setExportRetention" desc="setExportRetentionD"><div className="w160"><NumInput {...n('exportRetention')} min="0" /></div></Row>
            <Row title="setRbMaxRows" desc="setRbMaxRowsD"><div className="w160"><NumInput {...n('rbMaxRows')} min="1" data-testid="set-rb-rows" /></div></Row>
            <Row title="setRbRetention" desc="setRbRetentionD"><div className="w160"><NumInput {...n('rbRetention')} min="1" data-testid="set-rb-days" /></div></Row>
            <Row title="setRbMaxTotal" desc="setRbMaxTotalD"><div className="w160"><NumInput {...n('rbMaxTotalMB')} min="1" data-testid="set-rb-total" /></div></Row>
            <Row title="setRbUserQuota" desc="setRbUserQuotaD"><div className="w160"><NumInput {...n('rbUserQuotaPct')} min="1" max="100" data-testid="set-rb-quota" /></div></Row>
            <Row title="setRbPath" desc="setRbPathD" last><input {...tx('rbPath')} className="pathinput" placeholder={t('setRbPathPlaceholder')} data-testid="set-rb-path" /></Row>
          </section>

          {/* 业务方数据查询 */}
          <section style={showOn('bizquery')} className="card" data-testid="biz-settings">
            <Head icon={SearchCode} title="setBiz" desc="setBizSub" />
            <Row title="setBizRows" desc="setBizRowsD">
              <div className="pair"><NumInput {...n('bizDefaultMaxRows')} min="1" data-testid="biz-default-rows" /><span>/</span><NumInput {...n('bizMaxRowsCap')} min="1" max="100000" /></div></Row>
            <Row title="setBizTimeout" desc="setBizTimeoutD">
              <div className="pair"><NumInput {...n('bizDefaultTimeoutSec')} min="1" /><span>/</span><NumInput {...n('bizTimeoutCapSec')} min="1" max="3600" /></div></Row>
            <Row title="setBizDays" desc="setBizDaysD"><div className="w160"><NumInput {...n('bizMaxGrantDays')} min="1" max="365" /></div></Row>
            <Row title="setBizConc" desc="setBizConcD">
              <div className="pair"><NumInput {...n('bizMaxConcurrentPerUser')} min="1" max="20" /><span>/</span><NumInput {...n('bizMaxConcurrentPerSource')} min="1" max="100" /></div></Row>
            <Row title="setBizDaily" desc="setBizDailyD"><div className="w160"><NumInput {...n('bizMaxDailyPerUser')} min="0" max="100000" data-testid="biz-daily" /></div></Row>
            <Row title="setBizExport" desc="setBizExportD"><VSwitch {...sw('bizExportEnabled')} data-testid="biz-export-switch" /></Row>
            <Row title="setBizApplyMode" desc="setBizApplyModeD" last={f.bizApplyMode !== 'external'}>
              <div className="seg" data-testid="biz-apply-mode">
                <div className={clsx('si', f.bizApplyMode === 'internal' && 'active')} data-testid="biz-apply-mode-internal" onClick={() => patch({ bizApplyMode: 'internal' })}>{t('setBizApplyInternal')}</div>
                <div className={clsx('si', f.bizApplyMode === 'external' && 'active')} data-testid="biz-apply-mode-external" onClick={() => patch({ bizApplyMode: 'external' })}>{t('setBizApplyExternal')}</div>
              </div>
            </Row>
            {/* 外部申请页地址只在 external 时有意义;internal 时收起来,值照存不动 */}
            {f.bizApplyMode === 'external' && (
              <Row title="setBizApply" desc="setBizApplyD" last>
                <div className="wurl"><input {...tx('bizApplyUrl')} className="lkin" placeholder="https://…" data-testid="biz-apply-url" /></div></Row>
            )}
          </section>

          {/* 元数据同步 */}
          <section style={showOn('meta')} className="card">
            <Head icon={DatabaseZap} title="setMeta" desc="setMetaSub" />
            <Row title="setMetaEnabled" desc="setMetaEnabledD"><VSwitch {...sw('metaEnabled')} /></Row>
            {f.metaEnabled && <Row title="setMetaInterval" desc="setMetaIntervalD"><div className="w160"><NumInput {...n('metaIntervalHrs')} min="1" max="720" /></div></Row>}
            {f.metaEnabled && <Row title="setMetaConcurrency" desc="setMetaConcurrencyD"><div className="w160"><NumInput {...n('metaConcurrency')} min="1" max="8" /></div></Row>}
            {/* 连通性巡检。和元数据同步放在一页,是因为它们回答的是同一个问题:
                这台网关会不会主动去连你的库。 */}
            <Row title="setConnCheck" desc="setConnCheckD"><VSwitch {...sw('connCheckEnabled')} /></Row>
            {f.connCheckEnabled && <Row title="setConnCheckInterval" desc="setConnCheckIntervalD"><div className="w160"><NumInput {...n('connCheckInterval')} min="1" max="1440" /></div></Row>}
            {f.connCheckEnabled && <Row title="setConnCheckConcurrency" desc="setConnCheckConcurrencyD"><div className="w160"><NumInput {...n('connCheckConcurrency')} min="1" max="16" /></div></Row>}
            {f.connCheckEnabled && <Row title="setConnCheckSkip" desc="setConnCheckSkipD" />}
            {/* 定期巡检(.scratch/db-inspect):同一个问题 —— 网关会不会主动去连你的库 */}
            <Row title="setInspect" desc="setInspectD"><VSwitch {...sw('inspectEnabled')} data-testid="inspect-enabled" /></Row>
            {f.inspectEnabled && <Row title="setInspectAt" desc="setInspectAtD"><div className="w160">
              <input type="time" {...tx('inspectDailyAt')} className="pathinput" data-testid="inspect-at" /></div></Row>}
            {f.inspectEnabled && <Row title="setInspectConcurrency" desc="setInspectConcurrencyD"><div className="w160"><NumInput {...n('inspectConcurrency')} min="1" max="8" /></div></Row>}
            {/* 慢查询与风险语句周报(#465):只读审计与巡检报告,不连库;放在巡检旁边是因为库侧慢语句来自巡检 */}
            <Row title="setWeekly" desc="setWeeklyD"><VSwitch {...sw('weeklyEnabled')} data-testid="weekly-enabled" /></Row>
            {f.weeklyEnabled && <Row title="setWeeklyDay" desc="setWeeklyDayD"><div className="w160"><NumInput {...n('weeklyWeekday')} min="1" max="7" data-testid="weekly-day" /></div></Row>}
            {f.weeklyEnabled && <Row title="setWeeklyAt" desc="setWeeklyAtD"><div className="w160">
              <input type="time" {...tx('weeklyAt')} className="pathinput" data-testid="weekly-at" /></div></Row>}
            <Row title="setWeeklySlow" desc="setWeeklySlowD"><div className="w160"><NumInput {...n('weeklySlowMs')} min="1" max="3600000" data-testid="weekly-slow" /></div></Row>
            <Row title="setWeeklyTopN" desc="setWeeklyTopND"><div className="w160"><NumInput {...n('weeklyTopN')} min="1" max="200" /></div></Row>
            <Row title="setWeeklyRetention" desc="setWeeklyRetentionD"><div className="w160"><NumInput {...n('weeklyRetention')} min="1" max="520" /></div></Row>
            <Row title="setIncTTL" desc="setIncTTLD"><div className="w160"><NumInput {...n('incidentKillTtl')} min="1" max="30" data-testid="inc-ttl-set" /></div></Row>
            <Row title="setIncRecheck" desc="setIncRecheckD"><div className="w160"><NumInput {...n('incidentRecheck')} min="1" max="30" /></div></Row>

            {/* 这三句不是客套话,是这个功能真实的三处行为。少说任何一句,人都会等在
                一个不会发生的事情上,或者以为某台实例是空的。 */}
            <div className="srow last"><div className="grow"><div className="rt">{t('setMetaNote')}</div>
              <div className="rd">{t('setMetaNoteFirst')}</div>
              <div className="rd">{t('setMetaNoteSkip')}</div>
              <div className="rd">{t('setMetaNoteStale')}</div>
            </div><Link className="srlink" to="/admin/connections">{t('setMetaGo')}</Link></div>
          </section>

          {/* Approval */}
          <section style={showOn('approval')} className="card">
            <Head icon={GitPullRequestArrow} title="setAppr" desc="setApprSub" />
            <Row title="setApprTimeout" desc="setApprTimeoutD"><div className="w180"><VSelect value={labelOf(f.apprTimeout, t)} options={APPROVAL_TIMEOUT_KEYS.map((k) => labelOf(k, t))} onChange={(l) => patch({ apprTimeout: keyForLabel(l, APPROVAL_TIMEOUT_KEYS, t, APPROVAL_TIMEOUT_FALLBACK) })} /></div></Row>
            <Row title="setDefApprovers" desc="setDefApproversD"><div className="approvers">{approvers.map((a) => <span key={a.id} className="apv"><span className="ava">{a.initials}</span>{a.name}</span>)}{!approvers.length && <span className="apv-empty">{t('setApproversEmpty')}</span>}<a className="apv-manage" onClick={goPerms}>{t('setApproversManage')}</a></div></Row>
            <Row title="setSelfApprove" desc="setSelfApproveD" last><VSwitch {...sw('allowSelf')} /></Row>
          </section>
          <ChatChannelsPanel
            style={showOn('approval')} active={activeTab === 'approval'} saves={saves} f={f} patch={patch}
            secretsSet={secretsSet} onClearSecret={clearSecret}
          />

          {/* Security */}
          <section style={showOn('security')} className="card">
            <Head icon={Lock} title="setSec" desc="setSecSub" />
            <Row title="setTtl" desc="setTtlD"><div className="w160"><VSelect value={labelOf(f.ttl, t)} options={SESSION_TTL_KEYS.map((k) => labelOf(k, t))} onChange={(l) => patch({ ttl: keyForLabel(l, SESSION_TTL_KEYS, t, '8h') })} /></div></Row>
            <Row title="setIdle" desc="setIdleD"><VSwitch {...sw('idle')} /></Row>
            {f.idle && <Row title="setIdleMinutes" desc="setIdleMinutesDesc"><div className="w160"><NumInput {...n('idleMinutes')} min="1" max="1440" /></div></Row>}
            <Row title="setAdminIdle" desc="setAdminIdleD"><div className="w160"><NumInput {...n('adminIdleMinutes')} min="1" max="1440" data-testid="admin-idle-minutes" /></div></Row>
            <Row title="setMfa" desc="setMfaD"><VSwitch {...sw('mfa')} /></Row>
            <Row title="setMfaEnroll" desc="setMfaEnrollD">
              <div className="ipwrap">
                <span className={clsx('badge', mfaBound ? 'on' : 'off')}><KeyRound size={12} />{mfaBound ? t('mfaBound') : t('mfaUnbound')}</span>
                <VButton variant="secondary" height="34px" onClick={() => setMfaModalOpen(true)}>{mfaBound ? t('manage') : t('mfaBind')}</VButton>
              </div>
            </Row>
            <Row title="setIpAllow" desc="setIpAllowD">
              <div className="ipwrap">
                <span className={clsx('badge', f.ipAllowEnabled ? 'on' : 'off')}>{f.ipAllowEnabled ? t('enabledTag') : t('disabledTag')}</span>
                <span className="mono">{f.ipAllow}</span>
                <VButton variant="secondary" height="34px" onClick={() => setIpModalOpen(true)}>{t('manage')}</VButton>
              </div>
            </Row>
            <Row title="setAdminIpAllow" desc="setAdminIpAllowD">
              <div className="ipwrap">
                <span className={clsx('badge', adminIpEnabled ? 'on' : 'off')} data-testid="admin-ip-badge">{adminIpEnabled ? t('enabledTag') : t('disabledTag')}</span>
                <span className="mono">{adminIpList}</span>
                <VButton variant="secondary" height="34px" data-testid="admin-ip-manage" onClick={() => setAdminIpModalOpen(true)}>{t('manage')}</VButton>
              </div>
            </Row>
            {adminIpForcedOff && <div className="ssowarn" data-testid="admin-ip-forced-off">{t('setAdminIpForcedOff')}</div>}
            {/* 公司 SSO:只做认证,授权仍由角色 / 菜单 / 能力矩阵决定 */}
            <Row title="setSso" desc="setSsoD" last={!f.ssoEnabled}><VSwitch {...sw('ssoEnabled')} data-testid="sso-enabled" /></Row>
            {ssoForcedOff && <div className="ssowarn" data-testid="sso-forced-off">{t('setSsoForcedOff')}</div>}
            {f.ssoEnabled && (
              <div className="larkcfg">
                <div className="lkrow"><label className="lkl">{t('setSsoIssuer')}</label><input {...tx('ssoIssuer')} className="lkin" placeholder="https://idp.example.com/realms/corp" data-testid="sso-issuer" /></div>
                <div className="lkrow"><label className="lkl">Client ID</label><input {...tx('ssoClientId')} className="lkin" data-testid="sso-client-id" /></div>
                <div className="lkrow">
                  <label className="lkl">Client Secret</label>
                  <input {...tx('ssoClientSecret')} type="password" autoComplete="new-password" className="lkin" data-testid="sso-client-secret"
                    placeholder={secretsSet['sso.clientSecret'] ? t('secretConfiguredPh') : t('setSsoSecretPh')} />
                  {secretsSet['sso.clientSecret'] && <VButton height="36px" onClick={() => clearSecret('sso.clientSecret')}>{t('secretClear')}</VButton>}
                </div>
                <div className="lkrow">
                  <label className="lkl">{t('setSsoRedirect')}</label>
                  <input {...tx('ssoRedirectUrl')} className="lkin" placeholder={ssoCallbackSuggestion} data-testid="sso-redirect" />
                  {f.ssoRedirectUrl.trim() !== ssoCallbackSuggestion && (
                    <VButton height="36px" data-testid="sso-redirect-fill" onClick={() => setter('ssoRedirectUrl')(ssoCallbackSuggestion)}>{t('setSsoRedirectFill')}</VButton>
                  )}
                </div>
                <div className="lkrow"><label className="lkl">Scopes</label><input {...tx('ssoScopes')} className="lkin" placeholder="openid email profile" data-testid="sso-scopes" /></div>
                <div className="lkrow"><label className="lkl">{t('setSsoEmailClaim')}</label><input {...tx('ssoEmailClaim')} className="lkin" placeholder="email" data-testid="sso-email-claim" /></div>
                <div className="ssowarn">{t('setSsoRedirectHint')}</div>
                <div className="ssowarn">{t('setSsoBindHint')}</div>
              </div>
            )}
            {/* 权限复核与临时角色(#489) */}
            <Row title="setTempRoleMax" desc="setTempRoleMaxD"><div className="w160"><NumInput {...n('tempRoleMaxDays')} min="1" max="365" data-testid="set-temprole-max" /></div></Row>
            <Row title="setReviewStale" desc="setReviewStaleD"><div className="w160"><NumInput {...n('reviewStaleDays')} min="1" max="3650" data-testid="set-review-stale" /></div></Row>
            <Row title="setReviewTemp" desc="setReviewTempD"><div className="w160"><NumInput {...n('reviewTempDays')} min="1" max="90" data-testid="set-review-temp" /></div></Row>
            <Row title="setReviewGrant" desc="setReviewGrantD"><div className="w160"><NumInput {...n('reviewGrantDays')} min="1" max="365" data-testid="set-review-grant" /></div></Row>
          </section>

          {/* Notifications */}
          <section style={showOn('notify')} className="card">
            <Head icon={Bell} title="setNotify" desc="setNotifySub" />
            <Row title="setLark" desc="setLarkD" last={!f.lark}><VSwitch {...sw('lark')} /></Row>
            {f.lark && (
              <div className="larkcfg">
                <div className="lkrow"><label className="lkl">{t('larkWebhook')}</label><input {...tx('larkWebhook')} className="lkin" placeholder="https://open.feishu.cn/open-apis/bot/v2/hook/xxxx" /></div>
                <div className="lkrow"><label className="lkl">{t('larkSecret')}</label><input {...tx('larkSecret')} type="password" className="lkin" placeholder={secretsSet['notify.larkSecret'] ? t('secretConfiguredPh') : t('larkSecretPh')} />{secretsSet['notify.larkSecret'] && <VButton height="36px" onClick={() => clearSecret('notify.larkSecret')}>{t('secretClear')}</VButton>}</div>
                <div className="lkrow"><label className="lkl">{t('larkConsole')}</label><input {...tx('consoleURL')} className="lkin" placeholder="https://gw.corp.io" /></div>
                <div className="lkfoot">
                  <span className={clsx('lkmsg', larkTest.state)}>{larkTest.state === 'sending' ? t('larkSending') : larkTest.msg}</span>
                  <VButton variant="secondary" height="34px" disabled={!f.larkWebhook?.trim()} onClick={testLark}>{t('larkSendTest')}</VButton>
                </div>
              </div>
            )}
          </section>

          {/* AI 辅助(ADR 0025):模型接入 + 两个用途的开关 */}
          <section style={showOn('ai')} className="card" data-testid="ai-settings">
            <Head icon={Sparkles} title="setAi" desc="setAiSub" />
            <Row title="setAiEnabled" desc="setAiEnabledD" last={!f.aiEnabled}><VSwitch {...sw('aiEnabled')} data-testid="ai-enabled" /></Row>
            {f.aiEnabled && (
              <>
                <div className="larkcfg">
                  <div className="lkrow"><label className="lkl">{t('setAiProvider')}</label>
                    <div className="seg">
                      <div className={clsx('si', f.aiProvider === 'anthropic' && 'active')} onClick={() => patch({ aiProvider: 'anthropic' })} data-testid="ai-provider-anthropic">Claude (Anthropic)</div>
                      <div className={clsx('si', f.aiProvider === 'openai' && 'active')} onClick={() => patch({ aiProvider: 'openai' })} data-testid="ai-provider-openai">{t('setAiOpenAI')}</div>
                    </div>
                  </div>
                  <div className="lkrow"><label className="lkl">{t('setAiBaseUrl')}</label>
                    <input {...tx('aiBaseUrl')} className="lkin" data-testid="ai-base-url"
                      placeholder={f.aiProvider === 'openai' ? 'https://api.deepseek.com/v1' : t('setAiBaseUrlPhAnthropic')} /></div>
                  <div className="lkrow"><label className="lkl">{t('setAiModel')}</label>
                    <input {...tx('aiModel')} className="lkin" data-testid="ai-model" placeholder={f.aiProvider === 'openai' ? 'deepseek-chat' : 'claude-opus-5-5'} /></div>
                  <div className="lkrow"><label className="lkl">{t('setAiKey')}</label>
                    <input {...tx('aiApiKey')} type="password" autoComplete="new-password" className="lkin" data-testid="ai-api-key"
                      placeholder={secretsSet['ai.apiKey'] ? t('secretConfiguredPh') : t('setAiKeyPh')} />
                    {secretsSet['ai.apiKey'] && <VButton height="36px" onClick={() => clearSecret('ai.apiKey')}>{t('secretClear')}</VButton>}
                  </div>
                  <div className="lkrow"><label className="lkl">{t('setAiTimeout')}</label>
                    <NumInput {...n('aiTimeout')} className="lkin w120" min={3} max={120} data-testid="ai-timeout" /></div>
                  <div className="ssowarn">{t('setAiEgress')}</div>
                  <div className="lkfoot">
                    <span className={clsx('lkmsg', aiTest.state)} data-testid="ai-test-msg">{aiTest.state === 'sending' ? t('setAiTesting') : aiTest.msg}</span>
                    <VButton variant="secondary" height="34px" onClick={testAI} data-testid="ai-test">{t('setAiTest')}</VButton>
                  </div>
                </div>
                <Row title="setAiRisk" desc="setAiRiskD" last={!f.aiRiskJudge}><VSwitch {...sw('aiRiskJudge')} data-testid="ai-risk" /></Row>
                {f.aiRiskJudge && (
                  <div className="larkcfg">
                    <div className="lkrow"><label className="lkl">{t('setAiRiskTiers')}</label>
                      <input {...tx('aiRiskTiers')} className="lkin" placeholder="prod" data-testid="ai-risk-tiers" /></div>
                  </div>
                )}
                <Row title="setAiReview" desc="setAiReviewD"><VSwitch {...sw('aiReviewAssist')} data-testid="ai-review" /></Row>
                <Row title="setAiInspect" desc="setAiInspectD" last><VSwitch {...sw('aiInspectAssist')} data-testid="ai-inspect" /></Row>
              </>
            )}
          </section>

          {/* Webhook (audit event forwarding) */}
          <WebhookPanel style={showOn('webhook')} />

          {/* 敏感字段:规则在这里维护,脱敏在服务端做 */}
          <SensitiveColumnsPanel style={showOn('sensitive')} />

          {/* 项目的增删改:管理接口,只在管理后台做;用户后台的项目页只读 */}
          <ProjectsPanel style={showOn('projects')} />
          {activeTab === 'brand' && <BrandPanel />}

          {/* 开放接口凭据 */}
          <ApiClientsPanel style={showOn('openapi')} />

          {/* Appearance */}
          <section style={showOn('appearance')} className="card">
            <Head icon={Palette} title="setAppearance" desc="setAppearanceSub" />
            <Row title="setLangRow"><div className="seg"><div className={clsx('si', lang === 'zh' && 'active')} onClick={() => setLang('zh')}>中文</div><div className={clsx('si', lang === 'en' && 'active')} onClick={() => setLang('en')}>English</div></div></Row>
            <Row title="setThemeRow" last><div className="seg"><div className={clsx('si', theme === 'dark' && 'active')} onClick={() => setTheme('dark')}>{t('themeDark')}</div><div className={clsx('si', theme === 'light' && 'active')} onClick={() => setTheme('light')}>{t('themeLight')}</div><div className={clsx('si', theme === 'system' && 'active')} onClick={() => setTheme('system')}>{t('themeSystem')}</div></div></Row>
          </section>

          {/* 吸底保存栏:网关、审批、安全、通知、数据查询等页的改动一起保存 */}
          {showSave && (
            <div className="savebar">
              <div className="grow sbhint">{t('setSaveHint')}</div>
              {saved && <span className="savedtag">{t('saved')}</span>}
              <VButton variant="primary" disabled={loadState !== 'ok'} onClick={save}>{t('saveSettings')}</VButton>
            </div>
          )}
        </div>
      </div>

      <MfaModal open={mfaModalOpen} enabled={mfaBound} onClose={() => setMfaModalOpen(false)} onChanged={onMfaChanged} />
      <IpAllowlistModal open={ipModalOpen} enabled={f.ipAllowEnabled} list={f.ipAllow} onClose={() => setIpModalOpen(false)} onSave={onIpSave} />
      <IpAllowlistModal open={adminIpModalOpen} enabled={adminIpEnabled} list={adminIpList} titleKey="adminIpModalTitle" subKey="adminIpModalSub"
        onClose={() => setAdminIpModalOpen(false)} onSave={onAdminIpSave} />
    </div>
  )
}

function TabGroup({ label, tabs, active, onPick }: { label: string; tabs: Tab[]; active: string; onPick: (id: string) => void }) {
  const { t } = useI18n()
  return (
    <>
      <div className="tgroup">{t(label)}</div>
      {tabs.map(({ id, icon: Icon, label: text }) => (
        <button key={id} className={clsx('tab', active === id && 'active')} onClick={() => onPick(id)}>
          <Icon size={15} /><span>{t(text)}</span>
        </button>
      ))}
    </>
  )
}
