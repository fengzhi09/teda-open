import { type TedaWebClient, WebAPIError } from '../api/client';
import type {
  InteractionAction,
  InteractionActionParams,
  InteractionControlRef,
  InteractionDecisionOut,
  InteractionDeliveryVerifyRequest,
  InteractionEvidenceOut,
  InteractionExpectedOutcome,
  InteractionGetOut,
  InteractionGrantOut,
  InteractionProposeOut,
  InteractionReconcileOut,
  InteractionScope,
  InteractionStopOut,
  InteractionTargetRef,
  InteractionTargetScopeRule,
} from '../api/types';
import {
  CODING_PREVIEW_ALLOWED_ACTIONS,
  containsSecretOrCredential,
  FUNC_INTERACTION_APPROVE,
  FUNC_INTERACTION_EVIDENCE,
  FUNC_INTERACTION_GET,
  FUNC_INTERACTION_GRANT,
  FUNC_INTERACTION_PROPOSE,
  FUNC_INTERACTION_RECONCILE,
  FUNC_INTERACTION_REJECT,
  FUNC_INTERACTION_REVOKE,
  FUNC_INTERACTION_STOP,
  isDisallowedCodingPreviewControl,
  isInteractionDeliveryMode,
  isSensitiveControlInput,
  validateRelativePreviewPath,
} from './interactionUtils';

/**
 * 网页受限通道下的受控动作 RPC 客户端封装。
 * 严格复用持有网页会话的 TedaWebClient.call（POST /web/api，HttpOnly Cookie + X-TEDA-CSRF + Teda-UI-Revision: 2），
 * 绝不读取原生令牌，绝不自行调用任何本机或浏览器驱动。
 */

function assertNoSecretText(value: string | undefined, fieldLabel: string): void {
  if (value && containsSecretOrCredential(value)) {
    throw new WebAPIError(
      403,
      'AccessDenied',
      `${fieldLabel}疑似包含凭据、密码或密钥特征，网页受控通道已拦截，绝不提交密钥。`,
      false,
    );
  }
}

function cleanTargetRef(target: InteractionTargetRef): Record<string, unknown> {
  const out: Record<string, unknown> = { kind: target.kind };
  if (target.context_id?.trim()) out.context_id = target.context_id.trim();
  if (target.kind === 'site') {
    if (target.site_origin?.trim()) out.site_origin = target.site_origin.trim();
    if (target.url?.trim()) out.url = target.url.trim();
  } else if (target.kind === 'window') {
    if (target.app_id?.trim()) out.app_id = target.app_id.trim();
    if (target.process_id && target.process_id > 0) out.process_id = target.process_id;
    if (target.window_id?.trim()) out.window_id = target.window_id.trim();
    if (target.window_title?.trim()) out.window_title = target.window_title.trim();
  }
  const obs = target.observation_ref;
  if (obs && (obs.observation_id?.trim() || obs.revision?.trim() || obs.digest?.trim())) {
    const cleanObs: Record<string, unknown> = {};
    if (obs.observation_id?.trim()) cleanObs.observation_id = obs.observation_id.trim();
    if (obs.revision?.trim()) cleanObs.revision = obs.revision.trim();
    if (obs.digest?.trim()) cleanObs.digest = obs.digest.trim();
    if (obs.observed_at?.trim()) cleanObs.observed_at = obs.observed_at.trim();
    out.observation_ref = cleanObs;
  }
  return out;
}

function cleanScopeRule(rule: InteractionTargetScopeRule): Record<string, unknown> {
  const out: Record<string, unknown> = { kind: rule.kind };
  if (rule.kind === 'site') {
    if (rule.site_origin?.trim()) out.site_origin = rule.site_origin.trim();
    if (rule.path_prefix?.trim()) out.path_prefix = rule.path_prefix.trim();
  } else if (rule.kind === 'window') {
    if (rule.app_id?.trim()) out.app_id = rule.app_id.trim();
    if (rule.process_id && rule.process_id > 0) out.process_id = rule.process_id;
    if (rule.window_id?.trim()) out.window_id = rule.window_id.trim();
    if (rule.window_title_prefix?.trim()) out.window_title_prefix = rule.window_title_prefix.trim();
    if (rule.practice_window) out.practice_window = true;
  }
  return out;
}

