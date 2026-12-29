import { PROFESSION_APPLY, PROFESSION_READ, validateReply, type ProfessionArgs, type ProfessionOut } from '../professions/protocol';
import type { ChatSendArgs, ExperienceListOut, ExperienceMutationOut, GoalsPlanResumeOut, GoalsRouteArgs, GoalsRouteOut, GoalConversationBinding, GoalConversationSendArgs, GoalConversationOut, L4OverviewArgs, L4OverviewOut } from './types';
import type {
  ArtifactReadBinding,
  ArtifactsGetOut,
  BoardDimensions,
  BoardOut,
  CapabilitiesOut,
  ChatOut,
  GoalsPreviewOut,
  GoalStartDraft,
  GoalReviewRequest,
  PresalesCurrentArgs,
  PresalesCurrentOut,
  PresalesDemandArgs,
  PresalesPreflightArgs,
  PresalesPreflightOut,
  PresalesPublishArgs,
  PresalesPublishOut,
  PresalesQuoteArgs,
  InteractiveResourceRef,
  InteractiveResourceOut,
  PresalesQuoteOut,
  PresalesRevokeArgs,
  PresalesRevokeOut,
  PresalesSelectArgs,
  PresalesSelectOut,
  PresalesStatusArgs,
  PresalesStatusOut,
  RetryWorkspaceOptionsOut,
  TaskDeliveryPreviewListOut,
  TaskDeliveryPreviewReadOut,
  TaskDeliveryRetestOut,
  TaskCandidateDeliveryOut,
  TaskDetailOut,
  TasksEventsOut,
  TasksListOut,
  TasksRetryArgs,
  TasksSteerCancelArgs,
  TasksSteerConfirmArgs,
  TasksSteerEditArgs,
  TasksSteerPreviewArgs,
  TasksSteerPreviewOut,
  TasksSteerReviewArgs,
  UIErrorResponse,
  WebHandoffOut,
  WebLogoutOut,
  WebManagedPreflightArgs,
  WebManagedPreflightOut,
  WebManagedPrepareArgs,
  WebManagedPrepareOut,
  WebSessionOut,
  WebProjectCreateRequest,
  WebProjectCreated,
  WebProjectCreationStatusOut,
  WebProjectRouteAdvice,
} from './types';
import type { GoalsStartArgs, GoalsStartOut } from '../goalStart/types';
import { PRESALES_OPENING_MEDIA_TYPE, readPresalesOpening } from './presalesOpening';
import type { PresalesOpening, PresalesOpeningRequest } from './presalesOpening';
import type { DataDisplayReadArgs, DataDisplayReadOut } from '../dataDisplay/protocol';
import { MANAGERS_READ, parseManagersReply } from '../managers/protocol';
import type { ManagersReadArgs, ManagersReadOut } from '../managers/protocol';

export class WebAPIError extends Error {
  readonly status: number;
  readonly code: string;
  readonly retryable: boolean;
  readonly requestId?: string;

  constructor(status: number, code: string, message: string, retryable = false, requestId?: string) {
    super(message);
    this.name = 'WebAPIError';
    this.status = status;
    this.code = code;
    this.retryable = retryable;
    this.requestId = requestId;
  }
}

export function allowsDataDisplay(caps: CapabilitiesOut | null | undefined, instance: string, workspace: string | undefined) {
  return Boolean(instance && workspace && caps?.instance_id === instance && caps.workspace?.workspace_id === workspace &&
    Array.isArray(caps.functions) && caps.functions.includes('ui.data_display.read') &&
    !caps.unavailable?.some(item => item.func_name === 'ui.data_display.read'));
}

export function allowsManagers(caps: CapabilitiesOut | null | undefined, instance: string, workspace: string | undefined) {
  return Boolean(instance && workspace && caps?.instance_id === instance && caps.workspace?.workspace_id === workspace &&
    Array.isArray(caps.functions) && caps.functions.includes(MANAGERS_READ) &&
    !caps.unavailable?.some(item => item.func_name === MANAGERS_READ));
}

export function normalizeProblemCode(code: string): string {
  return code.replace(/[^a-zA-Z0-9]/g, '').toLowerCase();
}

export function isAuthExpiredError(err: unknown): boolean {
  if (!(err instanceof WebAPIError)) {
    return false;
  }
  const normalized = normalizeProblemCode(err.code);
  return (
    err.status === 401 ||
    normalized === 'unauthenticated' ||
    normalized === 'sessionexpired' ||
    normalized === 'csrfinvalid' ||
    normalized === 'backendchanged'
  );
}

/** 独立副本复测是否返回“仍在后台执行、结果未裁定”的可重试状态。 */
export function isDeliveryPendingError(err: unknown): boolean {
  return err instanceof WebAPIError && normalizeProblemCode(err.code) === 'deliverypending';
}

/** 手动核对未裁定复测时服务端无可查回执：执行状态未知，不据此裁定失败或重发。 */
export function isDeliveryLookupNotFound(err: unknown): boolean {
  return err instanceof WebAPIError && normalizeProblemCode(err.code) === 'notfound';
}

/**
 * 独立副本复测结果是否未裁定：服务端 DeliveryPending、明确网络超时/中断、
 * 限流或服务端暂时不可用等无法确认是否执行的情况。
 * 仅用于提示按原绑定手动核对；绝不据此推断通过或失败，也绝不自动重发。
 */
export function isDeliveryResultUncertain(err: unknown): boolean {
  if (!(err instanceof WebAPIError)) {
    // fetch 网络层失败或连接中断：请求是否到达服务端未知。
    return true;
  }
  if (isDeliveryPendingError(err)) {
    return true;
  }
  if (isAuthExpiredError(err)) {
    return false;
  }
  if (err.status === 408 || err.status === 429 || err.status >= 500) {
    return true;
  }
  return err.retryable || normalizeProblemCode(err.code) === 'invalidresponse';
}

/** 返回独立副本复测“验收未裁定”的用户可读原因，不声称通过或失败。 */
export function describeDeliveryUncertainReason(err: unknown): string {
  if (isDeliveryPendingError(err)) {
    return '独立副本复测仍在后台执行，尚未产生最终结论。';
  }
  if (err instanceof WebAPIError) {
    if (err.status === 408 || err.status === 504) {
      return '请求等待超时，服务端执行结果未确认。';
    }
    if (err.status === 429) {
      return '请求被限流，服务端执行结果未确认。';
    }
    if (err.status >= 500) {
      return '服务端暂时不可用，执行结果未确认。';
    }
    if (normalizeProblemCode(err.code) === 'invalidresponse') {
      return '服务端响应无法解析，执行结果未确认。';
    }
    return '请求未取得确定回执，执行结果未确认。';
  }
  return '网络连接中断或超时，执行结果未确认。';
}

/** 从 patch/<cand> 或 report/<cand> 引用中取出候选标识；不合法引用返回空串。 */
export function artifactCandidateFromRef(ref: string): string {
  const trimmed = ref.trim();
  const idx = trimmed.indexOf('/');
  return idx >= 0 ? trimmed.slice(idx + 1).trim() : '';
}

/**
 * 构造读取产物的预期绑定：优先使用产物条目自身登记的候选与摘要，其次回退到任务详情中的
 * 当前运行、编程流程补丁摘要与验收器摘要。只传递摘要，不传递任何宿主路径。
 */
export function buildArtifactReadBinding(input: {
  ref: string;
  candidate_id?: string;
  patch_digest?: string;
  verifier_digest?: string;
  expectedRun?: string;
  expectedPatchDigest?: string;
  expectedVerifierDigest?: string;
}): ArtifactReadBinding {
  const binding: ArtifactReadBinding = {};
  const run = (input.expectedRun ?? '').trim();
  const candidate = (input.candidate_id || artifactCandidateFromRef(input.ref)).trim();
  const patch = (input.patch_digest || input.expectedPatchDigest || '').trim();
  const verifier = (input.verifier_digest || input.expectedVerifierDigest || '').trim();
  if (run) binding.expected_run = run;
  if (candidate) binding.expected_candidate_id = candidate;
  if (patch) binding.expected_patch_digest = patch;
  if (verifier) binding.expected_verifier_digest = verifier;
  return binding;
}

function artifactBindingProblem(message: string): WebAPIError {
  return new WebAPIError(409, 'ArtifactBindingMismatch', message, false);
}

function assertArtifactPageBound(
  page: ArtifactsGetOut,
  args: { task_id: string; ref: string },
  binding: ArtifactReadBinding,
): void {
  if (page.task_id !== args.task_id || page.ref !== args.ref) {
    throw artifactBindingProblem('产物页与请求的任务或引用不一致，已拒绝读取。');
  }
  const bound = page.binding;
  if (!bound) {
    // 旧后台未返回绑定摘要：调用方必须按“未核实”展示，绝不能声称已核对。
    return;
  }
  if (bound.task_id !== args.task_id || bound.ref !== args.ref) {
    throw artifactBindingProblem('产物绑定与请求的任务或引用不一致，已拒绝读取。');
  }
  if (!bound.current_run) {
    throw artifactBindingProblem('产物属于旧运行或已过期，已拒绝读取。');
  }
  if (!bound.verified) {
    throw artifactBindingProblem('后端未确认产物实际内容与冻结候选一致，已拒绝读取。');
  }
  if (binding.expected_run && bound.run !== binding.expected_run) {
    throw artifactBindingProblem('产物运行与当前任务运行不一致，已拒绝读取。');
  }
  if (binding.expected_candidate_id && bound.candidate_id !== binding.expected_candidate_id) {
    throw artifactBindingProblem('产物候选与当前运行冻结候选不一致，已拒绝读取。');
  }
  if (binding.expected_patch_digest && bound.patch_digest !== binding.expected_patch_digest) {
    throw artifactBindingProblem('产物补丁摘要与当前冻结候选不一致，已拒绝读取。');
  }
  if (
    binding.expected_verifier_digest &&
    bound.verifier_digest !== binding.expected_verifier_digest
  ) {
    throw artifactBindingProblem('产物验收器摘要与当前任务登记不一致，已拒绝读取。');
  }
  if (binding.expected_run && page.run && page.run !== binding.expected_run) {
    throw artifactBindingProblem('产物页运行与当前任务运行不一致，已拒绝读取。');
  }
  if (binding.expected_candidate_id && page.candidate_id && page.candidate_id !== binding.expected_candidate_id) {
    throw artifactBindingProblem('产物页候选与当前冻结候选不一致，已拒绝读取。');
  }
  if (binding.expected_patch_digest && page.patch_digest && page.patch_digest !== binding.expected_patch_digest) {
    throw artifactBindingProblem('产物页补丁摘要与当前冻结候选不一致，已拒绝读取。');
  }
  if (
    binding.expected_verifier_digest &&
    page.verifier_digest &&
    page.verifier_digest !== binding.expected_verifier_digest
  ) {
    throw artifactBindingProblem('产物页验收器摘要与当前任务登记不一致，已拒绝读取。');
  }
}

