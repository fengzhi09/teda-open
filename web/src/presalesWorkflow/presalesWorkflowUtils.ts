import type {
  BoardDelivery,
  BoardGoal,
  PresalesConflictOut,
  PresalesDemandArgs,
  PresalesDemandOut,
  PresalesDeliveryCheckOut,
} from '../api/types';
import type { GoalsStartMaterialsOut, GoalsStartPresalesOut } from '../goalStart/types';

/**
 * B16 T62 客服按顾客条件生成可复核草稿的纯函数工具。
 * 所有判定均与 internal/backend/board_presales_workflow.go / internal/suiterun 的语义一致：
 * - 预算按整数分严格判定（300 元 ≠ 300.01 元），拒绝三位小数、负数、零与非数字；
 * - 不跨店借用信息，不由前端补齐缺项，不用演示资料冒充正式单店；
 * - 草稿是否可沿用只以宿主 verify_delivery 的实时复核结果为准。
 */

export const PRESALES_SUIT_ID = 'teda/customer-service';

export const PRESALES_MISSING_LABELS: Record<string, string> = {
  budget: '单件最高预算',
  currency: '币种',
  limit: '期望推荐款数',
  occasion: '使用场合',
  styles: '款号',
  chest_cm: '净胸围',
  waist_cm: '净腰围',
  primary_color: '首选颜色',
  fit_quantity: '购买件数',
  fit_each_quantity: '每款件数',
};

export const PRESALES_CONFLICT_LABELS: Record<string, string> = {
  cross_store: '跨店或跨团队',
  expired: '资料已过期',
  revoked: '店铺授权已撤销',
  revision_drifted: '单店资料修订已变化',
  team_rule_changed: '团队话术规则已变化',
  not_on_sale: '商品已下架',
  missing_price: '价格缺失',
  price_changed: '价格已变化',
  missing_stock: '库存信息缺失',
  out_of_stock: '已缺货',
  guide_missing: '话术缺失',
  guide_mismatch: '话术与商品不匹配',
  guide_changed: '话术已修订',
  store_changed: '活动店铺已切换',
};

export const PRESALES_OCCASIONS = ['通勤', '约会', '休闲', '宴会'] as const;

export interface PresalesFitForm {
  styles: string;
  chest: string;
  waist: string;
  color: string;
  fallback: string;
  quantity: string;
  eachStyleQuantity?: string;
  askedSize: string;
}

export const EMPTY_PRESALES_FIT_FORM: PresalesFitForm = {
  styles: '', chest: '', waist: '', color: '', fallback: '', quantity: '', eachStyleQuantity: '', askedSize: '',
};

export interface PresalesDemandFormState {
  interpretObjective?: boolean;
  fit?: PresalesFitForm;
  budgetText: string;
  currency: string;
  limitText: string;
  occasion: string;
  /** 逗号分隔的偏好标签 */
  preferencesText: string;
  /** 逗号分隔的硬性条件标签 */
  constraintsText: string;
  explanation: string;
}

export const EMPTY_PRESALES_DEMAND_FORM: PresalesDemandFormState = {
  budgetText: '',
  currency: '',
  limitText: '',
  occasion: '',
  preferencesText: '',
  constraintsText: '',
  explanation: '',
};

export interface BudgetParseResult {
  ok: boolean;
  fen?: number;
  currencyPrefix?: string;
  error?: string;
}

const BUDGET_RE = /^([A-Z]{3})?\s*(\d{1,9})(?:\.(\d{1,2}))?$/;

/**
 * 严格解析单件最高预算文本，精确到分。
 * 合法："300" → 30000；"300.01" → 30001；"USD 50" → 5000 且 currencyPrefix=USD。
 * 非法："300.001"、"0"、"-50"、"abc"、空串。
 */
export function parsePresalesBudget(text: string): BudgetParseResult {
  const raw = text.trim();
  if (!raw) {
    return { ok: false, error: '请先填写顾客的单件最高预算。' };
  }
  const match = BUDGET_RE.exec(raw.toUpperCase());
  if (!match) {
    return {
      ok: false,
      error: '预算格式无效：请填写最多两位小数的正数金额，例如 300 或 300.01。',
    };
  }
  const [, prefix, yuan, fenPart = ''] = match;
  const fenWhole = Number(yuan) * 100 + Number(fenPart.padEnd(2, '0'));
  if (!Number.isSafeInteger(fenWhole) || fenWhole <= 0) {
    return { ok: false, error: '预算必须大于 0。' };
  }
  return { ok: true, fen: fenWhole, currencyPrefix: prefix };
}

