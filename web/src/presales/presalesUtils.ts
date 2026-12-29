import {
  type TedaWebClient,
  WebAPIError,
  isAuthExpiredError,
  normalizeProblemCode,
} from '../api/client';
import type {
  CapabilitiesOut,
  PresalesPreflightOut,
  PresalesPreflightReportOut,
  PresalesPublishArgs,
  PresalesRevokeArgs,
  PresalesRootKind,
  PresalesSelectArgs,
  PresalesStatusOut,
  PresalesStoreVersionOut,
} from '../api/types';

export const FUNC_PRESALES_STATUS = 'ui.presales.status';
export const FUNC_PRESALES_CURRENT = 'ui.presales.current';
export const FUNC_PRESALES_PREFLIGHT = 'ui.presales.preflight';
export const FUNC_PRESALES_PUBLISH = 'ui.presales.publish';
export const FUNC_PRESALES_SELECT = 'ui.presales.select';
export const FUNC_PRESALES_REVOKE = 'ui.presales.revoke';

const STORE_ID_SEGMENT_PATTERN = /^[A-Za-z0-9._-]+$/;
const STORE_ID_START_PATTERN = /^[A-Za-z0-9]/;
const WINDOWS_DRIVE_PATTERN = /^[A-Za-z]:/;

export interface PresalesFuncsAvailability {
  status: boolean;
  current: boolean;
  preflight: boolean;
  publish: boolean;
  select: boolean;
  revoke: boolean;
}

export interface PresalesAvailability {
  /** capabilities 尚未返回时为 false；独立页未传 capabilities 时按直接探测处理 */
  capabilityKnown: boolean;
  standalone: boolean;
  protocolSupported: boolean;
  funcs: PresalesFuncsAvailability;
  unavailableReason: string;
}

export function inspectPresalesAvailability(
  capabilities: CapabilitiesOut | null | undefined,
): PresalesAvailability {
  if (capabilities === undefined) {
    return {
      capabilityKnown: true,
      standalone: true,
      protocolSupported: true,
      funcs: {
        status: true,
        current: true,
        preflight: true,
        publish: true,
        select: true,
        revoke: true,
      },
      unavailableReason: '',
    };
  }
  if (capabilities === null) {
    return {
      capabilityKnown: false,
      standalone: false,
      protocolSupported: false,
      funcs: {
        status: false,
        current: false,
        preflight: false,
        publish: false,
        select: false,
        revoke: false,
      },
      unavailableReason: '正在核实工作区能力，尚未确认单店客服资料接口可用性。',
    };
  }

  const fnSet = new Set(capabilities.functions ?? []);
  const funcs: PresalesFuncsAvailability = {
    status: fnSet.has(FUNC_PRESALES_STATUS),
    current: fnSet.has(FUNC_PRESALES_CURRENT),
    preflight: fnSet.has(FUNC_PRESALES_PREFLIGHT),
    publish: fnSet.has(FUNC_PRESALES_PUBLISH),
    select: fnSet.has(FUNC_PRESALES_SELECT),
    revoke: fnSet.has(FUNC_PRESALES_REVOKE),
  };
  const protocolSupported = funcs.status;

  let unavailableReason = '';
  if (!protocolSupported) {
    const matched = (capabilities.unavailable ?? []).find(
      (u) => u.func_name === FUNC_PRESALES_STATUS || u.func_name.startsWith('ui.presales.'),
    );
    unavailableReason =
      matched?.reason ||
      capabilities.presales?.reason ||
      '当前后台未开放单店客服资料管理接口（需视图修订 2 及受限网页白名单授权）。';
  }

  return {
    capabilityKnown: true,
    standalone: false,
    protocolSupported,
    funcs,
    unavailableReason,
  };
}

export type PresalesDisplayKind =
  | 'available'
  | 'demo'
  | 'not_imported'
  | 'revoked'
  | 'expired'
  | 'corrupted'
  | 'unavailable'
  | 'unknown'
  | 'not_opened';

export type PresalesBadgeTone = 'accent' | 'warn' | 'danger' | 'muted';