let reqSeq = 0;

export function nextRequestId(prefix = 'web'): string {
  reqSeq += 1;
  const rand =
    typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
      ? crypto.randomUUID().slice(0, 8)
      : Math.random().toString(36).slice(2, 10);
  return `${prefix}-${Date.now().toString(36)}-${reqSeq}-${rand}`;
}

export function nextCommandId(prefix = 'cmd'): string {
  return nextRequestId(prefix);
}

export type WebProjectDraftEntry = 'board' | 'board_no_goal' | 'board_pending';
export type WebProjectDraftOp = 'read' | 'upsert' | 'delete' | 'freeze' | 'restore' | 'release' | 'consume' |
  'arm_send' | 'send_status' | 'retry_send';

export interface WebProjectDraftRequest {
  instance_id: string;
  workspace_id: string;
  tab_locator: string;
  entry: WebProjectDraftEntry;
  advisor_id: string;
  goal_id: string;
  goal_revision: number;
  op: WebProjectDraftOp;
  command_id?: string;
  edit_version?: number;
  text?: string;
  initial_goal_id?: string;
  initial_goal_revision?: number;
  target_goal_id?: string;
  target_goal_revision?: number;
  route_ref?: string;
  chat_send?: Record<string, unknown>;
}

export interface WebProjectDraftQuestion {
  action: 'ask_user';
  question_id: string;
  prompt: string;
  options: { id: string; label: string; description?: string }[];
}

export interface WebProjectDraftOut {
  instance_id: string;
  workspace_id: string;
  entry: WebProjectDraftEntry;
  advisor_id: string;
  goal_id: string;
  goal_revision: number;
  state: 'draft' | 'empty';
  has_draft: boolean;
  text?: string;
  edit_version: number;
  updated_at?: string;
  expires_at?: string;
  command_id?: string;
  route_window_id?: string;
  question?: WebProjectDraftQuestion;
  send?: WebProjectDraftSendOut;
}

export interface WebProjectDraftSendOut {
  command_id: string;
  goal_id?: string;
  goal_revision?: number;
  state: 'unknown' | 'accepted' | 'retryable';
  retryable?: boolean;
}

export interface PreparedChatSend {
  funcArgs: ChatSendArgs & {
    api_version: string;
    request_id: string;
    expected_backend_instance_id: string;
    recovery_retry?: true;
  };
  routeRef?: string;
}

export interface WebClientOptions {
  fetchImpl?: typeof fetch;
  projectBinding?: { instance_id: string; workspace_id: string; allowManagedHandoff?: boolean };
  onSessionExpired?: (reason?: string, err?: WebAPIError) => void;
}

/**
 * TEDA 网页受限会话客户端。
 * 严格同源（credentials: 'same-origin'），会话由 HttpOnly Cookie 维护，
 * CSRF 与 instance_id 仅存内存，严禁写入 localStorage/sessionStorage/URL。
 * 写入操作（board.apply / chat.send / chat.cancel / tasks.respond）绝不自动重发。
 */
export class TedaWebClient {
  private csrf = '';
  private instanceId = '';
  private expiresAt = '';
  private personPort = '';
  private dataDisplaySession = '';
  private previousManagedInstanceId = '';
  private handoffRequest?: { csrf: string; instanceId: string; staleRead?: WebAPIError };
  private readonly fetchImpl: typeof fetch;
  private readonly projectBinding: WebClientOptions['projectBinding'];
  private readonly onSessionExpired?: (reason?: string, err?: WebAPIError) => void;
  private readonly sessionExpiredListeners = new Set<(reason?: string, err?: WebAPIError) => void>();

  constructor(options: WebClientOptions = {}) {
    this.fetchImpl = options.fetchImpl ?? ((input, init) => fetch(input, init));
    this.projectBinding = options.projectBinding;
    this.onSessionExpired = options.onSessionExpired;
  }

  subscribeSessionExpired(listener: (reason?: string, err?: WebAPIError) => void): () => void {
    this.sessionExpiredListeners.add(listener);
    return () => {
      this.sessionExpiredListeners.delete(listener);
    };
  }

  private notifySessionExpired(reason?: string, err?: WebAPIError): void {
    this.onSessionExpired?.(reason, err);
    for (const listener of this.sessionExpiredListeners) {
      listener(reason, err);
    }
  }

  getSessionMeta(): WebSessionOut | null {
    if (!this.csrf || !this.instanceId) {
      return null;
    }
    const meta: WebSessionOut = {
      csrf: this.csrf,
      instance_id: this.instanceId,
      expires_at: this.expiresAt,
    };
    if (this.personPort) meta.person_port = this.personPort;
    return meta;
  }

  isManagedSessionTransition(previousInstanceId: string, nextInstanceId: string): boolean {
    return Boolean(previousInstanceId && previousInstanceId !== nextInstanceId &&
      this.previousManagedInstanceId === previousInstanceId && this.instanceId === nextInstanceId);
  }

  clearSession(): void {
    this.previousManagedInstanceId = '';
    this.csrf = '';
    this.instanceId = '';
    this.expiresAt = '';
    this.personPort = '';
    this.dataDisplaySession = '';
  }

  invalidateForBackendChanged(message = '检测到后台实例已更换，旧页面已停止提交，请重新加载页面。'): void {
    this.clearSession();
    this.notifySessionExpired(message, new WebAPIError(409, 'BackendChanged', message, false));
  }

  private setSession(out: WebSessionOut): void {
    if (out.instance_id !== this.instanceId) {
      this.personPort = '';
    }
    this.previousManagedInstanceId = '';
    this.dataDisplaySession = '';
    this.csrf = out.csrf;
    this.instanceId = out.instance_id;
    this.expiresAt = out.expires_at;
    this.personPort = typeof out.person_port === 'string' ? out.person_port : '';
  }

  private async postJSON<T>(
    path: string,
    body: Record<string, unknown>,
    options: {
      requireCsrf?: boolean;
      signal?: AbortSignal;
      uiRevision?: boolean;
      rejectRedirect?: boolean;
      routeRef?: string;
      presalesOpening?: PresalesOpeningRequest;
    } = {},
  ): Promise<T> {
    options.signal?.throwIfAborted();
    const csrf = this.csrf;
    const instanceId = this.instanceId;
    const headers: Record<string, string> = {
      'Content-Type': 'application/json',
    };
    if (options.requireCsrf) {
      headers['X-TEDA-CSRF'] = csrf;
    }
    if (options.routeRef) {
      headers['X-TEDA-Route-Ref'] = options.routeRef;
    }
    if (options.uiRevision) {
      headers['Teda-UI-Revision'] = '2';
    }
    if (options.presalesOpening) {
      headers.Accept = PRESALES_OPENING_MEDIA_TYPE;
    }

    const res = await this.fetchImpl(path, {
      method: 'POST',
      credentials: 'same-origin',
      ...(options.rejectRedirect ? { redirect: 'error' } : {}),
      headers,
      body: JSON.stringify(body),
      signal: options.signal,
    });

    const checkSession = () => {
      options.signal?.throwIfAborted();
      if (csrf !== this.csrf || instanceId !== this.instanceId) {
        throw new DOMException('后台会话已切换', 'AbortError');
      }
    };
    if (res.ok && options.presalesOpening &&
        res.headers.get('Content-Type')?.split(';')[0].trim().toLowerCase() === PRESALES_OPENING_MEDIA_TYPE) {
      const terminal = await readPresalesOpening(res.body, options.presalesOpening, checkSession);
      checkSession();
      if (terminal.type === 'result') return terminal.result as T;
      const problem = terminal.error.error;
      const apiErr = new WebAPIError(0, problem.code, problem.message, problem.retryable, terminal.error.request_id);
      if (isAuthExpiredError(apiErr)) {
        this.clearSession();
        this.notifySessionExpired(apiErr.message, apiErr);
      }
      throw apiErr;
    }
    const text = await res.text();
    checkSession();
    let parsed: unknown = null;
    if (text.trim().length > 0) {
      try {
        parsed = JSON.parse(text);
      } catch {
        if (!res.ok) {
          throw new WebAPIError(res.status, 'INVALID_RESPONSE', `服务端返回非 JSON 响应 (${res.status})`);
        }
        throw new WebAPIError(res.status, 'INVALID_RESPONSE', '服务端返回无法解析的 JSON');
      }
    }

    if (!res.ok) {
      const errResp = (parsed ?? {}) as UIErrorResponse;
      const code = errResp.error?.code ?? (res.status === 401 ? 'UNAUTHENTICATED' : 'HTTP_ERROR');
      const message = errResp.error?.message ?? `请求失败 (${res.status})`;
      const retryable = Boolean(errResp.error?.retryable);
      const apiErr = new WebAPIError(res.status, code, message, retryable, errResp.request_id);
      const handoff = this.handoffRequest;
      if (path === '/web/api' && res.status === 409 && normalizeProblemCode(code) === 'backendchanged' &&
          res.headers.get('Teda-Web-Stale-Read') === '1' && handoff?.csrf === csrf && handoff.instanceId === instanceId) {
        handoff.staleRead ??= apiErr;
        throw new DOMException('交接过程中旧读请求已失效', 'AbortError');
      }
      if (isAuthExpiredError(apiErr)) {
        this.clearSession();
        this.notifySessionExpired(apiErr.message, apiErr);
      }
      throw apiErr;
    }

    const binding = this.projectBinding;
    if (binding && path === '/web/api') {
      const result = parsed as {
        instance_id?: string;
        workspace?: { workspace_id?: string };
      } | null;
      const workspace = result?.workspace;
      if (
        result?.instance_id !== (instanceId || binding.instance_id) ||
        ((workspace !== undefined || body.func_name === 'ui.capabilities.get') &&
          workspace?.workspace_id !== binding.workspace_id)
      ) {
        this.rejectProjectBinding();
      }
    }
    if (binding && path === '/web/session') {
      const out = parsed as WebSessionOut | null;
      if (!this.matchesProjectSession(out) || (csrf && (out.csrf !== csrf || out.instance_id !== instanceId))) {
        this.rejectProjectBinding();
      }
    }
    if (binding && (path === '/web/managed/preflight' || path === '/web/managed/prepare')) {
      const out = parsed as WebManagedPrepareOut | null;
      if (out?.workspace_id !== binding.workspace_id ||
          (path === '/web/managed/prepare' && (!out.plan_digest || out.plan_digest !== body.plan_digest))) {
        this.rejectProjectBinding();
      }
    }
    return parsed as T;
  }

  private rejectProjectBinding(): never {
    const message = '工程或后台实例已更换，请重新加载总看板。';
    this.invalidateForBackendChanged(message);
    throw new WebAPIError(409, 'BackendChanged', message);
  }