export function formatBudgetFen(fen: number | undefined): string {
  if (fen === undefined || !Number.isFinite(fen)) return '';
  const yuan = Math.floor(fen / 100);
  const rest = fen % 100;
  return rest === 0 ? `${yuan}` : `${yuan}.${String(rest).padStart(2, '0')}`;
}

function splitTags(text: string): string[] {
  const seen = new Set<string>();
  for (const part of text.split(/[,，、;；\n]/)) {
    const tag = part.trim();
    if (tag) seen.add(tag);
  }
  return Array.from(seen);
}

export interface BuildDemandResult {
  args: PresalesDemandArgs | null;
  error: string;
}

/**
 * 将表单转换为 PresalesDemandArgs；任何字段不合法时整体拒绝并给出就地提示，
 * 绝不静默截断或替换用户输入。Operation 固定不带，由宿主按 recommend 处理。
 */
export function buildPresalesDemandArgs(
  form: PresalesDemandFormState,
  options: { materials?: GoalsStartMaterialsOut | null; demand?: PresalesDemandOut | null } = {},
): BuildDemandResult {
  const args: PresalesDemandArgs = {};
  if (form.interpretObjective !== undefined) args.interpret_objective = form.interpretObjective;
  if (form.interpretObjective) {
    args.expected_source_revision = options.materials?.revision?.trim() || undefined;
    args.expected_source_digest = options.materials?.source_digest?.trim() || undefined;
    return { args, error: '' };
  }
  const fit = form.fit;
  if (fit?.styles.trim()) {
    const measurements = [
      [fit.chest.trim(), 300, '净胸围'],
      [fit.waist.trim(), 300, '净腰围'],
      [fit.quantity.trim(), 100, '购买总件数'],
      [fit.eachStyleQuantity?.trim(), 100, '每款件数'],
    ] as const;
    for (const [value, max, label] of measurements) {
      if (value && (!/^\d+$/.test(value) || Number(value) < 1 || Number(value) > max)) {
        return { args: null, error: `${label}必须是 1 到 ${max} 之间的整数。` };
      }
    }
    const styles = splitTags(fit.styles);
    const totalQuantity = Number(fit.quantity) || undefined;
    const eachStyleQuantity = Number(fit.eachStyleQuantity) || undefined;
    if (eachStyleQuantity && (styles.length * eachStyleQuantity > 100 ||
      (totalQuantity && styles.length * eachStyleQuantity !== totalQuantity))) {
      return { args: null, error: '购买总件数须等于款数乘以每款件数，且最多 100 件。' };
    }
    args.fit = {
      styles,
      chest_cm: Number(fit.chest) || undefined,
      waist_cm: Number(fit.waist) || undefined,
      primary_color: fit.color.trim() || undefined,
      fallback_colors: splitTags(fit.fallback),
      quantity: totalQuantity,
      each_style_quantity: eachStyleQuantity,
      asked_size: fit.askedSize.trim() || undefined,
    };
    if (!args.fit.styles?.length) return { args: null, error: '请填写顾客明确提到的款号。' };
  }
  const currency = form.currency.trim().toUpperCase();
  if (form.budgetText.trim()) {
    const parsed = parsePresalesBudget(form.budgetText);
    if (!parsed.ok) {
      return { args: null, error: parsed.error ?? '预算格式无效。' };
    }
    if (parsed.currencyPrefix && currency && parsed.currencyPrefix !== currency) {
      return {
        args: null,
        error: `预算文本币种 ${parsed.currencyPrefix} 与所选币种 ${currency} 不一致。`,
      };
    }
    args.budget_fen = parsed.fen;
    args.budget_text = form.budgetText.trim();
    if (currency) args.currency = currency;
  } else if (currency && currency !== (options.materials?.currency ?? '').toUpperCase()) {
    args.currency = currency;
  }
  if (form.limitText.trim()) {
    if (!/^[1-9]\d{0,1}$/.test(form.limitText.trim()) || Number(form.limitText.trim()) > 10) {
      return { args: null, error: '期望推荐款数必须是 1 到 10 之间的整数。' };
    }
    args.limit = Number(form.limitText.trim());
  }
  const occasion = form.occasion.trim();
  if (occasion) args.occasion = occasion;
  const preferences = splitTags(form.preferencesText);
  if (preferences.length) args.preferences = preferences;
  const constraints = splitTags(form.constraintsText);
  if (constraints.length) args.constraints = constraints;
  const explanation = form.explanation.trim();
  if (explanation) args.explanation = explanation;

  // 资料预期修订与摘要严格来自当前授权单店资料的实际 revision / source_digest，
  // 绝不从 demand.source（条件来源类型 explicit / ask_user）切取。
  const expectedRevision = options.materials?.revision?.trim();
  if (expectedRevision) args.expected_source_revision = expectedRevision;
  const expectedDigest = options.materials?.source_digest?.trim();
  if (expectedDigest) args.expected_source_digest = expectedDigest;

  return { args: Object.keys(args).length ? args : null, error: '' };
}