export interface PresalesDisplayState {
  kind: PresalesDisplayKind;
  badgeLabel: string;
  badgeTone: PresalesBadgeTone;
  headline: string;
  detail: string;
  noDemoFallbackNote?: string;
}

/**
 * 明确区分未导入、合成演示、正式可用、已失效（撤权/过期）、损坏、不可用、未核实与未开放。
 * 绝不在不可用/失效/损坏/未核实状态下伪装成可用或回退演示。
 */
export function classifyPresalesStatus(options: {
  availability: PresalesAvailability;
  status: PresalesStatusOut | null;
  loading: boolean;
  loadError: string;
  capabilities?: CapabilitiesOut | null;
}): PresalesDisplayState {
  const { availability, status, loading, loadError, capabilities } = options;

  if (availability.capabilityKnown && !availability.protocolSupported) {
    return {
      kind: 'not_opened',
      badgeLabel: '未开放',
      badgeTone: 'muted',
      headline: '当前后台未开放单店客服资料接口',
      detail: availability.unavailableReason,
    };
  }

  if (!status) {
    if (loadError) {
      return {
        kind: 'unknown',
        badgeLabel: '状态未知',
        badgeTone: 'warn',
        headline: '未能核实当前单店资料状态',
        detail: `${loadError}（未假定可用，也不会回退到演示资料，请重试刷新核对。）`,
      };
    }
    const capPresales = capabilities?.presales;
    if (!availability.capabilityKnown || loading) {
      return {
        kind: 'unknown',
        badgeLabel: loading ? '核验中' : '未核实',
        badgeTone: 'muted',
        headline: '正在实时核验工作区客服门店资料',
        detail: capPresales?.reason || '首次加载完成前不展示猜测状态。',
      };
    }
    return {
      kind: 'unknown',
      badgeLabel: '未核实',
      badgeTone: 'muted',
      headline: '尚未拉取实时门店资料状态',
      detail: '请点击“重检资料状态”向后台实时核验当前店铺、版本与授权。',
    };
  }

  const problemCode = (status.problem_code || '').toLowerCase();

  if (problemCode === 'corrupted') {
    return {
      kind: 'corrupted',
      badgeLabel: '资料损坏',
      badgeTone: 'danger',
      headline: '正式单店资料或状态文件已损坏',
      detail:
        status.problem_reason ||
        '已发布单店资料文件缺失、摘要校验失败或状态关系损坏，已阻止读取。',
      noDemoFallbackNote: '已阻止读取，绝不静默回退到合成演示资料；请修复目录后重新预检并发布新版本。',
    };
  }

  if (problemCode === 'revoked' || !status.suite_authorized) {
    return {
      kind: 'revoked',
      badgeLabel: '已失效（撤权）',
      badgeTone: 'danger',
      headline: !status.suite_authorized
        ? '客服套件未获授权或已停用'
        : '已选正式单店资料已被撤权或停用',
      detail:
        status.problem_reason ||
        '该店铺单店资料已被撤权、停用或客服套件未获授权，已停止读取。',
      noDemoFallbackNote: '已停止读取，绝不回退到合成演示或其他店铺；需重新预检发布或由用户显式切换其他有效店铺。',
    };
  }

  if (problemCode === 'expired' || (status.mode === 'formal' && status.current?.expired)) {
    return {
      kind: 'expired',
      badgeLabel: '已失效（过期）',
      badgeTone: 'danger',
      headline: '已选正式单店资料已超过有效期',
      detail:
        status.problem_reason ||
        '当前绑定的正式门店资料已过期，已停止用于推荐与起草。',
      noDemoFallbackNote: '已停止使用，绝不回退到合成演示资料；请更新源目录后重新预检并发布新版本。',
    };
  }

  if (
    status.mode === 'formal' &&
    status.available &&
    status.formal_imported &&
    !status.synthetic &&
    status.current &&
    !status.current.expired
  ) {
    const brandsText = status.current.brands?.length
      ? status.current.brands.join('、')
      : '未标注品牌';
    return {
      kind: 'available',
      badgeLabel: '正式可用',
      badgeTone: 'accent',
      headline: `店铺 ${status.current.store} · 团队 ${status.current.team} · v${status.current.revision}`,
      detail: `授权品牌：${brandsText} · 币种 ${status.current.currency || '-'} · 有效期至 ${formatDateTime(status.current.expires_at)}`,
    };
  }

  if (status.mode === 'demo' && status.available && status.synthetic && !status.formal_imported) {
    return {
      kind: 'demo',
      badgeLabel: '合成演示',
      badgeTone: 'warn',
      headline: '当前为用户显式选择的合成演示模式',
      detail:
        '仅用于人工审核演练，不代表真实门店商品、价格或库存，严禁作为真实对客事实使用。',
    };
  }

  if (status.mode === 'none' || problemCode === 'not_configured') {
    return {
      kind: 'not_imported',
      badgeLabel: '未导入',
      badgeTone: 'muted',
      headline: '尚未导入正式单店资料',
      detail:
        status.problem_reason ||
        '当前工作空间尚未发布正式单店资料，也未显式开启演示模式；演示模式默认关闭。',
    };
  }

  return {
    kind: 'unavailable',
    badgeLabel: '不可用',
    badgeTone: 'danger',
    headline: '单店资料当前不可用',
    detail:
      status.problem_reason ||
      '无法核验当前绑定的单店资料，已拒绝读取且不回退到演示资料。',
    noDemoFallbackNote: '不可用状态绝不回退到合成演示资料，请刷新状态或重新预检导入。',
  };
}