  private matchesProjectSession(out: WebSessionOut | null): out is WebSessionOut {
    const binding = this.projectBinding;
    if (!binding || !out?.csrf || !out.expires_at || !out.instance_id) return false;
    const hint = out.handoff;
    if ((hint?.workspace_id && hint.workspace_id !== binding.workspace_id) ||
        (hint?.target_instance_id && (hint.workspace_id !== binding.workspace_id || !hint.config_revision))) return false;
    if (out.instance_id === binding.instance_id) return hint?.state !== 'active';
    return Boolean(binding.allowManagedHandoff && hint?.state === 'active' &&
      hint.workspace_id === binding.workspace_id && hint.target_instance_id === out.instance_id && hint.config_revision);
  }

  private checkProjectSession(session: WebSessionOut, workspaceId: string): void {
    if (!this.csrf || this.csrf !== session.csrf || this.instanceId !== session.instance_id ||
        !workspaceId || (this.projectBinding && this.projectBinding.workspace_id !== workspaceId)) {
      throw new WebAPIError(409, 'BackendChanged', '工程会话已变化，请重新加载后核对。');
    }
  }

  private async fetchWebAttachment(
    path: string, body: Record<string, unknown>, workspaceId: string, scopeLabel: string,
    fallbackName: string, fileNameHeader: string | undefined, signal?: AbortSignal,
  ): Promise<{ file: File; response: Response; session: WebSessionOut }> {
    signal?.throwIfAborted();
    const session = this.getSessionMeta();
    if (!session) throw new WebAPIError(401, 'Unauthenticated', '请重新建立工程会话。');
    this.checkProjectSession(session, workspaceId);
    const response = await this.fetchImpl(path, {
      method: 'POST', credentials: 'same-origin', redirect: 'error', signal,
      headers: { 'Content-Type': 'application/json', 'X-TEDA-CSRF': session.csrf, 'Teda-UI-Revision': '2' },
      body: JSON.stringify({ ...body, instance_id: session.instance_id, workspace_id: workspaceId }),
    });
    signal?.throwIfAborted();
    this.checkProjectSession(session, workspaceId);
    if (!response.ok) {
      const problem = await response.json().catch(error => {
        if (error instanceof SyntaxError) return {};
        throw error;
      }) as UIErrorResponse;
      signal?.throwIfAborted();
      this.checkProjectSession(session, workspaceId);
      const error = new WebAPIError(response.status, problem.error?.code ?? 'HTTP_ERROR', problem.error?.message ?? '文件读取失败。');
      if (isAuthExpiredError(error)) { this.clearSession(); this.notifySessionExpired(error.message, error); }
      throw error;
    }
    if (response.headers.get('X-TEDA-Instance-ID') !== session.instance_id ||
        response.headers.get('X-TEDA-Workspace-ID') !== workspaceId) {
      this.invalidateForBackendChanged(scopeLabel + '与当前工程不一致。');
      throw new WebAPIError(409, 'BackendChanged', scopeLabel + '与当前工程不一致。');
    }
    const blob = await response.blob();
    signal?.throwIfAborted();
    this.checkProjectSession(session, workspaceId);
    const name = (fileNameHeader ? response.headers.get(fileNameHeader) : '') || fallbackName;
    return { file: new File([blob], name, { type: blob.type }), response, session };
  }

  async resource(workspaceId: string, action: 'read', target: string, signal?: AbortSignal): Promise<File>;
  async resource(workspaceId: string, action: 'open' | 'browser', target: string, signal?: AbortSignal): Promise<void>;
  async resource(workspaceId: string, action: 'read' | 'open' | 'browser', target: string, signal?: AbortSignal): Promise<File | void> {
    signal?.throwIfAborted();
    const session = this.getSessionMeta();
    if (!session) throw new WebAPIError(401, 'Unauthenticated', '请重新建立工程会话。');
    this.checkProjectSession(session, workspaceId);
    const body = { instance_id: session.instance_id, workspace_id: workspaceId, action, target };
    if (action !== 'read') {
      const result = await this.postJSON<{ instance_id: string; workspace_id: string; opened: boolean }>('/web/resource', body,
        { requireCsrf: true, uiRevision: true, rejectRedirect: true, signal });
      this.checkProjectSession(session, workspaceId);
      if (result.instance_id !== session.instance_id || result.workspace_id !== workspaceId || result.opened !== true) {
        throw new WebAPIError(409, 'BackendChanged', '资源操作回执与当前工程不一致。');
      }
      return;
    }
    const fallback = target.replace(/:\d+(?::\d+)?$/, '').split(/[\\/]/).pop() || 'download';
    const { file } = await this.fetchWebAttachment('/web/resource', { action, target }, workspaceId, '文件来源', fallback, undefined, signal);
    return file;
  }

  async createProject(
    session: WebSessionOut,
    workspaceId: string,
    request: WebProjectCreateRequest,
    signal?: AbortSignal,
    routeRef?: string,
  ): Promise<WebProjectCreated> {
    this.checkProjectSession(session, workspaceId);
    const out = await this.postJSON<WebProjectCreated>('/web/create', {
      instance_id: session.instance_id,
      workspace_id: workspaceId,
      ...request,
    }, { requireCsrf: true, rejectRedirect: true, signal, routeRef });
    if (out?.instance_id !== session.instance_id || out.workspace_id !== workspaceId) {
      throw new WebAPIError(409, 'BackendChanged', '工程创建回执与创建入口不符。');
    }
    return out;
  }

  async creationStatus(
    session: WebSessionOut,
    workspaceId: string,
    commandId?: string,
    signal?: AbortSignal,
  ): Promise<WebProjectCreationStatusOut> {
    this.checkProjectSession(session, workspaceId);
    const out = await this.postJSON<WebProjectCreationStatusOut>('/web/create/status', {
      instance_id: session.instance_id,
      workspace_id: workspaceId,
      ...(commandId ? { command_id: commandId } : {}),
    }, { requireCsrf: true, rejectRedirect: true, signal });
    if (out?.instance_id !== session.instance_id || out.workspace_id !== workspaceId || !Array.isArray(out.creations)) {
      throw new WebAPIError(409, 'BackendChanged', '创建状态回执与创建入口不符。');
    }
    return out;
  }

  async resumeCreation(
    session: WebSessionOut,
    workspaceId: string,
    commandId: string,
    signal?: AbortSignal,
  ): Promise<WebProjectCreated> {
    this.checkProjectSession(session, workspaceId);
    const out = await this.postJSON<WebProjectCreated>('/web/create/resume', {
      instance_id: session.instance_id, workspace_id: workspaceId, command_id: commandId,
    }, { requireCsrf: true, rejectRedirect: true, signal });
    if (out?.instance_id !== session.instance_id || out.workspace_id !== workspaceId) {
      throw new WebAPIError(409, 'BackendChanged', '工程创建回执与创建入口不符。');
    }
    return out;
  }

  async projectDraft(
    session: WebSessionOut,
    workspaceId: string,
    request: Omit<WebProjectDraftRequest, 'instance_id' | 'workspace_id'>,
    signal?: AbortSignal,
  ): Promise<WebProjectDraftOut> {
    this.checkProjectSession(session, workspaceId);
    const body: WebProjectDraftRequest = {
      instance_id: session.instance_id, workspace_id: workspaceId, ...request,
    };
    const payload: Record<string, unknown> = { ...body };
    const out = await this.postJSON<WebProjectDraftOut>('/web/draft', payload, {
      requireCsrf: true, rejectRedirect: true, signal,
    });
    this.checkProjectSession(session, workspaceId);
    const validText = out?.text === undefined || (typeof out.text === 'string' && new TextEncoder().encode(out.text).length <= 32 * 1024);
    const validQuestion = (value: unknown) => {
      if (!value || typeof value !== 'object') return false;
      const item = value as Record<string, unknown>;
      return item.action === 'ask_user' && typeof item.question_id === 'string' && item.question_id.length > 0 &&
        item.question_id.length <= 128 && typeof item.prompt === 'string' && item.prompt.length > 0 &&
        item.prompt.length <= 4096 && Array.isArray(item.options) && item.options.length <= 32 &&
        item.options.every(option => option && typeof option === 'object' &&
          typeof (option as Record<string, unknown>).id === 'string' &&
          ((option as Record<string, unknown>).id as string).length > 0 &&
          typeof (option as Record<string, unknown>).label === 'string' &&
          ((option as Record<string, unknown>).label as string).length > 0 &&
          ((option as Record<string, unknown>).description === undefined ||
            typeof (option as Record<string, unknown>).description === 'string'));
    };
    const outQuestion = out?.question;
    const validSend = (value: unknown) => {
      if (!value || typeof value !== 'object') return false;
      const item = value as Record<string, unknown>;
      return typeof item.command_id === 'string' && item.command_id.length > 0 &&
        (item.goal_id === undefined || typeof item.goal_id === 'string') &&
        (item.goal_revision === undefined ||
          (typeof item.goal_revision === 'number' && Number.isSafeInteger(item.goal_revision) && item.goal_revision >= 0)) &&
        (item.state === 'unknown' || item.state === 'accepted' || item.state === 'retryable') &&
        (item.retryable === undefined || typeof item.retryable === 'boolean');
    };
    const outSend = out?.send;
    if (out?.instance_id !== session.instance_id || out.workspace_id !== workspaceId ||
        out.entry !== request.entry ||
        out.advisor_id !== request.advisor_id || out.goal_id !== request.goal_id || out.goal_revision !== request.goal_revision ||
        (out.state !== 'draft' && out.state !== 'empty') || typeof out.has_draft !== 'boolean' ||
        !Number.isSafeInteger(out.edit_version) || out.edit_version < 0 || !validText ||
        (out.command_id !== undefined && (typeof out.command_id !== 'string' || !out.command_id)) ||
        (out.route_window_id !== undefined &&
          (typeof out.route_window_id !== 'string' || out.route_window_id !== request.tab_locator)) ||
        (outQuestion !== undefined && !validQuestion(outQuestion)) ||
        (outQuestion !== undefined && (request.op !== 'restore' || !out.has_draft ||
          !out.command_id || !out.route_window_id || out.goal_id !== '' || out.goal_revision !== 0)) ||
        (out.has_draft && (out.state !== 'draft' || typeof out.text !== 'string' || !out.text)) ||
        (outSend !== undefined && !validSend(outSend)) ||
        (outSend !== undefined && request.op !== 'arm_send' && request.op !== 'send_status') ||
        (outSend !== undefined && request.command_id !== undefined && outSend.command_id !== request.command_id) ||
        (outSend !== undefined && request.target_goal_id !== undefined &&
          (outSend.goal_id !== request.target_goal_id ||
            (outSend.goal_revision ?? 0) !== (request.target_goal_revision ?? 0))) ||
        (request.op === 'freeze' && out.has_draft && out.command_id !== request.command_id)) {
      throw new WebAPIError(502, 'INVALID_RESPONSE', '草稿回执与当前工程范围不一致。');
    }
    if (out.state === 'empty' && (out.has_draft || out.text !== undefined || outQuestion !== undefined)) {
      throw new WebAPIError(502, 'INVALID_RESPONSE', '草稿回执状态不一致。');
    }
    if (request.op === 'restore' && out.has_draft &&
        (!out.command_id || !out.route_window_id || !outQuestion || typeof out.text !== 'string' || !out.text)) {
      throw new WebAPIError(502, 'INVALID_RESPONSE', '恢复草稿回执缺少原路由待补答信息。');
    }
    return out;
  }