export function describeDemandSource(source: string | undefined): string {
  const raw = (source ?? '').trim().toLowerCase();
  if (!raw) return '';
  switch (raw) {
    case 'explicit':
      return '表单录入';
    case 'ask_user':
      return '问答补充';
    case 'explicit+ask_user':
      return '表单录入与问答合并';
    case 'model':
      return '本机模型理解';
    case 'goal_text':
      return '目标正文解析';
    default:
      return raw.includes('model') ? '含本机模型解释' : raw.includes('ask_user') ? '问答补充' : raw.includes('explicit') ? '表单录入' : '';
  }
}

/**
 * 清理面向界面展示的后端提示文案，隐藏内部工单号与 RPC/动作标识符，保持业务语义不变。
 */
export function sanitizePresalesUserText(text: string | undefined | null): string {
  if (!text) return '';
  let out = text;
  out = out.replace(/（T\d+\s*正式单店资料可随时导入替换）/g, '（可随时导入并发布正式单店资料替换）');
  out = out.replace(/（T\d+）/g, '');
  out = out.replace(/\bT6[12]\b\s*/g, '');
  out = out.replace(/ui\.presales\.preflight\/publish/g, '「客服门店资料」预检并发布');
  out = out.replace(/ui\.presales\.[a-z_]+/g, '「客服门店资料」');
  out = out.replace(/ui\.goals\.start/g, '确认执行');
  out = out.replace(/ui\.goals\.preview/g, '查看任务详情');
  out = out.replace(/ui\.board\.apply/g, '看板操作');
  out = out.replace(/\bask_user\b/g, '就地问答');
  out = out.replace(/\bstart_work\b/g, '看板发起');
  out = out.replace(/\breopen_goal\b/g, '原目标重开');
  out = out.replace(/\bverify_delivery\b/g, '实时核实');
  out = out.replace(/\banswer_question\b/g, '回答待答问题');
  out = out.replace(/\bcontinue_presales\b/g, '原目标续跑');
  out = out.replace(/使用新的\s*command_id\s*/g, '');
  out = out.replace(/（([^）]*\b(?:budget|currency|limit|occasion)\b[^）]*)）/g, (_, inner: string) => {
    const replaced = inner
      .replace(/\bbudget\b/g, '单件最高预算')
      .replace(/\bcurrency\b/g, '币种')
      .replace(/\blimit\b/g, '期望推荐款数')
      .replace(/\boccasion\b/g, '使用场合');
    return `（${replaced}）`;
  });
  return out.replace(/\s{2,}/g, ' ').trim();
}

export function demandFormFromDemand(demand: PresalesDemandOut | null | undefined): PresalesDemandFormState {
  if (!demand) return { ...EMPTY_PRESALES_DEMAND_FORM };
  const fit = demand.fit;
  return {
    fit: fit ? {
      styles: (fit.styles ?? []).join('、'),
      chest: String(fit.chest_cm || ''),
      waist: String(fit.waist_cm || ''),
      color: fit.primary_color ?? '',
      fallback: (fit.fallback_colors ?? []).join('、'),
      quantity: String(fit.quantity || ''),
      eachStyleQuantity: String(fit.each_style_quantity || ''),
      askedSize: fit.asked_size ?? '',
    } : undefined,
    budgetText: formatBudgetFen(demand.budget_fen),
    currency: demand.currency ?? '',
    limitText: demand.limit ? String(demand.limit) : '',
    occasion: demand.occasion ?? '',
    preferencesText: (demand.preferences ?? []).join('、'),
    constraintsText: (demand.constraints ?? []).join('、'),
    explanation: demand.explanation ?? '',
  };
}