function cleanDeliveryVerifyRequest(
  req: InteractionDeliveryVerifyRequest,
  context: 'grant' | 'propose',
): Record<string, unknown> {
  if (!isInteractionDeliveryMode(req.mode)) {
    throw new WebAPIError(
      400,
      'InvalidArgument',
      `不支持的交付核验模式：${String(req.mode)}。`,
      false,
    );
  }
  if (context === 'grant' && req.mode !== 'coding_preview') {
    throw new WebAPIError(
      400,
      'InvalidArgument',
      'delivery_verify 授权仅支持 coding_preview；客服练习窗口请使用窗口规则的 practice_window=true。',
      false,
    );
  }
  const deliveryId = (req.delivery_id ?? '').trim();
  const deliveryVersion = req.delivery_version ?? 0;
  if (!deliveryId || !Number.isInteger(deliveryVersion) || deliveryVersion <= 0) {
    throw new WebAPIError(
      400,
      'InvalidArgument',
      '交付核验必须明确绑定真实的 delivery_id 与正整数 delivery_version。',
      false,
    );
  }
  const out: Record<string, unknown> = {
    mode: req.mode,
    delivery_id: deliveryId,
    delivery_version: deliveryVersion,
  };
  if (req.mode === 'coding_preview') {
    const pathCheck = validateRelativePreviewPath(req.preview_path);
    if (!pathCheck.valid) {
      throw new WebAPIError(
        400,
        'InvalidArgument',
        pathCheck.error || 'preview_path 必须为独立副本内相对路径。',
        false,
      );
    }
    if (pathCheck.value) {
      out.preview_path = pathCheck.value;
    }
  } else if (req.preview_path?.trim()) {
    throw new WebAPIError(
      400,
      'InvalidArgument',
      'presales_practice 客服练习窗口核验不允许指定 preview_path。',
      false,
    );
  }
  return out;
}

function cleanControlRef(control?: InteractionControlRef): Record<string, unknown> | undefined {
  if (!control) return undefined;
  if (isSensitiveControlInput(control)) {
    throw new WebAPIError(
      403,
      'AccessDenied',
      '禁止对密码框或敏感控件发起网页受控动作提案。',
      false,
    );
  }
  const out: Record<string, unknown> = {};
  if (control.control_id?.trim()) out.control_id = control.control_id.trim();
  if (control.role?.trim()) out.role = control.role.trim();
  if (control.locator?.trim()) out.locator = control.locator.trim();
  if (control.label?.trim()) out.label = control.label.trim();
  return Object.keys(out).length > 0 ? out : undefined;
}

function cleanActionParams(
  action: InteractionAction,
  params?: InteractionActionParams,
): Record<string, unknown> | undefined {
  if (!params) return undefined;
  if (params.sensitive) {
    throw new WebAPIError(
      403,
      'AccessDenied',
      '禁止通过网页受控动作通道传递敏感明文。',
      false,
    );
  }
  if (params.full_screen) {
    throw new WebAPIError(
      403,
      'AccessDenied',
      '禁止申请全屏截图或全屏读取。',
      false,
    );
  }
  const out: Record<string, unknown> = {};
  if (action === 'input') {
    assertNoSecretText(params.text, '输入文本');
    if (params.text !== undefined && params.text !== '') out.text = params.text;
    if (params.clear_first) out.clear_first = true;
  } else if (action === 'navigate') {
    assertNoSecretText(params.url, '跳转地址');
    if (params.url?.trim()) out.url = params.url.trim();
  } else if (action === 'read' || action === 'verify') {
    if (params.attribute?.trim()) out.attribute = params.attribute.trim();
    if (params.max_bytes && params.max_bytes > 0) out.max_bytes = params.max_bytes;
    if (params.region) out.region = params.region;
  } else if (action === 'screenshot') {
    if (params.region) out.region = params.region;
  }
  if (params.timeout_ms && params.timeout_ms > 0) out.timeout_ms = params.timeout_ms;
  return Object.keys(out).length > 0 ? out : undefined;
}

export interface InteractionGetParams {
  expected_workspace_id?: string;
  goal_id?: string;
  expected_goal_revision?: number;
  proposal_id?: string;
  receipt_id?: string;
  delivery_id?: string;
  delivery_version?: number;
  include_delivery_verifications?: boolean;
  proposal_statuses?: string[];
  include_audit?: boolean;
  limit?: number;
}