  async retryProjectDraftSend(
    session: WebSessionOut,
    workspaceId: string,
    request: Omit<WebProjectDraftRequest, 'instance_id' | 'workspace_id' | 'op'>,
    signal?: AbortSignal,
  ): Promise<ChatOut> {
    this.checkProjectSession(session, workspaceId);
    const out = await this.postJSON<ChatOut>('/web/draft', {
      instance_id: session.instance_id, workspace_id: workspaceId, op: 'retry_send', ...request,
    }, { requireCsrf: true, rejectRedirect: true, signal });
    this.checkProjectSession(session, workspaceId);
    if (!out || out.instance_id !== session.instance_id) {
      throw new WebAPIError(502, 'INVALID_RESPONSE', '原发送重试回执与当前工程范围不一致。');
    }
    return out;
  }

  async routeProject(
    session: WebSessionOut,
    workspaceId: string,
    objective: string,
    commandId: string,
    signal: AbortSignal,
  ): Promise<WebProjectRouteAdvice> {
    this.checkProjectSession(session, workspaceId);
    const out = await this.postJSON<WebProjectRouteAdvice & { instance_id: string; workspace_id: string }>('/web/route', {
      instance_id: session.instance_id, workspace_id: workspaceId, objective, command_id: commandId,
    }, { requireCsrf: true, rejectRedirect: true, signal });
    if (out?.instance_id !== session.instance_id || out.workspace_id !== workspaceId ||
        (out.action !== 'new' && out.action !== 'existing' && out.action !== 'ask') ||
        (out.action === 'existing' && typeof out.project_id !== 'string') ||
        !Number.isFinite(out.threshold) || out.threshold < 0 || out.threshold > 100 ||
        (out.confusion !== undefined && (!Number.isFinite(out.confusion) || out.confusion < 0 || out.confusion > 100)) ||
        typeof out.reason !== 'string' || typeof out.provider !== 'string' ||
        (out.model !== undefined && typeof out.model !== 'string') ||
        (out.route_ref !== undefined && (typeof out.route_ref !== 'string' || !/^[a-f0-9]{32}$/.test(out.route_ref)))) {
      throw new WebAPIError(502, 'INVALID_RESPONSE', 'L4 的项目路由回执无法核对。');
    }
    return out;
  }

  async setRouteThreshold(session: WebSessionOut, workspaceId: string, threshold: number): Promise<number> {
    this.checkProjectSession(session, workspaceId);
    const out = await this.postJSON<{ instance_id: string; workspace_id: string; threshold: number }>('/web/route-threshold', {
      instance_id: session.instance_id, workspace_id: workspaceId, threshold,
    }, { requireCsrf: true, rejectRedirect: true });
    if (out?.instance_id !== session.instance_id || out.workspace_id !== workspaceId || out.threshold !== threshold) {
      throw new WebAPIError(502, 'INVALID_RESPONSE', '无法核对追问阈值的保存结果。');
    }
    return out.threshold;
  }

  async transcribeVoice(
    session: WebSessionOut,
    workspaceId: string,
    pcm: string,
    signal?: AbortSignal,
  ): Promise<string> {
    this.checkProjectSession(session, workspaceId);
    const out = await this.postJSON<{ instance_id: string; workspace_id: string; text: string }>('/web/voice', {
      instance_id: session.instance_id,
      workspace_id: workspaceId,
      pcm_base64: pcm,
    }, { requireCsrf: true, rejectRedirect: true, signal });
    if (out?.instance_id !== session.instance_id || out.workspace_id !== workspaceId) {
      throw new WebAPIError(409, 'BackendChanged', '转写回执的工程身份不符。');
    }
    if (typeof out.text !== 'string' || !out.text.trim()) {
      throw new WebAPIError(422, 'NoSpeech', '未识别到语音，请重新录音。');
    }
    return out.text.trim();
  }

  async restoreSession(signal?: AbortSignal): Promise<WebSessionOut> {
    const out = await this.postJSON<WebSessionOut>('/web/session', {}, { signal });
    this.setSession(out);
    return out;
  }

  /**
   * 只读探测当前会话与同工程受管服务状态，不覆写本地内存会话绑定。
   */
  async probeSession(signal?: AbortSignal): Promise<WebSessionOut> {
    return this.postJSON<WebSessionOut>('/web/session', {}, { signal });
  }

  /**
   * 显式执行同用户/同工程/同配置受管交接（严格同源 + Cookie + CSRF，服务端轮换新 CSRF）。
   * 绝不传递路径、命令或任何凭据。
   */
  async handoffToManaged(
    options: { expectedInstanceId?: string; expectedConfigRevision?: string } = {},
    signal?: AbortSignal,
  ): Promise<WebHandoffOut> {
    const body: Record<string, unknown> = { action: 'switch' };
    if (options.expectedInstanceId) {
      body.expected_instance_id = options.expectedInstanceId;
    }
    if (options.expectedConfigRevision) {
      body.expected_config_revision = options.expectedConfigRevision;
    }
    return this.changeManagedSession(body, signal);
  }

  /**
   * 显式撤回受管交接并暂停自动切换，安全切回原临时本机服务（服务端轮换新 CSRF）。
   */
  async revokeManagedHandoff(signal?: AbortSignal): Promise<WebHandoffOut> {
    return this.changeManagedSession({ action: 'revoke' }, signal);
  }

  private async changeManagedSession(body: Record<string, unknown>, signal?: AbortSignal): Promise<WebHandoffOut> {
    if (this.handoffRequest) {
      throw new DOMException('已有受管交接正在处理', 'AbortError');
    }
    const handoff: NonNullable<TedaWebClient['handoffRequest']> = {
      csrf: this.csrf,
      instanceId: this.instanceId,
    };
    this.handoffRequest = handoff;
    try {
      const out = await this.postJSON<WebHandoffOut>('/web/handoff', body, { requireCsrf: true, signal });
      if (this.projectBinding && (!this.projectBinding.allowManagedHandoff || !this.matchesProjectSession(out) ||
          out.previous_instance_id !== handoff.instanceId || typeof out.switched !== 'boolean' ||
          out.switched !== (out.csrf !== handoff.csrf) || (!out.switched && out.instance_id !== handoff.instanceId) ||
          (body.action === 'revoke'
            ? (!out.revoked || out.instance_id !== this.projectBinding.instance_id || out.handoff?.state !== 'paused')
            : (out.revoked || out.handoff?.state !== 'active' ||
              (body.expected_instance_id && out.instance_id !== body.expected_instance_id) ||
              (body.expected_config_revision && out.handoff.config_revision !== body.expected_config_revision))))) {
        this.rejectProjectBinding();
      }
      if (handoff.staleRead && (!out.switched || !out.csrf || out.csrf === handoff.csrf || !out.instance_id)) {
        throw handoff.staleRead;
      }
      this.setSession(out);
      if (out.switched && out.csrf && out.csrf !== handoff.csrf) {
        this.previousManagedInstanceId = handoff.instanceId;
      }
      return out;
    } finally {
      this.handoffRequest = undefined;
      // 受管回执失败、撤回中断或取消时，仍按旧快照失效处理。成功回执已换发 CSRF。
      if (handoff.staleRead && this.csrf === handoff.csrf && this.instanceId === handoff.instanceId) {
        this.clearSession();
        this.notifySessionExpired(handoff.staleRead.message, handoff.staleRead);
      }
    }
  }

  /**
   * 零副作用只读预检：由受信宿主核对同工程受管配置、基础 Agent 候选与准备计划。
   * 绝不传路径、命令或凭据；Profile 留空时只枚举候选。
   */
  async preflightManaged(
    args: WebManagedPreflightArgs = {},
    signal?: AbortSignal,
  ): Promise<WebManagedPreflightOut> {
    return this.postJSON<WebManagedPreflightOut>(
      '/web/managed/preflight',
      args as Record<string, unknown>,
      { requireCsrf: true, signal },
    );
  }

  /**
   * 用户确认准备计划后，请求受信宿主登记并拉起同工程受管共享服务。
   * 只传枚举化档位、声明式验收断言与预检快照；准备不提交目标、不创建任务。
   */
  async prepareManaged(
    args: WebManagedPrepareArgs,
    signal?: AbortSignal,
  ): Promise<WebManagedPrepareOut> {
    return this.postJSON<WebManagedPrepareOut>(
      '/web/managed/prepare',
      { ...args },
      { requireCsrf: true, signal },
    );
  }

  async logout(signal?: AbortSignal): Promise<WebLogoutOut> {
    const out = await this.postJSON<WebLogoutOut>('/web/logout', {}, { requireCsrf: true, signal });
    if (!out?.revoked) {
      throw new WebAPIError(
        200,
        'LOGOUT_NOT_REVOKED',
        '服务端未确认撤销当前会话，请重试。',
        true,
      );
    }
    this.clearSession();
    return out;
  }

  async call<T>(
    funcName: string,
    funcArgs: Record<string, unknown> = {},
    signal?: AbortSignal,
    routeRef?: string,
    presalesOpening?: PresalesOpeningRequest,
  ): Promise<T> {
    const payload = {
      func_name: funcName,
      func_args: {
        api_version: '1',
        request_id: nextRequestId('rpc'),
        ...funcArgs,
      },
    };
    return this.postJSON<T>('/web/api', payload, {
      requireCsrf: true,
      uiRevision: true,
      signal, routeRef, presalesOpening,
    });
  }

  getL4Overview(args: L4OverviewArgs, signal?: AbortSignal): Promise<L4OverviewOut> {
    return this.call<L4OverviewOut>('ui.l4.overview', { ...args }, signal);
  }

  routeGoal(args: GoalsRouteArgs, signal?: AbortSignal): Promise<GoalsRouteOut> {
    return this.call<GoalsRouteOut>('ui.goals.route', { ...args }, signal);
  }

  sendGoalConversation(args: GoalConversationSendArgs, signal?: AbortSignal): Promise<GoalConversationOut> {
    return this.call<GoalConversationOut>('ui.goals.conversation.send', { ...args }, signal);
  }

  getGoalConversation(
    args: GoalConversationBinding & { command_id?: string; topic_id?: string; after_sequence?: number; limit?: number },
    signal?: AbortSignal,
  ): Promise<GoalConversationOut> {
    return this.call<GoalConversationOut>('ui.goals.conversation.get', { ...args }, signal);
  }