export function describeMissing(
  missing: string[] | undefined,
  options: { defaultCurrency?: string } = {},
): string[] {
  const hasDefaultCurrency = Boolean(options.defaultCurrency?.trim());
  return (missing ?? [])
    .filter((key) => !(hasDefaultCurrency && key === 'currency'))
    .map((key) => PRESALES_MISSING_LABELS[key] ?? key);
}

/** 顾客条件在界面上必须与当前授权单店一致；不一致时直接拒绝，不尝试从其他店借用信息。 */
export function checkStoreBinding(
  materials: GoalsStartMaterialsOut | null | undefined,
  demand: PresalesDemandOut | null | undefined,
): string {
  const authStore = materials?.store ?? '';
  const requested = demand?.requested_store ?? '';
  if (authStore && requested && requested !== authStore) {
    return `顾客指定店铺 ${requested} 与当前授权店铺 ${authStore} 不一致，已拒绝跨店查询。`;
  }
  if (requested && !authStore) {
    return `当前没有已授权的单店资料，无法为店铺 ${requested} 生成草稿。`;
  }
  return '';
}

export interface PresalesWorkflowAvailability {
  usable: boolean;
  reason: string;
}

/** 只有正式导入且当前有权的单店资料可用于出稿；演示资料恒不可用于真实草稿。 */
export function inspectPresalesWorkflowMaterials(
  materials: GoalsStartMaterialsOut | null | undefined,
  _capabilitiesPresales?: { available?: boolean; mode?: string; store?: string; problem_code?: string },
): PresalesWorkflowAvailability {
  void _capabilitiesPresales;
  if (!materials || materials.kind === 'none') {
    return {
      usable: false,
      reason: '当前没有已发布的正式单店资料，请先在「客服门店资料」中预检并发布，再生成草稿。',
    };
  }
  if (materials.synthetic || materials.kind === 'demo') {
    return {
      usable: false,
      reason: '当前仅有合成演示资料，不能用于生成顾客草稿；请发布正式单店资料。',
    };
  }
  if (!materials.formal_imported) {
    return { usable: false, reason: '正式单店资料尚未完成导入核验，暂不能生成草稿。' };
  }
  if (materials.expires_at) {
    const exp = Date.parse(materials.expires_at);
    if (Number.isFinite(exp) && exp <= Date.now()) {
      return { usable: false, reason: '当前单店资料已过期，请重新发布后再生成草稿。' };
    }
  }
  if (!materials.store) {
    return { usable: false, reason: '尚未确认当前授权店铺，无法生成草稿。' };
  }
  return { usable: true, reason: '' };
}

export type PresalesDeliveryViewKind = 'none' | 'valid' | 'withdrawn' | 'invalid';

export interface PresalesDeliveryView {
  kind: PresalesDeliveryViewKind;
  headline: string;
  detail: string;
}

/** 根据宿主实时复核结果给出面向客服的草稿状态；绝不把 withdrawn/invalid 草稿继续展示为可用。 */
export function classifyDeliveryCheck(
  check: PresalesDeliveryCheckOut | null | undefined,
): PresalesDeliveryView {
  if (!check) return { kind: 'none', headline: '尚未核实', detail: '展示或使用草稿前需由宿主实时核实价格、库存、修订与授权。' };
  if (check.withdrawn) {
    return {
      kind: 'withdrawn',
      headline: '草稿已撤回',
      detail: check.summary || check.reason || '价格、库存、资料修订或授权已变化，旧草稿不可沿用。',
    };
  }
  if (!check.valid) {
    return { kind: 'invalid', headline: '草稿不可沿用', detail: check.summary || check.reason || '复核未通过。' };
  }
  return { kind: 'valid', headline: '草稿复核有效', detail: check.summary || '价格、库存、修订与授权均与生成时一致。' };
}