export function rootKindLabel(kind: PresalesRootKind): string {
  switch (kind) {
    case 'configured':
      return '显式授权资料根';
    case 'project':
      return '受管工程目录';
    case 'project_read':
      return '工程只读参考目录';
    case 'workspace':
      return '受信工作空间';
    case 'read_root':
      return '额外只读目录';
    default:
      return kind || '受信目录';
  }
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '-';
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(2)} MB`;
}

export function formatDateTime(iso?: string): string {
  if (!iso) return '-';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString('zh-CN', {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
  });
}

export function shortDigest(digest?: string): string {
  if (!digest) return '-';
  const trimmed = digest.trim();
  if (trimmed.length <= 18) return trimmed;
  return `${trimmed.slice(0, 12)}…${trimmed.slice(-6)}`;
}

export function validateStoreId(raw: string): string | null {
  const v = raw.trim();
  if (!v) return '请填写门店编号，如 A 或 P~A。';
  if (v.length > 64) {
    return '请填写门店编号，如 A 或 P~A。总长不能超过 64 个字符。';
  }
  const segments = v.split('~');
  const valid =
    STORE_ID_START_PATTERN.test(v) &&
    segments.length <= 2 &&
    segments.every(
      (seg) =>
        seg !== '' &&
        seg !== '.' &&
        !seg.includes('..') &&
        STORE_ID_SEGMENT_PATTERN.test(seg),
    );
  if (!valid) {
    return '请填写门店编号，如 A 或 P~A。用英文字母或数字开头。每段可含 . _ -，不能只写一个点或连写两个点。';
  }
  return null;
}

export function validateTeamToken(raw: string): string | null {
  const v = raw.trim();
  if (!v) return '请填写团队标识（如 T1）。';
  if (v.length > 128 || v.includes('..') || /[/\\\s]/.test(v)) {
    return '团队标识不能包含空格、路径分隔符或 ..，长度不超过 128。';
  }
  for (let i = 0; i < v.length; i += 1) {
    const code = v.charCodeAt(i);
    if (code < 32 || code === 127) {
      return '团队标识包含非法控制字符。';
    }
  }
  return null;
}

export function validateRelativeSubDir(raw: string): string | null {
  const v = raw.trim();
  if (!v) return '请选择受控根目录下的候选目录或相对子目录。';
  if (v.length > 256) return '子目录路径超出允许长度（256 字节）。';
  for (let i = 0; i < v.length; i += 1) {
    const code = v.charCodeAt(i);
    if (code < 32 || code === 127) {
      return '子目录路径包含非法控制字符。';
    }
  }
  if (v.startsWith('/') || v.startsWith('\\') || v.startsWith('~') || WINDOWS_DRIVE_PATTERN.test(v)) {
    return '禁止使用绝对路径或主目录路径，只能选择受控根目录内的相对子目录。';
  }
  if (v.includes('\\')) {
    return '子目录路径只允许使用正斜杠相对路径。';
  }
  if (v === '.') return null;
  const segs = v.split('/');
  for (const seg of segs) {
    if (seg === '') return '子目录路径不能包含空路径段或尾随斜杠。';
    if (seg === '..' || seg.includes('..')) {
      return '禁止使用上级目录跳转（..）越界访问受控目录之外的路径。';
    }
  }
  return null;
}

export function normalizeRelativeSubDir(raw: string): string {
  const v = raw.trim();
  if (v === '.') return '.';
  const cleaned = v
    .split('/')
    .filter((seg) => seg !== '' && seg !== '.');
  return cleaned.length === 0 ? '.' : cleaned.join('/');
}

export interface PreflightFormState {
  rootRef: string;
  subDir: string;
}

export const EMPTY_PREFLIGHT_FORM: PreflightFormState = { rootRef: '', subDir: '' };

export interface PreflightImpactItem {
  tone: 'info' | 'warn' | 'danger';
  text: string;
}

/**
 * 在准入发布前向用户清晰说明版本变化、异常规模与受影响的客服推荐建议。
 */
export function buildPreflightRecommendationImpacts(
  report: PresalesPreflightReportOut,
  status: PresalesStatusOut | null,
): PreflightImpactItem[] {
  const items: PreflightImpactItem[] = [];

  if (report.expired) {
    items.push({
      tone: 'danger',
      text: `该资料已于 ${formatDateTime(report.expires_at)} 过期；系统拒绝发布过期资料，也不会回退到演示资料。`,
    });
  }
  if (report.conflict) {
    items.push({
      tone: 'danger',
      text: `店铺 ${report.store}（团队 ${report.team}）的版本 v${report.revision} 已存在且内容摘要不同；禁止覆盖旧版本，请递增版本号后重新预检。`,
    });
  } else if (report.already_exists) {
    items.push({
      tone: 'info',
      text: `店铺 ${report.store}（团队 ${report.team}）v${report.revision} 已存在相同内容摘要，确认发布将按相同修订重新启用并绑定该版本。`,
    });
  }

  // 描述切换生效资料后的推荐范围变化
  if (status?.mode === 'formal' && status.current) {
    const prev = status.current;
    if (prev.store === report.store && prev.team === report.team) {
      if (report.revision === prev.revision) {
        // 同店铺同团队同版本号：不是“升级”，而是按原版本重新核验并保持生效
        items.push({
          tone: 'info',
          text: `发布后将按相同版本 v${report.revision} 重新核验并保持店铺 ${prev.store}/${prev.team} 为当前生效资料（版本号不变）；若源目录内容有更新，请先递增目录版本号再预检。`,
        });
      } else if (report.revision < prev.revision) {
        items.push({
          tone: 'warn',
          text: `预检版本 v${report.revision} 低于当前生效版本 v${prev.revision}，发布会被拒绝以免回退资料；请更新源目录后按更高版本号重新预检。`,
        });
      } else {
        items.push({
          tone: 'info',
          text: `发布后将把当前生效资料由店铺 ${prev.store}/${prev.team} v${prev.revision} 升级为 v${report.revision}，后续客服起草与复核将严格按新版本修订取证。`,
        });
      }
    } else {
      items.push({
        tone: 'warn',
        text: `发布后工作区活动资料将由当前「${prev.store}/${prev.team} v${prev.revision}」切换为「${report.store}/${report.team} v${report.revision}」；原店铺已发布版本仍会保留，可后续按修订切回。`,
      });
    }
  } else if (status?.mode === 'demo') {
    items.push({
      tone: 'info',
      text: `发布后将退出合成演示演练，切换为店铺 ${report.store}/${report.team} v${report.revision} 正式单店资料。`,
    });
  } else {
    items.push({
      tone: 'info',
      text: `发布后将启用店铺 ${report.store}/${report.team} v${report.revision} 作为当前工作区正式客服资料（当前共 ${report.product_count} 条商品、${report.guide_count} 份品牌/搭配指南）。`,
    });
  }

  if (report.unknown_price > 0) {
    items.push({
      tone: 'warn',
      text: `有 ${report.unknown_price} 件商品缺少价格信息：按顾客预算推荐时会被排除并记为事实缺口，绝不猜测报价。`,
    });
  }
  if (report.unknown_stock > 0 || report.out_of_stock > 0) {
    items.push({
      tone: 'warn',
      text: `有 ${report.unknown_stock} 件库存未知、${report.out_of_stock} 件无货商品：推荐草稿会自动排除不可售商品，不凑数推荐。`,
    });
  }
  if (report.off_sale > 0) {
    items.push({
      tone: 'info',
      text: `有 ${report.off_sale} 件已下架商品：不会进入对客推荐候选。`,
    });
  }
  if (report.missing_guides?.length) {
    items.push({
      tone: 'warn',
      text: `缺少 ${report.missing_guides.length} 份关联指南（${report.missing_guides.join('、')}）：对应商品在推荐复核时可能因缺依据被过滤。`,
    });
  }
  if (report.duplicate_skus?.length) {
    items.push({
      tone: 'warn',
      text: `存在 ${report.duplicate_skus.length} 个重复 SKU（${report.duplicate_skus.join('、')}）：若同款字段冲突，取证阶段会标记冲突并跳过该款。`,
    });
  }
  if (report.mixed_currency?.length) {
    items.push({
      tone: 'warn',
      text: `目录包含多币种（${report.mixed_currency.join('、')}）：推荐时仅匹配与顾客预算币种一致的商品。`,
    });
  }
  for (const w of report.warnings ?? []) {
    if (w.trim()) {
      items.push({ tone: 'warn', text: `预检提醒：${w.trim()}` });
    }
  }

  items.push({
    tone: 'info',
    text: '安全边界：仅生成待人工审核的推荐草稿并保留版本依据，系统不会自动发送消息、建单或收款。',
  });

  return items;
}

export interface FrozenPreflightState {
  out: PresalesPreflightOut;
  backendInstanceId: string;
  workspaceId: string;
  subject: string;
  signature: string;
}

export function buildPublishSignature(params: {
  backendInstanceId: string;
  workspaceId: string;
  subject: string;
  rootRef: string;
  subDir: string;
  store: string;
  team: string;
  brands: string[];
  revision: number;
  sourceDigest: string;
  preflightDigest: string;
}): string {
  return JSON.stringify([
    'publish',
    params.backendInstanceId,
    params.workspaceId,
    params.subject,
    params.rootRef,
    params.subDir,
    params.store,
    params.team,
    [...params.brands].sort(),
    params.revision,
    params.sourceDigest,
    params.preflightDigest,
  ]);
}

export interface PublishabilityResult {
  canPublish: boolean;
  dirty: boolean;
  stale: boolean;
  blockedReason: string;
  advisoryWarning?: string;
}

export function evaluatePreflightPublishability(options: {
  frozen: FrozenPreflightState | null;
  form: PreflightFormState;
  status: PresalesStatusOut | null;
  sessionInstanceId: string;
  hasPendingUncertainPublish: boolean;
  lastPublishedSignature: string | null;
}): PublishabilityResult {
  const {
    frozen,
    form,
    status,
    sessionInstanceId,
    hasPendingUncertainPublish,
    lastPublishedSignature,
  } = options;

  if (!frozen) {
    return {
      canPublish: false,
      dirty: false,
      stale: false,
      blockedReason: '请先选择受控目录并执行只读预检，查看版本、规模、异常与推荐影响后再确认发布。',
    };
  }

  const report = frozen.out.preflight;

  if (frozen.backendInstanceId !== sessionInstanceId) {
    return {
      canPublish: false,
      dirty: false,
      stale: true,
      blockedReason: '后台实例已变更，原预检结果已失效，请重新加载页面并预检。',
    };
  }
  if (status && frozen.workspaceId && status.workspace.workspace_id !== frozen.workspaceId) {
    return {
      canPublish: false,
      dirty: false,
      stale: true,
      blockedReason: '工作区身份已变更，原预检结果已失效，请重新预检。',
    };
  }
  if (status && frozen.subject && status.subject !== frozen.subject) {
    return {
      canPublish: false,
      dirty: false,
      stale: true,
      blockedReason: '操作主体已变更，原预检结果已失效，请重新预检。',
    };
  }

  const currentSubDir = form.subDir.trim() ? normalizeRelativeSubDir(form.subDir) : '';
  const dirty = form.rootRef !== frozen.out.root_ref || currentSubDir !== frozen.out.sub_dir;
  if (dirty) {
    return {
      canPublish: false,
      dirty: true,
      stale: false,
      blockedReason: '资料目录已修改，原预检报告已作废；请重新执行只读预检后再确认发布。',
    };
  }

  if (status && !status.writable) {
    return {
      canPublish: false,
      dirty: false,
      stale: false,
      blockedReason: '当前工作空间为只读模式，不允许发布单店资料。',
    };
  }
  if (report.expired) {
    return {
      canPublish: false,
      dirty: false,
      stale: false,
      blockedReason: '该单店资料已超过有效期（拒绝发布过期资料），请更新采集目录后重新预检。',
    };
  }
  if (report.conflict) {
    return {
      canPublish: false,
      dirty: false,
      stale: false,
      blockedReason: `版本 v${report.revision} 与已存在版本摘要冲突，禁止覆盖；请递增版本号后重新预检。`,
    };
  }
  if (hasPendingUncertainPublish) {
    return {
      canPublish: false,
      dirty: false,
      stale: false,
      blockedReason: '存在待核查的发布命令回执，为防止重复发布，请先使用原命令复核或只读核对状态。',
    };
  }
  if (lastPublishedSignature && lastPublishedSignature === frozen.signature) {
    return {
      canPublish: false,
      dirty: false,
      stale: false,
      blockedReason: '本次预检对应的版本已完成发布（防止重复发布）；如需发布新版本，请先重新预检。',
    };
  }

  // 检查跨终端并发发布：若另一端已对同 (store, team) 发布了同版本但摘要不同，直接判定过期冲突；若已发布更高版本，提示重新预检
  let advisoryWarning: string | undefined;
  if (status?.published_stores?.length) {
    const liveMatch = status.published_stores.find(
      (v) => v.store === report.store && v.team === report.team,
    );
    if (liveMatch) {
      if (liveMatch.revision === report.revision && liveMatch.source_digest !== report.source_digest) {
        return {
          canPublish: false,
          dirty: false,
          stale: true,
          blockedReason: `检测到另一端已发布店铺 ${liveMatch.store}/${liveMatch.team} 的同版本号 v${liveMatch.revision}（摘要不同），当前预检已失效，请递增版本号后重新预检。`,
        };
      }
      if (liveMatch.revision > report.revision) {
        return {
          canPublish: false,
          dirty: false,
          stale: true,
          blockedReason: `检测到另一端已将店铺 ${liveMatch.store}/${liveMatch.team} 更新至更高版本 v${liveMatch.revision}，当前预检（v${report.revision}）已过期，请重新预检。`,
        };
      }
      if (liveMatch.revision === report.revision && liveMatch.source_digest === report.source_digest) {
        advisoryWarning = `当前已存在同版本 v${liveMatch.revision}（相同内容摘要）；确认发布将确保该版本为当前活动资料。`;
      }
    }
  }

  return {
    canPublish: true,
    dirty: false,
    stale: false,
    blockedReason: '',
    advisoryWarning,
  };
}

export interface BoundStoreTarget {
  store: string;
  team: string;
  revision: number;
  sourceDigest: string;
  brands: string[];
  expiresAt: string;
  currency: string;
  backendInstanceId: string;
  workspaceId: string;
  subject: string;
}

export interface BindingCheckResult {
  valid: boolean;
  reason?: string;
}

/**
 * 核验切换正式店铺或撤销授权的冻结修订绑定是否仍与最新状态一致；
 * 拒绝过期版本（用于 select）与跨终端换版/撤权后的旧修订。
 */
export function validateStoreVersionBinding(
  target: BoundStoreTarget | null,
  status: PresalesStatusOut | null,
  sessionInstanceId: string,
  purpose: 'select' | 'revoke',
): BindingCheckResult {
  if (!target) {
    return { valid: false, reason: '未选择目标店铺版本。' };
  }
  if (target.backendInstanceId !== sessionInstanceId) {
    return { valid: false, reason: '后台实例已变更，当前确认已失效。' };
  }
  if (!status) {
    return { valid: false, reason: '尚未获取最新单店资料状态。' };
  }
  if (!status.writable) {
    return { valid: false, reason: '当前工作空间为只读模式，不能执行资料变更。' };
  }
  if (status.workspace.workspace_id !== target.workspaceId) {
    return { valid: false, reason: '工作区身份已变更，当前确认已失效，请重新选择。' };
  }
  if (status.subject !== target.subject) {
    return { valid: false, reason: '操作主体已变更，当前确认已失效。' };
  }

  // 在实时 published_stores 或 current 中查找该 (store, team)
  const candidates: PresalesStoreVersionOut[] = [];
  if (status.published_stores?.length) {
    candidates.push(...status.published_stores);
  }
  if (
    status.current &&
    !candidates.some(
      (c) => c.store === status.current!.store && c.team === status.current!.team,
    )
  ) {
    candidates.push(status.current);
  }
  const live = candidates.find((c) => c.store === target.store && c.team === target.team);
  if (!live) {
    return {
      valid: false,
      reason: `店铺 ${target.store}（团队 ${target.team}）已不在有效已发布列表中（可能已被另一端撤销），原确认已失效，请刷新核对。`,
    };
  }
  if (live.revision !== target.revision || live.source_digest !== target.sourceDigest) {
    return {
      valid: false,
      reason: `店铺 ${target.store}（团队 ${target.team}）生效版本已由 v${target.revision} 变更为 v${live.revision}（或摘要已变化），请关闭并按最新修订重新确认。`,
    };
  }
  if (purpose === 'select' && (live.expired || !live.active)) {
    return {
      valid: false,
      reason: `店铺 ${target.store}（团队 ${target.team}）v${live.revision} 已过期或停用，拒绝选用；请更新源目录后重新预检发布。`,
    };
  }
  return { valid: true };
}

export function isPresalesBackendChangedError(err: unknown): boolean {
  if (!(err instanceof WebAPIError)) return false;
  const norm = normalizeProblemCode(err.code);
  return norm === 'backendchanged' || norm === 'instancemismatch';
}

/**
 * 判断写操作失败是否属于“回执未知/可能已在服务端生效”的情形（502/503/504、网络断开、retryable 错误等）。
 * 确定性的 4xx 校验/冲突/拒绝不视为回执丢失。
 */
export function isPresalesUncertainError(err: unknown): boolean {
  if (!err) return false;
  if (isAuthExpiredError(err)) return false;
  if (err instanceof WebAPIError) {
    if (err.retryable) return true;
    if (err.status >= 500 || err.status === 408 || err.status === 0) return true;
    const norm = normalizeProblemCode(err.code);
    return (
      norm === 'deadlineexceeded' ||
      norm === 'unavailable' ||
      norm === 'internal' ||
      norm === 'timeout'
    );
  }
  if (err instanceof DOMException && err.name === 'AbortError') {
    return false;
  }
  // 网络中断 / TypeError: Failed to fetch
  return err instanceof Error;
}

// 后端内部接入占位/实现细节（工单号、Go 包名、函数名），绝不能原样展示给用户。
// 动态店铺/团队绑定现已接入，旧版“T62 待接入项：…suiterun…OpenAuthorizedPresalesDeps”整条失效。
const INTERNAL_NOTICE_PATTERN =
  /待接入项?|OpenAuthorizedPresalesDeps|\bsuiterun\b|\binternal\/[\w./-]+|\bT\d{2,3}\b/g;

/**
 * 将后端附带的技术性说明整理为面向用户的中文提示：
 * 整条仅是内部占位/实现细节时返回 null（调用方直接不展示），否则剔除内部标识后保留有效说明。
 */
export function toPresalesUserNotice(raw: string | undefined | null): string | null {
  if (!raw) return null;
  const text = String(raw).trim();
  if (!text) return null;
  if (/待接入/.test(text) || /OpenAuthorizedPresalesDeps|\bsuiterun\b/i.test(text)) {
    return null;
  }
  const cleaned = text
    .replace(INTERNAL_NOTICE_PATTERN, '')
    .replace(/^[\s,，;；:：]+|[\s,，;；]+$/g, '')
    .replace(/\s{2,}/g, ' ')
    .trim();
  return cleaned || null;
}

export function formatPresalesError(err: unknown, fallback = '单店客服资料操作失败。'): string {
  let raw = fallback;
  if (err instanceof WebAPIError) {
    raw = err.message || fallback;
  } else if (err instanceof Error && err.message.trim()) {
    raw = err.message;
  }
  return toPresalesUserNotice(raw) ?? fallback;
}

export type PendingUncertainPresalesAction =
  | {
      action: 'publish';
      actionLabel: '发布正式单店资料';
      payload: PresalesPublishArgs;
    }
  | {
      action: 'select';
      actionLabel: '切换单店资料来源';
      payload: PresalesSelectArgs;
    }
  | {
      action: 'revoke';
      actionLabel: '撤销单店资料授权';
      payload: PresalesRevokeArgs;
    };

export type PendingUncertainPresalesCommand = PendingUncertainPresalesAction & {
  commandId: string;
  backendInstanceId: string;
  workspaceId: string;
  subject: string;
  summary: string;
  errorMessage: string;
  verifiedSummary?: string;
  createdAt: string;
};

/**
 * 按 client + instanceId 暂存“待核查原命令”与“未提交预检表单草稿”，
 * 仅驻留内存，绝不写入 localStorage/sessionStorage/URL，且在会话失效或换实例时自动清空。
 */
interface PresalesClientMemoryState {
  uncertainByInstance: Map<string, PendingUncertainPresalesCommand>;
  draftByInstance: Map<string, PreflightFormState>;
  lastPublishedSigByInstance: Map<string, string>;
}

const clientMemoryStore = new WeakMap<TedaWebClient, PresalesClientMemoryState>();

function ensureMemory(client: TedaWebClient): PresalesClientMemoryState {
  let state = clientMemoryStore.get(client);
  if (!state) {
    state = {
      uncertainByInstance: new Map(),
      draftByInstance: new Map(),
      lastPublishedSigByInstance: new Map(),
    };
    clientMemoryStore.set(client, state);
  }
  return state;
}

export function getStoredUncertainPresalesCommand(
  client: TedaWebClient,
  instanceId: string,
): PendingUncertainPresalesCommand | null {
  return clientMemoryStore.get(client)?.uncertainByInstance.get(instanceId) ?? null;
}

export function saveStoredUncertainPresalesCommand(
  client: TedaWebClient,
  record: PendingUncertainPresalesCommand,
): void {
  ensureMemory(client).uncertainByInstance.set(record.backendInstanceId, record);
}

export function clearStoredUncertainPresalesCommand(
  client: TedaWebClient,
  instanceId: string,
): void {
  clientMemoryStore.get(client)?.uncertainByInstance.delete(instanceId);
}

export function getStoredPresalesFormDraft(
  client: TedaWebClient,
  instanceId: string,
): PreflightFormState | null {
  return clientMemoryStore.get(client)?.draftByInstance.get(instanceId) ?? null;
}

export function saveStoredPresalesFormDraft(
  client: TedaWebClient,
  instanceId: string,
  draft: PreflightFormState,
): void {
  ensureMemory(client).draftByInstance.set(instanceId, draft);
}

export function getStoredLastPublishedSignature(
  client: TedaWebClient,
  instanceId: string,
): string | null {
  return clientMemoryStore.get(client)?.lastPublishedSigByInstance.get(instanceId) ?? null;
}

export function saveStoredLastPublishedSignature(
  client: TedaWebClient,
  instanceId: string,
  sig: string,
): void {
  ensureMemory(client).lastPublishedSigByInstance.set(instanceId, sig);
}

export function clearPresalesClientMemory(client: TedaWebClient): void {
  clientMemoryStore.delete(client);
}