  async readDataDisplay(args: DataDisplayReadArgs, signal?: AbortSignal): Promise<DataDisplayReadOut> {
    const session = this.getSessionMeta();
    if (!session || session.instance_id !== args.instance_id || !(Date.parse(session.expires_at) > Date.now())) {
      throw new WebAPIError(409, 'BackendChanged', '数据展示的工程会话已失效。');
    }
    this.checkProjectSession(session, args.workspace_id);
    return this.call<DataDisplayReadOut>('ui.data_display.read', { ...args }, signal);
  }

  async professions(args: ProfessionArgs, signal?: AbortSignal): Promise<ProfessionOut> {
    const session = this.getSessionMeta();
    if (!session || session.instance_id !== args.expected_backend_instance_id || !(Date.parse(session.expires_at) > Date.now())) {
      throw new WebAPIError(409, 'BackendChanged', '职业包的工程会话已失效。');
    }
    this.checkProjectSession(session, args.expected_workspace_id);
    const out = await this.call<ProfessionOut>(args.action ? PROFESSION_APPLY : PROFESSION_READ, { ...args }, signal);
    this.checkProjectSession(session, args.expected_workspace_id);
    return validateReply(out, args);
  }

  async readManagers(caps: CapabilitiesOut | null, args: ManagersReadArgs, signal?: AbortSignal): Promise<ManagersReadOut> {
    const session = this.getSessionMeta();
    const { workspace_id, expected_backend_instance_id, view } = args;
    if (!session || session.instance_id !== expected_backend_instance_id || !(Date.parse(session.expires_at) > Date.now())) {
      throw new WebAPIError(409, 'BackendChanged', '管理器的工程会话已失效。');
    }
    this.checkProjectSession(session, workspace_id);
    if (!allowsManagers(caps, expected_backend_instance_id, workspace_id)) {
      throw new WebAPIError(403, 'AccessDenied', '当前工程未开放管理器的读取权限。');
    }
    const value = await this.call<unknown>(MANAGERS_READ, { workspace_id, expected_backend_instance_id, view }, signal);
    this.checkProjectSession(session, workspace_id);
    const out = parseManagersReply(value, view);
    if (!out) throw new WebAPIError(502, 'InvalidResponse', '无法识别管理器返回的数据。');
    if (out.instance_id !== expected_backend_instance_id || out.workspace_id !== workspace_id ||
        (out.view === 'bsp' && out.bsp.workspace_id !== workspace_id)) {
      throw new WebAPIError(409, 'BackendChanged', '管理器回执与当前工程或后台实例不一致。');
    }
    return out;
  }

  async getCapabilities(signal?: AbortSignal): Promise<CapabilitiesOut> {
    const out = await this.call<CapabilitiesOut>('ui.capabilities.get', {}, signal);
    this.dataDisplaySession = allowsDataDisplay(out, this.instanceId, out?.workspace?.workspace_id) ? this.csrf : '';
    return out;
  }

  getBoard(
    args: { topic_id?: string; goal_id?: string; include_closed?: boolean; suggest_suites?: boolean } = {},
    signal?: AbortSignal,
  ): Promise<BoardOut> {
    return this.call<BoardOut>('ui.board.get', args, signal);
  }

  applyBoard(args: Record<string, unknown>, signal?: AbortSignal): Promise<BoardOut> {
    return this.call<BoardOut>(
      'ui.board.apply',
      {
        expected_backend_instance_id: this.instanceId,
        ...args,
      },
      signal,
    );
  }