export function describeConflicts(conflicts: PresalesConflictOut[] | undefined): string[] {
  return (conflicts ?? []).map((c) => {
    const label = PRESALES_CONFLICT_LABELS[c.kind] ?? c.kind;
    const sku = c.sku ? `（${c.sku}）` : '';
    return `${label}${sku}：${c.detail}`;
  });
}

/** 从看板目标中找出当前最新、真实（非撤回）的客服草稿交付。 */
export function latestActivePresalesDelivery(goal: BoardGoal | null) {
  if (!goal?.deliveries?.length) return null;
  for (let i = goal.deliveries.length - 1; i >= 0; i -= 1) {
    const d = goal.deliveries[i];
    if (d.kind === 'presales_draft' && (d.status === 'ready' || d.status === 'draft')) return d;
  }
  return null;
}

export function latestPresalesDelivery(goal: BoardGoal | null) {
  if (!goal?.deliveries?.length) return null;
  for (let i = goal.deliveries.length - 1; i >= 0; i -= 1) {
    if (goal.deliveries[i].kind === 'presales_draft') return goal.deliveries[i];
  }
  return null;
}

export function describePresalesStatus(out: GoalsStartPresalesOut | null | undefined): string {
  if (!out) return '';
  switch (out.status) {
    case 'draft':
      return out.review_required ? '已生成待人工审核草稿' : '已生成草稿';
    case 'ask_user':
      return '需要补充顾客条件';
    case 'needs_materials':
      return '缺少可用的正式单店资料';
    case 'no_match':
      return '没有满足条件的商品，未凑数';
    default:
      return out.status_label || out.status;
  }
}

/** 判断是否为客服澄清题（可就地答复并续跑）；评分题与凭据题不在此处处理。 */
export function isPresalesClarifyQuestion(goal: BoardGoal | null): boolean {
  const q = goal?.pending_question;
  if (!q) return false;
  if (q.kind === 'score' || q.kind === 'secret') return false;
  return goal.suite?.suite_id === PRESALES_SUIT_ID;
}

/** 合并看板持久复核状态与本地刚返回的复核状态，确保撤回/失效状态绝不被旧缓存覆盖。 */
export function resolveEffectiveDeliveryCheck(
  goal: BoardGoal | null | undefined,
  localCheck: PresalesDeliveryCheckOut | null | undefined,
): PresalesDeliveryCheckOut | null {
  const goalCheck = goal?.presales_check ?? null;
  if (!goalCheck) return localCheck ?? null;
  if (!localCheck) return goalCheck;
  if (goalCheck.delivery_id !== localCheck.delivery_id) {
    return (goalCheck.delivery_version ?? 0) >= (localCheck.delivery_version ?? 0)
      ? goalCheck
      : localCheck;
  }
  if (goalCheck.withdrawn || !goalCheck.valid) {
    if (!localCheck.withdrawn && localCheck.valid) return goalCheck;
  }
  if ((localCheck.revision ?? 0) > (goalCheck.revision ?? 0)) {
    return localCheck;
  }
  return goalCheck;
}

/** 精确判定单条客服草稿交付是否已撤回或经宿主复核失效（失效后正文与逐款依据不得作为工作草稿展示）。 */
export function isPresalesDeliveryWithdrawn(
  delivery: { id: string; kind: string; status: string } | null | undefined,
  check: PresalesDeliveryCheckOut | null | undefined,
): boolean {
  if (!delivery || delivery.kind !== 'presales_draft') return false;
  if (delivery.status === 'withdrawn' || delivery.status === 'superseded') return true;
  if (check && (!check.delivery_id || check.delivery_id === delivery.id)) {
    if (check.withdrawn || !check.valid) return true;
  }
  return false;
}

/** 本人决定与当前可用性分开判断，避免旧的「待复核」标签覆盖已记录的决定。 */
export function presalesDeliveryLabel(delivery: BoardDelivery, withdrawn: boolean, fallback?: string) {
  if (delivery.review?.status === 'returned') return withdrawn ? '已退回（已撤回）' : '已退回';
  if (withdrawn) return '已撤回';
  if (delivery.review?.status === 'accepted') return '已采纳';
  return fallback || delivery.status_label || delivery.status;
}