export function getInteraction(
  client: TedaWebClient,
  args: InteractionGetParams = {},
  signal?: AbortSignal,
): Promise<InteractionGetOut> {
  const payload: Record<string, unknown> = {};
  if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
  if (args.goal_id) payload.goal_id = args.goal_id;
  if (args.expected_goal_revision && args.expected_goal_revision > 0) {
    payload.expected_goal_revision = args.expected_goal_revision;
  }
  if (args.proposal_id) payload.proposal_id = args.proposal_id;
  if (args.receipt_id) payload.receipt_id = args.receipt_id;
  if (args.delivery_id?.trim()) payload.delivery_id = args.delivery_id.trim();
  if (args.delivery_version && args.delivery_version > 0) {
    payload.delivery_version = args.delivery_version;
  }
  if (args.include_delivery_verifications) {
    payload.include_delivery_verifications = true;
  }
  if (args.proposal_statuses?.length) payload.proposal_statuses = args.proposal_statuses;
  if (args.include_audit) payload.include_audit = true;
  if (args.limit && args.limit > 0) payload.limit = args.limit;
  return client.call<InteractionGetOut>(FUNC_INTERACTION_GET, payload, signal);
}

export interface InteractionGrantParams {
  command_id: string;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  goal_id: string;
  expected_goal_revision: number;
  driver_id: string;
  driver_version?: string;
  scopes: InteractionScope[];
  allowed_targets: InteractionTargetScopeRule[];
  ttl_seconds: number;
  delivery_verify?: InteractionDeliveryVerifyRequest;
}

export function grantInteraction(
  client: TedaWebClient,
  args: InteractionGrantParams,
  signal?: AbortSignal,
): Promise<InteractionGrantOut> {
  const cleanDeliveryVerify = args.delivery_verify
    ? cleanDeliveryVerifyRequest(args.delivery_verify, 'grant')
    : undefined;

  if (cleanDeliveryVerify && args.allowed_targets.length > 0) {
    throw new WebAPIError(
      400,
      'InvalidArgument',
      'coding_preview 授权的站点范围由服务端根据真实交付派生，allowed_targets 必须留空，禁止手动指定地址。',
      false,
    );
  }

  for (const rule of args.allowed_targets) {
    assertNoSecretText(rule.site_origin, '授权站点来源');
    assertNoSecretText(rule.path_prefix, '授权路径前缀');
    assertNoSecretText(rule.window_title_prefix, '授权窗口标题前缀');
  }
  const payload: Record<string, unknown> = {
    command_id: args.command_id,
    expected_backend_instance_id: args.expected_backend_instance_id,
    goal_id: args.goal_id,
    expected_goal_revision: args.expected_goal_revision,
    driver_id: args.driver_id,
    scopes: args.scopes,
    allowed_targets: cleanDeliveryVerify ? [] : args.allowed_targets.map(cleanScopeRule),
    ttl_seconds: args.ttl_seconds,
  };
  if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
  if (args.driver_version) payload.driver_version = args.driver_version;
  if (cleanDeliveryVerify) payload.delivery_verify = cleanDeliveryVerify;
  return client.call<InteractionGrantOut>(FUNC_INTERACTION_GRANT, payload, signal);
}

export interface InteractionRevokeParams {
  command_id: string;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  goal_id: string;
  grant_id: string;
  reason?: string;
}

export function revokeInteraction(
  client: TedaWebClient,
  args: InteractionRevokeParams,
  signal?: AbortSignal,
): Promise<InteractionGrantOut> {
  assertNoSecretText(args.reason, '撤权说明');
  const payload: Record<string, unknown> = {
    command_id: args.command_id,
    expected_backend_instance_id: args.expected_backend_instance_id,
    goal_id: args.goal_id,
    grant_id: args.grant_id,
  };
  if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
  if (args.reason?.trim()) payload.reason = args.reason.trim();
  return client.call<InteractionGrantOut>(FUNC_INTERACTION_REVOKE, payload, signal);
}

export interface InteractionProposeParams {
  command_id: string;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  goal_id: string;
  expected_goal_revision: number;
  run_id?: string;
  step_id?: string;
  driver_id: string;
  driver_version: string;
  target: InteractionTargetRef;
  control?: InteractionControlRef;
  action: InteractionAction;
  params?: InteractionActionParams;
  expected: InteractionExpectedOutcome;
  ttl_seconds?: number;
  delivery_verify?: InteractionDeliveryVerifyRequest;
}