  /**
   * 提交待答问题答复（严格绑定冻结实例、目标/问题修订与 command_id）。
   * 网页受限通道绝不传输 secret_value，类型与运行时双重拦截。
   */
  answerBoardQuestion(
    args: {
      command_id: string;
      goal_id: string;
      expected_revision: number;
      question_id: string;
      question_revision: number;
      selected_ids?: string[];
      use_custom?: boolean;
      custom_text?: string;
      text?: string;
      skipped?: boolean;
      score_value?: number;
      score_comment?: string;
      canceled?: boolean;
      continue_presales?: boolean;
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<BoardOut> {
    const rawEntries = Object.entries(args as Record<string, unknown>);
    for (const [key, value] of rawEntries) {
      if (key.toLowerCase() === 'secret_value' && value !== undefined && value !== '') {
        return Promise.reject(
          new WebAPIError(
            403,
            'AccessDenied',
            '网页受限通道禁止提交凭据，请在本机受信宿主终端完成。',
            false,
          ),
        );
      }
    }

    const payload: Record<string, unknown> = {
      expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
      command_id: args.command_id,
      action: 'answer_question',
      goal_id: args.goal_id,
      expected_revision: args.expected_revision,
      question_id: args.question_id,
      question_revision: args.question_revision,
    };
    if (args.selected_ids !== undefined) payload.selected_ids = args.selected_ids;
    if (args.use_custom !== undefined) payload.use_custom = args.use_custom;
    if (args.custom_text !== undefined) payload.custom_text = args.custom_text;
    if (args.text !== undefined) payload.text = args.text;
    if (args.skipped !== undefined) payload.skipped = args.skipped;
    if (args.score_value !== undefined) payload.score_value = args.score_value;
    if (args.score_comment !== undefined) payload.score_comment = args.score_comment;
    if (args.canceled !== undefined) payload.canceled = args.canceled;
    if (
      args.continue_presales === true &&
      !args.canceled &&
      args.score_value === undefined &&
      args.score_comment === undefined
    ) {
      payload.continue_presales = true;
    }

    return this.call<BoardOut>('ui.board.apply', payload, signal);
  }

  /** 显式取消目标当前待答问题（与关闭弹窗分开，绝不隐式触发）。 */
  cancelBoardQuestion(
    args: {
      command_id: string;
      goal_id: string;
      expected_revision: number;
      question_id: string;
      reason?: string;
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<BoardOut> {
    const payload: Record<string, unknown> = {
      expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
      command_id: args.command_id,
      action: 'cancel_question',
      goal_id: args.goal_id,
      expected_revision: args.expected_revision,
      question_id: args.question_id,
    };
    if (args.reason) {
      payload.reason = args.reason;
    }
    return this.call<BoardOut>('ui.board.apply', payload, signal);
  }

  previewGoals(
    args: {
      draft: GoalStartDraft;
      dimensions?: BoardDimensions;
      /** B16 T62：客服套件的结构化顾客条件；仅只读校验，不查询商品、不创建目标。 */
      presales?: PresalesDemandArgs;
      review?: GoalReviewRequest;
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<GoalsPreviewOut> {
    return this.call<GoalsPreviewOut>(
      'ui.goals.preview',
      {
        expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
        draft: args.draft,
        ...(args.dimensions ? { dimensions: args.dimensions } : {}),
        ...(args.presales ? { presales: args.presales } : {}),
        ...(args.review ? { review: args.review } : {}),
      },
      signal,
    );
  }

  /**
   * 正式创建或核对持久目标并启动获授权套件执行（ui.goals.start）。
   * 严格绑定冻结的后台实例、工作空间、配置修订与幂等 command_id，绝不自动重发。
   */
  startGoal(
    args: Omit<GoalsStartArgs, 'expected_backend_instance_id'> & {
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
    onOpening?: (opening: PresalesOpening) => void,
  ): Promise<GoalsStartOut> {
    const payload = {
      ...args,
      expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
    };
    return this.call<GoalsStartOut>(
      'ui.goals.start',
      payload,
      signal,
      undefined,
      onOpening && payload.confirmed && payload.presales?.interpret_objective && payload.expected_workspace_id
        ? { args: payload, onOpening } : undefined,
    );
  }

  resumeGoalPlan(goalId: string, questionId: string, questionRevision: number, instanceId: string, signal?: AbortSignal) {
    return this.call<GoalsPlanResumeOut>('ui.goals.plan.resume', {
      expected_backend_instance_id: instanceId,
      goal_id: goalId,
      question_id: questionId,
      question_revision: questionRevision,
    }, signal);
  }

  prepareChatSend(
    args: ChatSendArgs,
    routeRef?: string,
    recoveryRetry = false,
  ): PreparedChatSend {
    const instanceId = args.expected_backend_instance_id ?? this.instanceId;
    const supportsDataDisplay = !args.plan_in_goal && !args.propose_goal && this.csrf && this.dataDisplaySession === this.csrf &&
      this.instanceId === instanceId && Date.parse(this.expiresAt) > Date.now();
    return {
      routeRef,
      funcArgs: {
        api_version: '1',
        request_id: nextRequestId('rpc'),
        ...args,
        supports_data_display: supportsDataDisplay ? true : undefined,
        expected_backend_instance_id: instanceId,
        ...(recoveryRetry ? { recovery_retry: true as const } : {}),
      },
    };
  }

  sendChatPrepared(prepared: PreparedChatSend, signal?: AbortSignal): Promise<ChatOut> {
    return this.postJSON<ChatOut>('/web/api', {
      func_name: 'ui.chat.send',
      func_args: prepared.funcArgs,
    }, {
      requireCsrf: true,
      uiRevision: true,
      signal,
      routeRef: prepared.routeRef,
    });
  }

  sendChat(
    args: ChatSendArgs,
    signal?: AbortSignal,
    routeRef?: string,
  ): Promise<ChatOut> {
    return this.sendChatPrepared(this.prepareChatSend(args, routeRef), signal);
  }

  /**
   * 读取对话快照。supportsDraftQuestion 为 true 时才会收到 ChatOut.draft_question；
   * 该声明只影响响应投影，不触发任何模型请求或写入。
   */
  getChat(
    conversationRef: string,
    signal?: AbortSignal,
    options?: { supportsDraftQuestion?: boolean; goalId?: string; restore?: boolean },
  ): Promise<ChatOut> {
    return this.call<ChatOut>(
      'ui.chat.get',
      {
        conversation_ref: conversationRef,
        ...(options?.restore ? { restore: true } : {}),
        ...(options?.supportsDraftQuestion ? { supports_draft_question: true } : {}),
        ...(options?.goalId ? { goal_id: options.goalId } : {}),
      },
      signal,
    );
  }

  cancelChat(
    args: {
      conversation_ref: string;
      command_id: string;
      expected_backend_instance_id?: string;
      supports_draft_question?: boolean;
      goal_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<ChatOut> {
    return this.call<ChatOut>(
      'ui.chat.cancel',
      {
        ...args,
        expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
      },
      signal,
    );
  }

  listTasks(args: { query?: string; cursor?: string; limit?: number } = {}, signal?: AbortSignal): Promise<TasksListOut> {
    return this.call<TasksListOut>(
      'ui.tasks.list',
      { query: args.query ?? '', cursor: args.cursor ?? '', limit: args.limit ?? 20 },
      signal,
    );
  }

  getTask(taskId: string, signal?: AbortSignal): Promise<TaskDetailOut> {
    return this.call<TaskDetailOut>('ui.tasks.get', { task_id: taskId }, signal);
  }

  getRetryWorkspace(workspaceRef: string, signal?: AbortSignal): Promise<RetryWorkspaceOptionsOut> {
    return this.call<RetryWorkspaceOptionsOut>('ui.tasks.options', { workspace_ref: workspaceRef }, signal);
  }

  retryTask(args: TasksRetryArgs): Promise<TaskDetailOut> {
    if (!args.expected_backend_instance_id || args.expected_backend_instance_id !== this.instanceId) {
      return Promise.reject(new WebAPIError(409, 'BackendChanged', '后台实例已变化，请重新核对任务。'));
    }
    return this.call<TaskDetailOut>('ui.tasks.retry', { ...args });
  }

  getTaskEvents(
    args: { task_id: string; after_seq?: number; limit?: number },
    signal?: AbortSignal,
  ): Promise<TasksEventsOut> {
    return this.call<TasksEventsOut>(
      'ui.tasks.events',
      {
        task_id: args.task_id,
        after_seq: args.after_seq ?? 0,
        limit: args.limit ?? 100,
      },
      signal,
    );
  }

  reconcileTask(taskId: string, signal?: AbortSignal): Promise<TaskDetailOut> {
    return this.call<TaskDetailOut>('ui.tasks.reconcile', { task_id: taskId }, signal);
  }

  /** 只读预览长任务补充要求与/或调整允许模型档位的结构化差异、生效时机、安全点与费用影响。 */
  previewTaskSteer(
    args: TasksSteerPreviewArgs,
    signal?: AbortSignal,
  ): Promise<TasksSteerPreviewOut> {
    const payload: Record<string, unknown> = {
      task_id: args.task_id,
    };
    if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
    if (args.expected_workspace_ref) payload.expected_workspace_ref = args.expected_workspace_ref;
    if (args.expected_goal_id) payload.expected_goal_id = args.expected_goal_id;
    if (args.expected_run) payload.expected_run = args.expected_run;
    if (args.expected_revision !== undefined && args.expected_revision > 0) {
      payload.expected_revision = args.expected_revision;
    }
    if (args.steer_id) payload.steer_id = args.steer_id;
    if (args.addition !== undefined && args.addition !== '') payload.addition = args.addition;
    if (args.assertions && args.assertions.length > 0) payload.assertions = args.assertions;
    if (args.profile_ref) payload.profile_ref = args.profile_ref;
    if (args.apply_mode) payload.apply_mode = args.apply_mode;
    return this.call<TasksSteerPreviewOut>('ui.tasks.steer.preview', payload, signal);
  }

  /** 按 command_id 与预览摘要确认并持久化长任务调整；严格绑定实例与修订，绝不自动重发。 */
  confirmTaskSteer(
    args: Omit<TasksSteerConfirmArgs, 'expected_backend_instance_id'> & {
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<TaskDetailOut> {
    const expInst = args.expected_backend_instance_id ?? this.instanceId;
    if (!args.command_id || !args.task_id || !args.preview_digest || !expInst) {
      return Promise.reject(
        new WebAPIError(
          400,
          'InvalidArgument',
          '缺少必要的绑定参数（命令编号、任务编号、预览摘要或实例标识），未提交调整。',
          false,
        ),
      );
    }
    const payload: Record<string, unknown> = {
      command_id: args.command_id,
      task_id: args.task_id,
      expected_revision: args.expected_revision,
      expected_backend_instance_id: expInst,
      preview_digest: args.preview_digest,
    };
    if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
    if (args.expected_workspace_ref) payload.expected_workspace_ref = args.expected_workspace_ref;
    if (args.expected_goal_id) payload.expected_goal_id = args.expected_goal_id;
    if (args.expected_run) payload.expected_run = args.expected_run;
    if (args.expected_config_revision) {
      payload.expected_config_revision = args.expected_config_revision;
    }
    if (args.steer_id) payload.steer_id = args.steer_id;
    if (args.addition !== undefined && args.addition !== '') payload.addition = args.addition;
    if (args.assertions && args.assertions.length > 0) payload.assertions = args.assertions;
    if (args.profile_ref) payload.profile_ref = args.profile_ref;
    if (args.apply_mode) payload.apply_mode = args.apply_mode;
    return this.call<TaskDetailOut>('ui.tasks.steer.confirm', payload, signal);
  }

  /** 按 command_id 与 steer_id 幂等编辑尚未生效（pending）的调整请求；绝不自动重发。 */
  editTaskSteer(
    args: Omit<TasksSteerEditArgs, 'expected_backend_instance_id'> & {
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<TaskDetailOut> {
    const expInst = args.expected_backend_instance_id ?? this.instanceId;
    if (!args.command_id || !args.task_id || !args.steer_id || !args.preview_digest || !expInst) {
      return Promise.reject(
        new WebAPIError(
          400,
          'InvalidArgument',
          '缺少必要的编辑绑定参数（命令编号、任务编号、调整编号、预览摘要或实例标识），未提交编辑。',
          false,
        ),
      );
    }
    const payload: Record<string, unknown> = {
      command_id: args.command_id,
      task_id: args.task_id,
      steer_id: args.steer_id,
      expected_revision: args.expected_revision,
      expected_backend_instance_id: expInst,
      preview_digest: args.preview_digest,
    };
    if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
    if (args.expected_workspace_ref) payload.expected_workspace_ref = args.expected_workspace_ref;
    if (args.expected_goal_id) payload.expected_goal_id = args.expected_goal_id;
    if (args.expected_run) payload.expected_run = args.expected_run;
    if (args.expected_config_revision) {
      payload.expected_config_revision = args.expected_config_revision;
    }
    if (args.addition !== undefined && args.addition !== '') payload.addition = args.addition;
    if (args.assertions && args.assertions.length > 0) payload.assertions = args.assertions;
    if (args.profile_ref) payload.profile_ref = args.profile_ref;
    if (args.apply_mode) payload.apply_mode = args.apply_mode;
    return this.call<TaskDetailOut>('ui.tasks.steer.edit', payload, signal);
  }

  /** 按 command_id 与 steer_id 幂等取消尚未生效（pending）的调整请求；绝不自动重发。 */
  cancelTaskSteer(
    args: Omit<TasksSteerCancelArgs, 'expected_backend_instance_id'> & {
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<TaskDetailOut> {
    const expInst = args.expected_backend_instance_id ?? this.instanceId;
    if (!args.command_id || !args.task_id || !args.steer_id || !expInst) {
      return Promise.reject(
        new WebAPIError(
          400,
          'InvalidArgument',
          '缺少必要的撤回绑定参数（命令编号、任务编号、调整编号或实例标识），未提交撤回。',
          false,
        ),
      );
    }
    const payload: Record<string, unknown> = {
      command_id: args.command_id,
      task_id: args.task_id,
      steer_id: args.steer_id,
      expected_revision: args.expected_revision,
      expected_backend_instance_id: expInst,
    };
    if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
    if (args.expected_workspace_ref) payload.expected_workspace_ref = args.expected_workspace_ref;
    if (args.expected_goal_id) payload.expected_goal_id = args.expected_goal_id;
    if (args.expected_run) payload.expected_run = args.expected_run;
    return this.call<TaskDetailOut>('ui.tasks.steer.cancel', payload, signal);
  }

  /** 对同一冻结候选执行补声明式断言复验、显式人工核准或驳回；严格绑定可信回执，绝不自动重发，绝不新开 L2。 */
  reviewTaskSteer(
    args: Omit<TasksSteerReviewArgs, 'expected_backend_instance_id'> & {
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<TaskDetailOut> {
    const expInst = args.expected_backend_instance_id ?? this.instanceId;
    const action = (args.action ?? '').trim();
    if (
      !args.command_id ||
      !args.task_id ||
      !action ||
      !args.expected_revision ||
      !args.permission_ref ||
      !args.review_digest ||
      !expInst
    ) {
      return Promise.reject(
        new WebAPIError(
          400,
          'InvalidArgument',
          '缺少必要的冻结候选复核绑定参数（命令编号、任务编号、动作、修订、复核引用、复核摘要或实例标识），未提交复核。',
          false,
        ),
      );
    }
    const payload: Record<string, unknown> = {
      command_id: args.command_id,
      task_id: args.task_id,
      action,
      expected_revision: args.expected_revision,
      expected_backend_instance_id: expInst,
      permission_ref: args.permission_ref,
      review_digest: args.review_digest,
    };
    if (args.expected_workspace_id) payload.expected_workspace_id = args.expected_workspace_id;
    if (args.expected_workspace_ref) payload.expected_workspace_ref = args.expected_workspace_ref;
    if (args.expected_goal_id) payload.expected_goal_id = args.expected_goal_id;
    if (args.expected_goal_revision) payload.expected_goal_revision = args.expected_goal_revision;
    if (args.expected_run) payload.expected_run = args.expected_run;
    if (args.expected_grant_epoch !== undefined && args.expected_grant_epoch > 0) {
      payload.expected_grant_epoch = args.expected_grant_epoch;
    }
    if (args.expected_patch_digest) payload.expected_patch_digest = args.expected_patch_digest;
    if (args.expected_candidate_id) payload.expected_candidate_id = args.expected_candidate_id;
    if (args.expected_steer_ids && args.expected_steer_ids.length > 0) {
      payload.expected_steer_ids = args.expected_steer_ids;
    }
    if (action === 'reverify' && args.assertions && args.assertions.length > 0) {
      payload.assertions = args.assertions;
    }
    if (args.reason !== undefined && args.reason.trim() !== '') {
      payload.reason = args.reason.trim();
    }
    return this.call<TaskDetailOut>('ui.tasks.steer.review', payload, signal);
  }

  /**
   * 读取产物并完成全部有界分页。每页都携带任务、运行、候选、补丁与验收器摘要的预期绑定，
   * 逐页核对返回绑定；错绑、旧运行、过期或摘要不一致立即拒绝，不拼接部分内容。
   * 旧后台未返回 binding 时保留兼容读取，但调用方必须把该产物标记为“未核实”。
   */
  async getArtifact(
    args: { task_id: string; ref: string; offset?: number } & ArtifactReadBinding,
    signal?: AbortSignal,
  ): Promise<ArtifactsGetOut> {
    const payload: Record<string, unknown> = {
      task_id: args.task_id,
      ref: args.ref,
    };
    if (args.expected_run) payload.expected_run = args.expected_run;
    if (args.expected_candidate_id) payload.expected_candidate_id = args.expected_candidate_id;
    if (args.expected_patch_digest) payload.expected_patch_digest = args.expected_patch_digest;
    if (args.expected_verifier_digest) payload.expected_verifier_digest = args.expected_verifier_digest;

    let offset = args.offset ?? 0;
    let first: ArtifactsGetOut | null = null;
    let data = '';
    let pages = 0;
    const maxPages = 256;
    for (;;) {
      const page = await this.call<ArtifactsGetOut>(
        'ui.artifacts.get',
        { ...payload, offset },
        signal,
      );
      assertArtifactPageBound(page, args, args);
      if (!first) first = page;
      data += page.data ?? page.content ?? '';
      pages += 1;
      if (page.eof) break;
      if (
        page.next_offset === undefined ||
        !Number.isFinite(page.next_offset) ||
        page.next_offset <= offset
      ) {
        throw new WebAPIError(502, 'ArtifactPaginationInvalid', '产物分页未前进，已停止读取。', false);
      }
      offset = page.next_offset;
      if (pages >= maxPages) {
        throw new WebAPIError(502, 'ArtifactPaginationInvalid', '产物分页超出单次读取上限，已停止读取。', false);
      }
    }
    if (!first) {
      throw new WebAPIError(502, 'ArtifactPaginationInvalid', '未读取到任何产物页。', false);
    }
    return {
      ...first,
      offset: 0,
      data,
      content: undefined,
      eof: true,
      next_offset: undefined,
    };
  }

  /** 提交人工审批决定（严格绑定冻结的实例、任务修订、运行、代次、许可引用、选项与命令编号，绝不自动重发）。 */
  respondTaskPermission(
    args: {
      command_id: string;
      task_id: string;
      run: string;
      grant_epoch: number;
      permission_ref: string;
      option_id: string;
      expected_revision: number;
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<TaskDetailOut> {
    return this.call<TaskDetailOut>(
      'ui.tasks.respond',
      {
        expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
        command_id: args.command_id,
        task_id: args.task_id,
        run: args.run,
        grant_epoch: args.grant_epoch,
        permission_ref: args.permission_ref,
        option_id: args.option_id,
        expected_revision: args.expected_revision,
      },
      signal,
    );
  }

  interactiveResource(args: PresalesQuoteArgs & { resource: InteractiveResourceRef }, signal?: AbortSignal): Promise<InteractiveResourceOut> {
    return this.call<InteractiveResourceOut>('ui.resource.interactive', { ...args }, signal);
  }

  presalesQuote(args: PresalesQuoteArgs, signal?: AbortSignal): Promise<PresalesQuoteOut> {
    return this.call<PresalesQuoteOut>('ui.presales.quote', { ...args }, signal);
  }

  /** 读取当前工作空间单店客服资料实时状态与受控目录候选（只读，不含宿主绝对路径）。 */
  getPresalesStatus(
    args: PresalesStatusArgs = {},
    signal?: AbortSignal,
  ): Promise<PresalesStatusOut> {
    const payload: Record<string, unknown> = {};
    const expInst = args.expected_backend_instance_id ?? this.instanceId;
    if (expInst) {
      payload.expected_backend_instance_id = expInst;
    }
    return this.call<PresalesStatusOut>('ui.presales.status', payload, signal);
  }

  /** 实时重检当前活动单店或指定 (store, team) 生效正式资料版本与完整性（只读，绝不回退演示）。 */
  getPresalesCurrent(
    args: PresalesCurrentArgs = {},
    signal?: AbortSignal,
  ): Promise<PresalesCurrentOut> {
    const payload: Record<string, unknown> = {};
    const expInst = args.expected_backend_instance_id ?? this.instanceId;
    if (expInst) {
      payload.expected_backend_instance_id = expInst;
    }
    if (args.store?.trim()) {
      payload.store = args.store.trim();
    }
    if (args.team?.trim()) {
      payload.team = args.team.trim();
    }
    return this.call<PresalesCurrentOut>('ui.presales.current', payload, signal);
  }

  /** 对受控根目录下的合法相对子目录执行只读预检（绝不切换或修改生效资料）。 */
  preflightPresales(
    args: Omit<PresalesPreflightArgs, 'expected_backend_instance_id'> & {
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<PresalesPreflightOut> {
    const payload: Record<string, unknown> = {
      expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
      ...(args.inspect_candidate ? { inspect_candidate: true } : {}),
      root_ref: args.root_ref,
      sub_dir: args.sub_dir,
      store: args.store,
      team: args.team,
      brands: args.brands,
    };
    if (args.expected_workspace_id) {
      payload.expected_workspace_id = args.expected_workspace_id;
    }
    if (args.expected_subject) {
      payload.expected_subject = args.expected_subject;
    }
    if (args.revision !== undefined && args.revision > 0) {
      payload.revision = args.revision;
    }
    return this.call<PresalesPreflightOut>('ui.presales.preflight', payload, signal);
  }

  /** 在用户明确确认预检报告后发布正式单店资料（严格绑定实例、工作区、主体、摘要与 command_id，绝不自动重发）。 */
  publishPresales(
    args: Omit<PresalesPublishArgs, 'expected_backend_instance_id'> & {
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<PresalesPublishOut> {
    if (!args.confirmed) {
      return Promise.reject(
        new WebAPIError(
          400,
          'ConsentRequired',
          '尚未取得用户明确确认，未提交正式单店资料发布。',
          false,
        ),
      );
    }
    return this.call<PresalesPublishOut>(
      'ui.presales.publish',
      {
        command_id: args.command_id,
        expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
        expected_workspace_id: args.expected_workspace_id,
        expected_subject: args.expected_subject,
        confirmed: true,
        root_ref: args.root_ref,
        sub_dir: args.sub_dir,
        store: args.store,
        team: args.team,
        brands: args.brands,
        revision: args.revision,
        source_digest: args.source_digest,
        preflight_digest: args.preflight_digest,
      },
      signal,
    );
  }

  /** 显式切换当前工作空间活动客服资料（正式店铺 / 双重确认的合成演示 / 清空选择），绝不自动重发。 */
  selectPresales(
    args: Omit<PresalesSelectArgs, 'expected_backend_instance_id'> & {
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<PresalesSelectOut> {
    if (!args.confirmed) {
      return Promise.reject(
        new WebAPIError(
          400,
          'ConsentRequired',
          '尚未取得用户明确确认，未执行单店资料切换。',
          false,
        ),
      );
    }
    if (args.mode === 'demo' && !args.allow_synthetic_demo) {
      return Promise.reject(
        new WebAPIError(
          400,
          'ConsentRequired',
          '启用合成演示资料必须完成双重明确确认（allow_synthetic_demo=true）。',
          false,
        ),
      );
    }
    const payload: Record<string, unknown> = {
      command_id: args.command_id,
      expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
      expected_workspace_id: args.expected_workspace_id,
      expected_subject: args.expected_subject,
      confirmed: true,
      mode: args.mode,
    };
    if (args.mode === 'formal') {
      payload.store = args.store;
      payload.team = args.team;
      payload.expected_revision = args.expected_revision;
      payload.expected_source_digest = args.expected_source_digest;
    } else if (args.mode === 'demo') {
      payload.allow_synthetic_demo = true;
    }
    return this.call<PresalesSelectOut>('ui.presales.select', payload, signal);
  }

  /** 显式撤销已发布单店资料授权（严格绑定真实修订与源摘要，绝不自动重发，绝不回退演示）。 */
  revokePresales(
    args: Omit<PresalesRevokeArgs, 'expected_backend_instance_id'> & {
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<PresalesRevokeOut> {
    if (!args.confirmed) {
      return Promise.reject(
        new WebAPIError(
          400,
          'ConsentRequired',
          '尚未取得用户明确确认，未执行单店资料撤权。',
          false,
        ),
      );
    }
    const payload: Record<string, unknown> = {
      command_id: args.command_id,
      expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
      expected_workspace_id: args.expected_workspace_id,
      expected_subject: args.expected_subject,
      confirmed: true,
      store: args.store,
      team: args.team,
      expected_revision: args.expected_revision,
      expected_source_digest: args.expected_source_digest,
    };
    if (args.revoke_store_wide) {
      payload.revoke_store_wide = true;
    }
    return this.call<PresalesRevokeOut>('ui.presales.revoke', payload, signal);
  }

  /**
   * T60：在隔离独立副本应用冻结补丁并复测，返回结构化报告。仅由用户显式点击触发，
   * 绝不自动重发；所有绑定字段均来自当前任务详情的可信回执。
   */
  verifyTaskDeliveryRetest(
    args: {
      task_id: string;
      expected_run: string;
      expected_candidate_id?: string;
      expected_patch_digest?: string;
      expected_verifier_digest?: string;
      expected_workspace_ref?: string;
      expected_goal_id?: string;
      apply_id?: string;
      reuse_frozen_copy?: boolean;
      expected_backend_instance_id?: string;
      lookup_only?: boolean;
    },
    signal?: AbortSignal,
  ): Promise<TaskDeliveryRetestOut> {
    const payload: Record<string, unknown> = {
      task_id: args.task_id,
      expected_run: args.expected_run,
      expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
    };
    if (args.expected_candidate_id) {
      payload.expected_candidate_id = args.expected_candidate_id;
    }
    if (args.expected_patch_digest) payload.expected_patch_digest = args.expected_patch_digest;
    if (args.expected_verifier_digest) payload.expected_verifier_digest = args.expected_verifier_digest;
    if (args.expected_workspace_ref) payload.expected_workspace_ref = args.expected_workspace_ref;
    if (args.expected_goal_id) payload.expected_goal_id = args.expected_goal_id;
    if (args.apply_id) payload.apply_id = args.apply_id;
    if (args.reuse_frozen_copy) payload.reuse_frozen_copy = true;
    // lookup_only 仅手动核对只读查回执时发送；首次复测省略该字段，由服务端启动复测。
    if (args.lookup_only) payload.lookup_only = true;
    return this.call<TaskDeliveryRetestOut>('ui.tasks.delivery.retest', payload, signal);
  }

  /** T60：列出独立副本内可预览文件；只读，绝不触发复测或重跑。 */
  listTaskDeliveryPreview(
    args: {
      task_id: string;
      expected_run: string;
      expected_candidate_id?: string;
      expected_patch_digest?: string;
      expected_verifier_digest?: string;
      expected_workspace_ref?: string;
      expected_goal_id?: string;
      apply_id?: string;
      max_files?: number;
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<TaskDeliveryPreviewListOut> {
    const payload: Record<string, unknown> = {
      task_id: args.task_id,
      expected_run: args.expected_run,
      expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
    };
    if (args.expected_candidate_id) {
      payload.expected_candidate_id = args.expected_candidate_id;
    }
    if (args.expected_patch_digest) payload.expected_patch_digest = args.expected_patch_digest;
    if (args.expected_verifier_digest) payload.expected_verifier_digest = args.expected_verifier_digest;
    if (args.expected_workspace_ref) payload.expected_workspace_ref = args.expected_workspace_ref;
    if (args.expected_goal_id) payload.expected_goal_id = args.expected_goal_id;
    if (args.apply_id) payload.apply_id = args.apply_id;
    if (args.max_files && args.max_files > 0) payload.max_files = args.max_files;
    return this.call<TaskDeliveryPreviewListOut>(
      'ui.tasks.delivery.preview.list',
      payload,
      signal,
    );
  }


  /** 读取按任务/运行/候选定位的独立构建收据状态；只读，不推进任何决定。 */
  async getTaskCandidateDelivery(
    args: {
      task_id: string;
      expected_run: string;
      expected_candidate_id: string;
      expected_patch_digest: string;
      expected_workspace_ref: string;
      expected_goal_id: string;
      expected_verifier_digest?: string;
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<TaskCandidateDeliveryOut> {
    return this.call<TaskCandidateDeliveryOut>('ui.tasks.delivery.candidate', {
      task_id: args.task_id,
      expected_run: args.expected_run,
      expected_candidate_id: args.expected_candidate_id,
      expected_patch_digest: args.expected_patch_digest,
      expected_workspace_ref: args.expected_workspace_ref,
      expected_goal_id: args.expected_goal_id,
      ...(args.expected_verifier_digest ? { expected_verifier_digest: args.expected_verifier_digest } : {}),
      expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
    }, signal);
  }

  /** 经受保护任务入口下载完整冻结源码 ZIP 或独立 APK；复用安全附件 Blob 路径。 */
  async downloadTaskCandidateFile(
    kind: 'source' | 'apk' | 'web',
    workspaceId: string,
    args: {
      task_id: string;
      expected_run: string;
      expected_candidate_id: string;
      expected_patch_digest: string;
      expected_workspace_ref: string;
      expected_goal_id: string;
      expected_verifier_digest?: string;
    },
    signal?: AbortSignal,
  ): Promise<File> {
    const fallback = kind === 'apk' ? 'candidate.apk' : kind === 'web' ? 'candidate-web.zip' : 'candidate-source.zip';
    const body: Record<string, unknown> = {
      task_id: args.task_id,
      expected_run: args.expected_run,
      expected_candidate_id: args.expected_candidate_id,
      expected_patch_digest: args.expected_patch_digest,
      expected_workspace_ref: args.expected_workspace_ref,
      expected_goal_id: args.expected_goal_id,
    };
    if (args.expected_verifier_digest) body.expected_verifier_digest = args.expected_verifier_digest;
    const { file, response } = await this.fetchWebAttachment(
      kind === 'source' ? '/web/candidate/source' : kind === 'apk' ? '/web/candidate/apk' : '/web/candidate/web',
      body, workspaceId, '取件来源', fallback, 'X-TEDA-File-Name', signal,
    );
    const raw = response.headers.get('X-TEDA-Candidate-Binding');
    let binding: Record<string, unknown>;
    try {
      const padded = (raw ?? '').padEnd((raw ?? '').length + ((4 - (raw ?? '').length % 4) % 4), '=');
      binding = JSON.parse(new TextDecoder().decode(Uint8Array.from(atob(padded), c => c.charCodeAt(0)))) as Record<string, unknown>;
    } catch {
      throw new WebAPIError(409, 'BindingMismatch', '取件响应缺少可核验的冻结候选绑定，已拒绝。');
    }
    const mismatched =
      binding.task_id !== args.task_id ||
      binding.run !== args.expected_run ||
      binding.candidate_id !== args.expected_candidate_id ||
      binding.patch_digest !== args.expected_patch_digest ||
      binding.workspace_ref !== args.expected_workspace_ref ||
      binding.goal_id !== args.expected_goal_id ||
      typeof binding.tree_digest !== 'string' || !/^[0-9a-f]{64}$/.test(binding.tree_digest) ||
      response.headers.get('X-TEDA-Tree-Digest') !== binding.tree_digest ||
      response.headers.get('X-TEDA-Patch-Digest') !== args.expected_patch_digest ||
      (kind === 'apk' && !/^[0-9a-f]{64}$/.test(response.headers.get('X-TEDA-APK-SHA256') || '')) ||
      (kind === 'web' && !/^[0-9a-f]{64}$/.test(response.headers.get('X-TEDA-Web-SHA256') || ''));
    if (mismatched) {
      throw new WebAPIError(409, 'BindingMismatch', '取件响应与当前冻结候选绑定不一致，已拒绝。');
    }
    return file;
  }

  /**
   * T60：按服务端签发的 file_ref 有界读取独立副本单个文件，并完成全部分页。
   * 每页核对运行、候选、补丁与验收器摘要；预览只读，绝不触发复测或重跑。
   */
  async readTaskDeliveryPreview(
    args: {
      task_id: string;
      expected_run: string;
      file_ref: string;
      expected_candidate_id?: string;
      expected_patch_digest?: string;
      expected_verifier_digest?: string;
      expected_workspace_ref?: string;
      expected_goal_id?: string;
      apply_id?: string;
      offset?: number;
      max_bytes?: number;
      expected_backend_instance_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<TaskDeliveryPreviewReadOut> {
    const payload: Record<string, unknown> = {
      task_id: args.task_id,
      expected_run: args.expected_run,
      file_ref: args.file_ref,
      expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
    };
    if (args.expected_candidate_id) {
      payload.expected_candidate_id = args.expected_candidate_id;
    }
    if (args.expected_patch_digest) payload.expected_patch_digest = args.expected_patch_digest;
    if (args.expected_verifier_digest) payload.expected_verifier_digest = args.expected_verifier_digest;
    if (args.expected_workspace_ref) payload.expected_workspace_ref = args.expected_workspace_ref;
    if (args.expected_goal_id) payload.expected_goal_id = args.expected_goal_id;
    if (args.apply_id) payload.apply_id = args.apply_id;
    if (args.max_bytes && args.max_bytes > 0) payload.max_bytes = args.max_bytes;

    let offset = args.offset ?? 0;
    let first: TaskDeliveryPreviewReadOut | null = null;
    let data = '';
    let pages = 0;
    const maxPages = 256;
    for (;;) {
      const page = await this.call<TaskDeliveryPreviewReadOut>(
        'ui.tasks.delivery.preview.read',
        { ...payload, offset },
        signal,
      );
      assertDeliveryPreviewPageBound(page, args);
      if (!first) first = page;
      data += page.data ?? '';
      pages += 1;
      if (page.eof) break;
      if (
        page.next_offset === undefined ||
        !Number.isFinite(page.next_offset) ||
        page.next_offset <= offset
      ) {
        throw new WebAPIError(502, 'DeliveryPreviewPaginationInvalid', '预览分页未前进，已停止读取。', false);
      }
      offset = page.next_offset;
      if (pages >= maxPages) {
        throw new WebAPIError(502, 'DeliveryPreviewPaginationInvalid', '预览分页超出单次读取上限，已停止读取。', false);
      }
    }
    if (!first) {
      throw new WebAPIError(502, 'DeliveryPreviewPaginationInvalid', '未读取到任何预览页。', false);
    }
    return {
      ...first,
      data,
      next_offset: 0,
      eof: true,
    };
  }

  pauseTask(
    args: { command_id: string; task_id: string; expected_revision: number; expected_backend_instance_id?: string },
    signal?: AbortSignal,
  ): Promise<TaskDetailOut> {
    return this.call<TaskDetailOut>(
      'ui.tasks.pause',
      {
        ...args,
        expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
      },
      signal,
    );
  }

  resumeTask(
    args: { command_id: string; task_id: string; expected_revision: number; expected_backend_instance_id?: string },
    signal?: AbortSignal,
  ): Promise<TaskDetailOut> {
    return this.call<TaskDetailOut>(
      'ui.tasks.resume',
      {
        ...args,
        expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
      },
      signal,
    );
  }

  cancelTask(
    args: { command_id: string; task_id: string; expected_revision: number; expected_backend_instance_id?: string },
    signal?: AbortSignal,
  ): Promise<TaskDetailOut> {
    return this.call<TaskDetailOut>(
      'ui.tasks.cancel',
      {
        ...args,
        expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
      },
      signal,
    );
  }

  listExperiences(
    args: { goal_id?: string; workspace_id?: string; expected_workspace_id?: string } = {},
    signal?: AbortSignal,
  ): Promise<ExperienceListOut> {
    return this.call<ExperienceListOut>('ui.experience.list', { ...args }, signal);
  }

  extractExperience(
    args: {
      command_id: string;
      task_id: string;
      expected_backend_instance_id?: string;
      workspace_id?: string;
      expected_workspace_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<ExperienceMutationOut> {
    return this.call<ExperienceMutationOut>(
      'ui.experience.extract',
      {
        ...args,
        expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
      },
      signal,
    );
  }

  authorizeExperience(
    args: {
      command_id: string;
      experience_id: string;
      goal_id?: string;
      expected_backend_instance_id?: string;
      workspace_id?: string;
      expected_workspace_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<ExperienceMutationOut> {
    return this.call<ExperienceMutationOut>(
      'ui.experience.authorize',
      {
        ...args,
        expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
      },
      signal,
    );
  }

  revokeExperience(
    args: {
      command_id: string;
      experience_id: string;
      goal_id?: string;
      expected_backend_instance_id?: string;
      workspace_id?: string;
      expected_workspace_id?: string;
    },
    signal?: AbortSignal,
  ): Promise<ExperienceMutationOut> {
    return this.call<ExperienceMutationOut>(
      'ui.experience.revoke',
      {
        ...args,
        expected_backend_instance_id: args.expected_backend_instance_id ?? this.instanceId,
      },
      signal,
    );
  }
}

function assertDeliveryPreviewPageBound(
  page: TaskDeliveryPreviewReadOut,
  args: {
    task_id: string;
    expected_run: string;
    file_ref: string;
    expected_candidate_id?: string;
    expected_patch_digest?: string;
    expected_verifier_digest?: string;
  },
): void {
  const bound = page.binding;
  if (!bound || bound.task_id !== args.task_id || bound.run !== args.expected_run) {
    throw artifactBindingProblem('预览页未返回当前任务与运行的绑定，已拒绝展示。');
  }
  if (page.file?.file_ref !== args.file_ref) {
    throw artifactBindingProblem('预览页文件引用与请求不一致，已拒绝展示。');
  }
  if (args.expected_candidate_id && bound.candidate_id !== args.expected_candidate_id) {
    throw artifactBindingProblem('预览页候选与当前冻结候选不一致，已拒绝展示。');
  }
  if (args.expected_patch_digest && bound.patch_digest !== args.expected_patch_digest) {
    throw artifactBindingProblem('预览页补丁摘要与当前冻结候选不一致，已拒绝展示。');
  }
  if (args.expected_verifier_digest && bound.verifier_digest !== args.expected_verifier_digest) {
    throw artifactBindingProblem('预览页验收器摘要与当前任务登记不一致，已拒绝展示。');
  }
}