export function canKeepPresalesOpening(result: GoalsStartPresalesOut | null | undefined): boolean {
  if (result?.status !== 'draft' && result?.status !== 'ask_user') return false;
  const check = result.delivery_check;
  return !check?.withdrawn && check?.valid !== false && !isPresalesDeliveryWithdrawn(result.delivery, check);
}

export interface PresalesNoMatchOutcome {
  kind: 'no_match' | 'needs_materials';
  headline: string;
  detail: string;
  gaps: string[];
}

/**
 * 推导当前客服目标的无匹配/待补资料终态，保证主工作台与客服草稿弹窗显示同一状态与原因。
 * 仅在当前没有待答问题且没有有效在审草稿时返回。
 */
export function derivePresalesNoMatchOutcome(
  goal: BoardGoal | null | undefined,
  localResult?: GoalsStartPresalesOut | null,
): PresalesNoMatchOutcome | null {
  if (!goal || goal.suite?.suite_id !== PRESALES_SUIT_ID) return null;
  if (goal.pending_question) return null;
  const active = latestActivePresalesDelivery(goal);
  const check = goal.presales_check ?? null;
  if (active && !isPresalesDeliveryWithdrawn(active, check)) {
    return null;
  }

  if (localResult && (localResult.status === 'no_match' || localResult.status === 'needs_materials')) {
    const isNoMatch = localResult.status === 'no_match';
    const detail = sanitizePresalesUserText(
      localResult.summary ||
        (isNoMatch
          ? '资料完整，但没有满足本次条件的款式；未放宽预算、库存、场合或店铺范围。'
          : '关键商品资料待补齐，未生成草稿。'),
    );
    const gaps = (localResult.gaps ?? []).map((g) => sanitizePresalesUserText(g)).filter(Boolean);
    return {
      kind: isNoMatch ? 'no_match' : 'needs_materials',
      headline: isNoMatch ? '无匹配' : '待补资料',
      detail,
      gaps,
    };
  }

  const runs = goal.runs ?? [];
  for (let i = runs.length - 1; i >= 0; i -= 1) {
    const r = runs[i];
    if (r.suite_id && r.suite_id !== PRESALES_SUIT_ID) continue;
    if (r.status === 'succeeded') {
      // 最新运行已成功产出交付（即使后来被撤回，也不应伪装为无匹配）
      return null;
    }
    if ((r.status === 'failed' || r.status === 'denied') && r.summary?.trim()) {
      const summary = sanitizePresalesUserText(r.summary);
      const isNoMatch = /没有满足|无匹配|无合资格|未放宽|未凑数/.test(summary);
      if (!isNoMatch) return null;
      return {
        kind: 'no_match',
        headline: '无匹配',
        detail: summary,
        gaps: [],
      };
    }
  }
  return null;
}

export interface PresalesGoalSummaryView {
  badgeText: string;
  badgeTone: 'accent' | 'warn' | '';
  headline: string;
  detail: string;
}