export function proposeInteraction(
  client: TedaWebClient,
  args: InteractionProposeParams,
  signal?: AbortSignal,
): Promise<InteractionProposeOut> {
  const cleanDeliveryVerify = args.delivery_verify
    ? cleanDeliveryVerifyRequest(args.delivery_verify, 'propose')
    : undefined;

  if (args.delivery_verify?.mode === 'coding_preview') {
    if (!CODING_PREVIEW_ALLOWED_ACTIONS.includes(args.action)) {
      throw new WebAPIError(
        403,
        'AccessDenied',
        '编程交付预览核验仅允许只读、核验、局部截图、定向输入或点击动作，禁止站内导航或外部跳转。',
        false,
      );
    }
    if (args.target.kind !== 'site') {
      throw new WebAPIError(
        400,
        'InvalidArgument',
        '编程交付预览核验仅支持 site 站点目标。',
        false,
      );
    }
    if (args.target.url?.trim() || args.target.site_origin?.trim()) {
      throw new WebAPIError(
        403,
        'AccessDenied',
        '编程交付预览地址由服务端从冻结独立副本派生，端上禁止传入用户 URL 或站点来源冒充交付。',
        false,
      );
    }
    if ((args.action === 'input' || args.action === 'click') && isDisallowedCodingPreviewControl(args.control)) {
      throw new WebAPIError(
        403,
        'AccessDenied',
        '编程交付预览禁止点击外链或触发提交/发送类控件。',
        false,
      );
    }
  } else if (args.delivery_verify?.mode === 'presales_practice') {
    if (args.action !== 'input') {
      throw new WebAPIError(
        403,
        'AccessDenied',
        '客服草稿填入练习窗口仅允许定向输入（input），严禁发送或点击其他控件。',
        false,
      );
    }
    if (args.target.kind !== 'window') {
      throw new WebAPIError(
        400,
        'InvalidArgument',
        '客服草稿仅允许填入已授权的本地练习窗口（window）。',
        false,
      );
    }
    if (!args.control?.control_id?.trim()) {
      throw new WebAPIError(
        400,
        'InvalidArgument',
        '填入练习窗口必须指定明确的输入控件 control_id。',
        false,
      );
    }
    if (args.params?.text !== undefined && args.params.text !== '') {
      throw new WebAPIError(
        400,
        'InvalidArgument',
        '客服草稿正文只能由服务端从获准单店有效草稿提取，前端禁止注入输入正文。',
        false,
      );
    }
    if ((args.expected.assertions ?? []).some((a) => a.kind.toLowerCase().includes('text'))) {
      throw new WebAPIError(
        400,
        'InvalidArgument',
        '客服练习窗口提案禁止注入文本断言，防止草稿正文泄漏或内容伪造。',
        false,
      );
    }
  }

  assertNoSecretText(args.target.site_origin, '站点来源');
  assertNoSecretText(args.target.url, '目标地址');
  assertNoSecretText(args.target.window_title, '窗口标题');
  assertNoSecretText(args.expected.summary, '预期影响说明');
  for (const a of args.expected.assertions ?? []) {
    assertNoSecretText(a.expected_value, '预期断言值');
  }

  const cleanControl = cleanControlRef(args.control);
  const cleanParams = cleanActionParams(args.action, args.params);
  const cleanExpected: Record<string, unknown> = {
    summary: args.expected.summary.trim(),
  };
  const validAssertions = (args.expected.assertions ?? [])
    .filter((a) => a.kind.trim() && a.expected_value.trim())
    .map((a) => {
      const row: Record<string, unknown> = {
        kind: a.kind.trim(),
        expected_value: a.expected_value.trim(),
      };
      if (a.id?.trim()) row.id = a.id.trim();
      if (a.control_id?.trim()) row.control_id = a.control_id.trim();
      return row;
    });
  if (validAssertions.length > 0 && args.delivery_verify?.mode !== 'presales_practice') {
    cleanExpected.assertions = validAssertions;
  }

  const sanitizedTarget =
    args.delivery_verify?.mode === 'coding_preview'
      ? {
          kind: 'site' as const,
          context_id: args.target.context_id,
          observation_ref: args.target.observation_ref,
        }
      : args.target;

  const payload: Record<string, unknown> = {
    command_id: args.command_id,
    expected_backend_instance_id: args.expected_backend_instance_id,
    goal_id: args.goal_id,
    expected_goal_revision: args.expected_goal_revision,
    driver_id: args.driver_id,
    driver_version: args.driver_version,
    target: cleanTargetRef(sanitizedTarget),
    action: args.action,
    expected: cleanExpected,
  };
  if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
  if (args.run_id?.trim()) payload.run_id = args.run_id.trim();
  if (args.step_id?.trim()) payload.step_id = args.step_id.trim();
  if (cleanControl) payload.control = cleanControl;
  if (cleanParams) payload.params = cleanParams;
  if (args.ttl_seconds && args.ttl_seconds > 0) payload.ttl_seconds = args.ttl_seconds;
  if (cleanDeliveryVerify) payload.delivery_verify = cleanDeliveryVerify;

  return client.call<InteractionProposeOut>(FUNC_INTERACTION_PROPOSE, payload, signal);
}

