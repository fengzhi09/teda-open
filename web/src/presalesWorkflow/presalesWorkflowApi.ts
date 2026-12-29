import { nextCommandId, type TedaWebClient } from '../api/client';
import type {
  BoardOut,
  GoalStartDraft,
  GoalsPreviewOut,
  PresalesDemandArgs,
} from '../api/types';
import type { GoalsStartArgs, GoalsStartOut } from '../goalStart/types';

/**
 * B16 T62 客服草稿工作流受限网页通道封装。
 * 全部复用持有网页会话的 TedaWebClient（同源 /web/api + HttpOnly Cookie + CSRF + 实例绑定）与后端既有函数：
 * - ui.goals.preview（只读，带 presales 条件，不创建任何对象）
 * - ui.goals.start（用户明确确认后创建/复用持久 Topic/Goal 并启动客服套件）
 * - ui.board.apply(answer_question + continue_presales)（就地答复后在原目标续跑）
 * - ui.board.apply(reopen_goal + presales)（评分后在原目标重开）
 * - ui.board.apply(verify_delivery)（展示前实时复核，失效即撤回）
 * 写操作一律携带唯一 command_id，调用方重试时复用同一命令编号，绝不自动重发。
 */

export const FUNC_GOALS_PREVIEW = 'ui.goals.preview';
export const FUNC_GOALS_START = 'ui.goals.start';
export const FUNC_BOARD_APPLY = 'ui.board.apply';
export const BOARD_ACTION_ANSWER_QUESTION = 'answer_question';
export const BOARD_ACTION_REOPEN_GOAL = 'reopen_goal';
export const BOARD_ACTION_VERIFY_DELIVERY = 'verify_delivery';
export const BOARD_ACTION_START_WORK = 'start_work';

export function newPresalesCommandId(kind: 'ans' | 'reopen' | 'verify' | 'start' | 'work'): string {
  return nextCommandId(`pw-${kind}`);
}

export function previewPresalesWorkflow(
  client: TedaWebClient,
  args: { draft: GoalStartDraft; presales: PresalesDemandArgs; expected_backend_instance_id?: string },
  signal?: AbortSignal,
): Promise<GoalsPreviewOut> {
  return client.call<GoalsPreviewOut>(
    FUNC_GOALS_PREVIEW,
    {
      expected_backend_instance_id: args.expected_backend_instance_id,
      draft: args.draft,
      presales: args.presales,
    },
    signal,
  );
}

export function startPresalesWorkflowGoal(
  client: TedaWebClient,
  args: GoalsStartArgs,
  signal?: AbortSignal,
): Promise<GoalsStartOut> {
  return client.startGoal(args, signal);
}

export interface PresalesAnswerArgs {
  commandId: string;
  goalId: string;
  expectedRevision: number;
  questionId: string;
  questionRevision: number;
  selectedIds?: string[];
  useCustom?: boolean;
  customText?: string;
  text?: string;
  skipped?: boolean;
}

/** 就地回答客服澄清题并在同一原目标续跑；评分题绝不经由此函数（不自动重跑、不外发）。 */
export function answerPresalesAndContinue(
  client: TedaWebClient,
  args: PresalesAnswerArgs,
  signal?: AbortSignal,
): Promise<BoardOut> {
  return client.applyBoard(
    {
      command_id: args.commandId,
      action: BOARD_ACTION_ANSWER_QUESTION,
      goal_id: args.goalId,
      expected_revision: args.expectedRevision,
      question_id: args.questionId,
      question_revision: args.questionRevision,
      continue_presales: true,
      ...(args.selectedIds !== undefined ? { selected_ids: args.selectedIds } : {}),
      ...(args.useCustom !== undefined ? { use_custom: args.useCustom } : {}),
      ...(args.customText !== undefined ? { custom_text: args.customText } : {}),
      ...(args.text !== undefined ? { text: args.text } : {}),
      ...(args.skipped !== undefined ? { skipped: args.skipped } : {}),
    },
    signal,
  );
}

/** 在待审或评分后于同一原目标显式重开；保留历史交付、依据与评分，并可按需撤回当前待审旧稿。 */
export function reopenPresalesGoal(
  client: TedaWebClient,
  args: {
    commandId: string;
    goalId: string;
    expectedRevision: number;
    reason: string;
    /** 模型理解路径下本次重开要解释的本轮顾客续话；审计原因单独保存。 */
    objective?: string;
    presales?: PresalesDemandArgs | null;
    withdrawActiveDraft?: boolean;
  },
  signal?: AbortSignal,
): Promise<BoardOut> {
  return client.applyBoard(
    {
      command_id: args.commandId,
      action: BOARD_ACTION_REOPEN_GOAL,
      goal_id: args.goalId,
      expected_revision: args.expectedRevision,
      reason: args.reason,
      ...(args.objective !== undefined ? { objective: args.objective } : {}),
      ...(args.withdrawActiveDraft ? { withdraw_active_draft: true } : {}),
      ...(args.presales ? { presales: args.presales } : {}),
    },
    signal,
  );
}

/** 展示或使用草稿前的实时复核；失效时宿主自动撤回旧稿并返回冲突明细。 */
export function verifyPresalesDelivery(
  client: TedaWebClient,
  args: { commandId: string; goalId: string; expectedRevision: number; deliveryId?: string },
  signal?: AbortSignal,
): Promise<BoardOut> {
  return client.applyBoard(
    {
      command_id: args.commandId,
      action: BOARD_ACTION_VERIFY_DELIVERY,
      goal_id: args.goalId,
      expected_revision: args.expectedRevision,
      ...(args.deliveryId ? { delivery_id: args.deliveryId } : {}),
    },
    signal,
  );
}

/** 对尚未出稿的客服目标按当前条件启动首轮回合（缺项时返回待答问题而非草稿）。 */
export function startPresalesWork(
  client: TedaWebClient,
  args: {
    commandId: string;
    goalId: string;
    expectedRevision: number;
    presales?: PresalesDemandArgs | null;
  },
  signal?: AbortSignal,
): Promise<BoardOut> {
  return client.applyBoard(
    {
      command_id: args.commandId,
      action: BOARD_ACTION_START_WORK,
      goal_id: args.goalId,
      expected_revision: args.expectedRevision,
      ...(args.presales ? { presales: args.presales } : {}),
    },
    signal,
  );
}