/** 面向主界面摘要区的真实状态投影：严格区分待补条件、待评分、无匹配、撤回与待审草稿。 */
export function describePresalesGoalSummaryStatus(
  goal: BoardGoal | null | undefined,
  localResult?: GoalsStartPresalesOut | null,
): PresalesGoalSummaryView {
  if (!goal || goal.suite?.suite_id !== PRESALES_SUIT_ID) {
    return {
      badgeText: '尚未核实',
      badgeTone: '',
      headline: '按顾客条件生成带来源与限制的可复核草稿',
      detail: '新建客服目标或在确认任务时选择客服套件并录入顾客条件后，可在此就地答复、发起与重开。',
    };
  }
  const delivery = latestPresalesDelivery(goal);
  const check = resolveEffectiveDeliveryCheck(goal, localResult?.delivery_check ?? null);
  const checkView = classifyDeliveryCheck(check);
  const noMatch = derivePresalesNoMatchOutcome(goal, localResult);
  const pending = goal.pending_question ?? null;

  if (delivery?.review?.status === 'returned') {
    return { badgeText: '客服已退回', badgeTone: 'warn', headline: '草稿已退回',
      detail: sanitizePresalesUserText(delivery.review.reason || '可在原目标重开。') };
  }
  if (delivery?.review?.status === 'accepted' && !isPresalesDeliveryWithdrawn(delivery, check)) {
    return { badgeText: '客服已采纳', badgeTone: 'accent', headline: '此版本已采纳',
      detail: '已记录客服决定，草稿未外发。' };
  }

  if (delivery && isPresalesDeliveryWithdrawn(delivery, check)) {
    return {
      badgeText: checkView.kind === 'withdrawn' || checkView.kind === 'invalid' ? checkView.headline : '草稿已撤回',
      badgeTone: 'warn',
      headline: '草稿已撤回，旧正文与依据已隐藏',
      detail: sanitizePresalesUserText(
        checkView.kind !== 'none'
          ? checkView.detail
          : delivery.summary || '资料、价格、库存或授权已变化，旧草稿不可沿用。',
      ),
    };
  }

  if (pending) {
    if (pending.kind === 'score') {
      return {
        badgeText: checkView.kind === 'valid' ? checkView.headline : '待评分',
        badgeTone: checkView.kind === 'valid' ? 'accent' : '',
        headline: '待人工复核与评分',
        detail: '草稿已交付待复核，可打开工作流核对来源或完成帮助度评分（评分不触发外发）。',
      };
    }
    if (isPresalesClarifyQuestion(goal)) {
      return {
        badgeText: '待补充条件',
        badgeTone: 'warn',
        headline: '待补充顾客条件',
        detail: sanitizePresalesUserText(pending.prompt || '请先就地答复缺失的顾客条件，确认后再查货起草。'),
      };
    }
    return {
      badgeText: '待答复',
      badgeTone: 'warn',
      headline: '待答复问题',
      detail: sanitizePresalesUserText(pending.prompt || '当前目标有待答复问题。'),
    };
  }

  if (noMatch) {
    return {
      badgeText: noMatch.headline,
      badgeTone: 'warn',
      headline: noMatch.kind === 'no_match' ? '当前条件无匹配商品（未凑数）' : '单店资料待补齐',
      detail: noMatch.detail,
    };
  }

  if (delivery) {
    return {
      badgeText: checkView.headline,
      badgeTone: checkView.kind === 'valid' ? 'accent' : checkView.kind === 'none' ? '' : 'warn',
      headline: delivery.status_label || delivery.status,
      detail: '草稿仅依据当前授权单店资料生成，需人工复核，不会外发。',
    };
  }

  return {
    badgeText: checkView.headline,
    badgeTone: checkView.kind === 'valid' ? 'accent' : checkView.kind === 'none' ? '' : 'warn',
    headline: '尚未生成草稿',
    detail: '草稿仅依据当前授权单店资料生成，需人工复核，不会外发。',
  };
}

export function mergeMaterials(
  base: GoalsStartMaterialsOut | null | undefined,
  next: GoalsStartMaterialsOut | null | undefined,
): GoalsStartMaterialsOut | null {
  if (!next) return base ?? null;
  return { ...(base ?? {}), ...next } as GoalsStartMaterialsOut;
}


export const PRESALES_EMOTIONAL_KEYWORDS = [
  '怎么还不行',
  '太慢了',
  '听不懂',
  '不要了',
  '投诉',
  '算了',
  '问了好几遍',
  '找人工',
  '转人工',
] as const;

export interface PresalesEscalationGoalLike {
  objective?: string;
  status?: string;
  notes?: string[];
  status_reason?: string;
  pending_question?: { prompt?: string; status?: string } | null;
  presales_demand?: PresalesDemandOut | null;
  presales_check?: PresalesDeliveryCheckOut | null;
}

export interface PresalesEscalationDetection {
  kind: 'none' | 'emotional' | 'technical';
  reasons: string[];
  reason: string;
  demandSummary: string;
  suggestedCalmReply: string;
}