export interface InteractionApproveParams {
  command_id: string;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  goal_id: string;
  proposal_id: string;
  expected_goal_revision: number;
  presentation_digest: string;
  reason?: string;
}

export function approveInteraction(
  client: TedaWebClient,
  args: InteractionApproveParams,
  signal?: AbortSignal,
): Promise<InteractionDecisionOut> {
  assertNoSecretText(args.reason, '审批说明');
  const payload: Record<string, unknown> = {
    command_id: args.command_id,
    expected_backend_instance_id: args.expected_backend_instance_id,
    goal_id: args.goal_id,
    proposal_id: args.proposal_id,
    expected_goal_revision: args.expected_goal_revision,
    presentation_digest: args.presentation_digest,
  };
  if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
  if (args.reason?.trim()) payload.reason = args.reason.trim();
  return client.call<InteractionDecisionOut>(FUNC_INTERACTION_APPROVE, payload, signal);
}

export interface InteractionRejectParams {
  command_id: string;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  goal_id: string;
  proposal_id: string;
  reason?: string;
}

export function rejectInteraction(
  client: TedaWebClient,
  args: InteractionRejectParams,
  signal?: AbortSignal,
): Promise<InteractionDecisionOut> {
  assertNoSecretText(args.reason, '拒绝说明');
  const payload: Record<string, unknown> = {
    command_id: args.command_id,
    expected_backend_instance_id: args.expected_backend_instance_id,
    goal_id: args.goal_id,
    proposal_id: args.proposal_id,
  };
  if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
  if (args.reason?.trim()) payload.reason = args.reason.trim();
  return client.call<InteractionDecisionOut>(FUNC_INTERACTION_REJECT, payload, signal);
}

export interface InteractionStopParams {
  command_id: string;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  goal_id: string;
  proposal_id?: string;
  reason?: string;
}

export function stopInteraction(
  client: TedaWebClient,
  args: InteractionStopParams,
  signal?: AbortSignal,
): Promise<InteractionStopOut> {
  assertNoSecretText(args.reason, '停止说明');
  const payload: Record<string, unknown> = {
    command_id: args.command_id,
    expected_backend_instance_id: args.expected_backend_instance_id,
    goal_id: args.goal_id,
  };
  if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
  if (args.proposal_id) payload.proposal_id = args.proposal_id;
  if (args.reason?.trim()) payload.reason = args.reason.trim();
  return client.call<InteractionStopOut>(FUNC_INTERACTION_STOP, payload, signal);
}

export interface InteractionReconcileParams {
  command_id: string;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  goal_id: string;
  receipt_id: string;
}

export function reconcileInteraction(
  client: TedaWebClient,
  args: InteractionReconcileParams,
  signal?: AbortSignal,
): Promise<InteractionReconcileOut> {
  const payload: Record<string, unknown> = {
    command_id: args.command_id,
    expected_backend_instance_id: args.expected_backend_instance_id,
    goal_id: args.goal_id,
    receipt_id: args.receipt_id,
  };
  if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
  return client.call<InteractionReconcileOut>(FUNC_INTERACTION_RECONCILE, payload, signal);
}

export interface InteractionEvidenceParams {
  expected_workspace_id?: string;
  goal_id: string;
  evidence_id: string;
}

export function readInteractionEvidence(
  client: TedaWebClient,
  args: InteractionEvidenceParams,
  signal?: AbortSignal,
): Promise<InteractionEvidenceOut> {
  const payload: Record<string, unknown> = {
    goal_id: args.goal_id,
    evidence_id: args.evidence_id,
  };
  if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
  return client.call<InteractionEvidenceOut>(FUNC_INTERACTION_EVIDENCE, payload, signal);
}