function formatPresalesEscalationDemand(goal: PresalesEscalationGoalLike): string {
  const demand = goal.presales_demand;
  const fit = demand?.fit;
  const parts: string[] = [];
  if (fit?.styles?.length) parts.push(`款号 ${fit.styles.join('、')}`);
  if (fit?.primary_color) parts.push(`颜色 ${fit.primary_color}`);
  if (fit?.fallback_colors?.length) parts.push(`备选颜色 ${fit.fallback_colors.join('、')}`);
  const measures: string[] = [];
  if (fit?.chest_cm) measures.push(`胸围 ${fit.chest_cm}cm`);
  if (fit?.waist_cm) measures.push(`腰围 ${fit.waist_cm}cm`);
  if (measures.length) parts.push(`净体围 ${measures.join('、')}`);
  if (fit?.asked_size) parts.push(`点名尺码 ${fit.asked_size}`);
  if (fit?.quantity && fit.quantity > 0) parts.push(`数量 ${fit.quantity} 件`);
  if (demand?.budget_fen !== undefined && demand.budget_fen !== null && demand.budget_fen > 0) {
    const cur = demand.currency && demand.currency !== 'CNY' ? `（${demand.currency}）` : '';
    parts.push(`预算 ${formatBudgetFen(demand.budget_fen)} 元${cur}`);
  }
  if (demand?.occasion) parts.push(`场合 ${demand.occasion}`);
  return parts.length ? parts.join('；') : '暂未提取到已核结构化条件（请直接参考下方原始目标记录，仍避免重问已答内容）';
}

/**
 * 纯前端早期升级检测：只读现有 goal 字段，不新增接口契约。
 * 情绪摩擦或反复澄清未解返回 kind='emotional'（界面据此显示橙色人工介入横幅）；
 * 技术类阻断（如撤权/跨店/资料过期撤回）返回 kind='technical'，不会触发情绪横幅。
 */
export function detectPresalesEscalation(
  goal: PresalesEscalationGoalLike | null | undefined,
): PresalesEscalationDetection {
  const demandSummary = goal ? formatPresalesEscalationDemand(goal) : '';
  if (!goal) {
    return { kind: 'none', reasons: [], reason: '', demandSummary, suggestedCalmReply: '' };
  }

  const texts = [
    goal.objective,
    goal.status_reason,
    goal.pending_question?.prompt,
    ...(goal.notes ?? []),
  ].filter((s): s is string => typeof s === 'string' && s.trim() !== '');
  const corpus = texts.join('\n');

  const reasons: string[] = [];
  const hitKeywords = PRESALES_EMOTIONAL_KEYWORDS.filter((kw) => corpus.includes(kw));
  if (hitKeywords.length) {
    reasons.push(`顾客出现情绪/转人工信号（命中“${hitKeywords.join('”“')}”）`);
  }

  const clarifyNotes = (goal.notes ?? []).filter((n) =>
    /(澄清|待确认|待补|未解决|未满足|补充条件|尚缺)/.test(n),
  );
  if (clarifyNotes.length >= 2) {
    reasons.push(`同一条件反复澄清未解决（已记录 ${clarifyNotes.length} 次澄清/待补）`);
  } else if (
    /第\s*(?:[二三四五六七八九十]|\d{1,2})\s*(?:次|轮|遍)[^。！？\n]{0,16}(?:仍|还没|没有|未)|(?:反复|多次)(?:澄清|改口|追问|未解)|问了好几遍/.test(corpus)
  ) {
    reasons.push('对话中出现多次追问或反复未解决的信号');
  }

  if (reasons.length) {
    const reply = hitKeywords.length
      ? '很抱歉让您久等了，您的需求我已经记录整理好了，接下来由人工客服专门为您核对处理，不用您再重复说一遍。'
      : '抱歉让您反复确认了这么久，您前面提过的需求我已整理好并接手核对，接下来由人工客服直接跟进给出明确结果，不再重复问您。';
    return { kind: 'emotional', reasons, reason: reasons.join('；'), demandSummary, suggestedCalmReply: reply };
  }

  const check = goal.presales_check;
  if (check?.withdrawn && /revoked|forbidden|cross_store|expired|permission|授权|跨店|过期/i.test(`${check.reason ?? ''} ${check.summary ?? ''}`)) {
    const technicalReason = `技术通道升级：${check.summary || check.reason || '门店授权或实时资料异常，旧草稿已撤回'}`;
    return { kind: 'technical', reasons: [technicalReason], reason: technicalReason, demandSummary, suggestedCalmReply: '' };
  }

  return { kind: 'none', reasons: [], reason: '', demandSummary, suggestedCalmReply: '' };
}
