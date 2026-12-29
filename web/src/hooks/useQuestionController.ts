import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { nextCommandId, type TedaWebClient } from '../api/client';
import type { BoardGoal, BoardOut, BoardQuestion } from '../api/types';
import {
  formatProblemNotice,
  isBackendChangedError,
  isDefinitiveRejectionError,
  isUncertainCommandError,
} from '../t55/pendingUtils';
import {
  createQuestionBinding,
  isSecretDeliveryUncertain,
  PRESALES_CUSTOMER_SERVICE_SUITE_ID,
  type QuestionAnswerPayload,
  type QuestionBinding,
  type QuestionLiveValidation,
  type UncertainQuestionCommand,
  validateQuestionBindingAgainstLive,
} from '../t55/questionUtils';
import { sanitizePresalesUserText } from '../presalesWorkflow/presalesWorkflowUtils';
import type { LiveReadOnlyCheckResult } from './useTaskLiveSync';

export interface UseQuestionControllerOptions {
  client: TedaWebClient;
  sessionInstanceId: string;
  workspaceId?: string;
  canBoardApply: boolean;
  liveGoal: BoardGoal | null;
  onBoardUpdate: (board: BoardOut) => void;
  onReadOnlySync: (options?: { forceTaskGet?: boolean; forceBoardGet?: boolean }) => Promise<LiveReadOnlyCheckResult>;
  onNotice: (message: string) => void;
  onInstanceMismatch: (observedInstanceId: string) => void;
  /** 正式目标作答/取消等待回执超时（毫秒），默认 60 秒；超时后锁定禁止自动重发 */
  requestTimeoutMs?: number;
}

function questionKey(goalId: string, questionId: string, questionRevision: number): string {
  return `${goalId}\u0000${questionId}\u0000${questionRevision}`;
}

export function useQuestionController({
  client,
  sessionInstanceId,
  workspaceId = '',
  canBoardApply,
  liveGoal,
  onBoardUpdate,
  onReadOnlySync,
  onNotice,
  onInstanceMismatch,
  requestTimeoutMs = 60000,
}: UseQuestionControllerOptions) {
  const [open, setOpen] = useState(false);
  const [binding, setBinding] = useState<QuestionBinding | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [verifying, setVerifying] = useState(false);
  const [errorMessage, setErrorMessage] = useState('');
  const [nowMs, setNowMs] = useState(() => Date.now());
  const [uncertainByItem, setUncertainByItem] = useState<Record<string, UncertainQuestionCommand>>({});

  const submitCtrlRef = useRef<AbortController | null>(null);
  const inFlightMetaRef = useRef<{
    key: string;
    commandId: string;
    action: 'answer_question' | 'cancel_question';
    summaryLabel: string;
    binding: QuestionBinding;
    answerPayload?: QuestionAnswerPayload;
    cancelReason?: string;
  } | null>(null);

  const currentItemKey = binding
    ? questionKey(binding.goalId, binding.questionId, binding.questionRevision)
    : '';
  const currentUncertain = currentItemKey ? (uncertainByItem[currentItemKey] ?? null) : null;

  // 若问题带有 expires_at，在到期瞬间刷新时钟以实时标记过期并禁用提交
  useEffect(() => {
    if (!open || !binding?.expiresAt) {
      return;
    }
    const expiresMs = Date.parse(binding.expiresAt);
    if (Number.isNaN(expiresMs)) {
      return;
    }
    const delta = expiresMs - Date.now();
    if (delta <= 0) {
      setNowMs(Date.now());
      return;
    }
    const timer = window.setTimeout(() => {
      setNowMs(Date.now());
    }, Math.min(delta + 20, 2147483647));
    return () => {
      window.clearTimeout(timer);
    };
  }, [open, binding?.expiresAt]);

  const liveValidation: QuestionLiveValidation = useMemo(() => {
    if (!binding) {
      return { state: 'handled', reason: '当前没有选中的待答问题。' };
    }
    return validateQuestionBindingAgainstLive(binding, sessionInstanceId, liveGoal, nowMs, workspaceId);
  }, [binding, sessionInstanceId, liveGoal, nowMs, workspaceId]);

  const clearUncertainForKey = useCallback((key: string) => {
    setUncertainByItem((prev) => {
      if (!(key in prev)) return prev;
      const copy = { ...prev };
      delete copy[key];
      return copy;
    });
  }, []);

  const resetOnScopeOrLogout = useCallback(() => {
    if (submitCtrlRef.current && inFlightMetaRef.current) {
      const meta = inFlightMetaRef.current;
      submitCtrlRef.current.abort();
      submitCtrlRef.current = null;
      inFlightMetaRef.current = null;
      setUncertainByItem((prev) => ({
        ...prev,
        [meta.key]: {
          commandId: meta.commandId,
          action: meta.action,
          summaryLabel: meta.summaryLabel,
          binding: meta.binding,
          answerPayload: meta.answerPayload,
          cancelReason: meta.cancelReason,
          reason: '切换目标或中止请求导致本机未收到答复回执，后台可能已处理，请先只读核对最新状态。',
        },
      }));
    }
    setSubmitting(false);
    setVerifying(false);
    setOpen(false);
    setBinding(null);
    setErrorMessage('');
  }, []);

  useEffect(() => {
    return () => {
      submitCtrlRef.current?.abort();
    };
  }, []);

  // 已被终端或其他端处理后及时收起待答弹窗并说明双端恢复
  useEffect(() => {
    if (!open || !binding || submitting || currentUncertain) {
      return;
    }
    if (liveValidation.state === 'handled') {
      const wasSecret = binding.kind === 'secret';
      const goalRef = liveGoal?.id === binding.goalId ? `${binding.goalId} r${liveGoal.revision}` : binding.goalId;
      setOpen(false);
      setBinding(null);
      setErrorMessage('');
      onNotice(
        wasSecret
          ? `待答弹窗已自动收起：本机受信宿主已完成同一目标（${goalRef}）的凭据提交，双端已恢复原目标步骤；原输入草稿已保留。`
          : `待答弹窗已自动收起：${liveValidation.reason}已恢复原目标状态，原输入草稿已保留。`,
      );
    }
  }, [open, binding, submitting, currentUncertain, liveGoal, liveValidation, onNotice]);

  // 若目标中该待答问题已消失，自动清理对应 uncertain 标记
  useEffect(() => {
    if (!liveGoal) return;
    setUncertainByItem((prev) => {
      const entries = Object.entries(prev);
      let changed = false;
      const next: Record<string, UncertainQuestionCommand> = {};
      for (const [k, item] of entries) {
        if (item.binding.goalId === liveGoal.id) {
          const stillSame =
            liveGoal.pending_question?.id === item.binding.questionId &&
            liveGoal.pending_question?.question_revision === item.binding.questionRevision;
          if (!stillSame) {
            changed = true;
            continue;
          }
        }
        next[k] = item;
      }
      return changed ? next : prev;
    });
  }, [liveGoal]);

  const openQuestion = useCallback(
    (goal: BoardGoal, question: BoardQuestion) => {
      setNowMs(Date.now());
      setBinding(createQuestionBinding(sessionInstanceId, goal, question, workspaceId));
      setErrorMessage('');
      setOpen(true);
    },
    [sessionInstanceId, workspaceId],
  );

  const closeQuestion = useCallback(() => {
    if (submitting && submitCtrlRef.current && inFlightMetaRef.current) {
      const meta = inFlightMetaRef.current;
      submitCtrlRef.current.abort();
      submitCtrlRef.current = null;
      inFlightMetaRef.current = null;
      setSubmitting(false);
      setUncertainByItem((prev) => ({
        ...prev,
        [meta.key]: {
          commandId: meta.commandId,
          action: meta.action,
          summaryLabel: meta.summaryLabel,
          binding: meta.binding,
          answerPayload: meta.answerPayload,
          cancelReason: meta.cancelReason,
          reason: '本机已停止等待答复回执（后台可能已处理，不代表已取消），请只读核对最新状态。',
        },
      }));
      onNotice(`已停止本机等待答复回执（命令 ${meta.commandId}），请重新打开并只读核对。`);
    }
    setOpen(false);
    setErrorMessage('');
  }, [onNotice, submitting]);

  const executeQuestionCommand = useCallback(
    async (
      targetBinding: QuestionBinding,
      action: 'answer_question' | 'cancel_question',
      summaryLabel: string,
      options: {
        answerPayload?: QuestionAnswerPayload;
        cancelReason?: string;
        frozenCommandId?: string;
      },
    ) => {
      if (!canBoardApply) {
        setErrorMessage('当前网页会话未开放看板写入接口（ui.board.apply）。');
        return;
      }
      const isSecretTarget = String(targetBinding.kind ?? '').trim().toLowerCase() === 'secret';
      if (action === 'answer_question' && isSecretTarget) {
        setErrorMessage('网页受限通道禁止提交密码或密钥，请在本机受信宿主终端完成。');
        return;
      }

      const check = validateQuestionBindingAgainstLive(
        targetBinding,
        sessionInstanceId,
        liveGoal,
        Date.now(),
        workspaceId,
      );
      const allowExpiredUncertainCancel =
        action === 'cancel_question' &&
        check.state === 'expired' &&
        isSecretDeliveryUncertain({
          kind: targetBinding.kind,
          secret: liveGoal?.pending_question?.secret ?? targetBinding.secret ?? undefined,
        });
      if (check.state !== 'active' && !allowExpiredUncertainCancel) {
        setErrorMessage(check.reason);
        return;
      }

      const shouldContinuePresales = Boolean(
        action === 'answer_question' &&
          targetBinding.continuePresales &&
          targetBinding.suiteId === PRESALES_CUSTOMER_SERVICE_SUITE_ID &&
          (targetBinding.kind === 'single' ||
            targetBinding.kind === 'multi' ||
            targetBinding.kind === 'text') &&
          !targetBinding.score &&
          !targetBinding.secret &&
          options.answerPayload?.score_value === undefined &&
          options.answerPayload?.score_comment === undefined &&
          !options.answerPayload?.skipped,
      );

      const effectiveCancelReason =
        action === 'cancel_question' && isSecretTarget
          ? undefined
          : options.cancelReason?.trim() || undefined;
      const itemKey = questionKey(
        targetBinding.goalId,
        targetBinding.questionId,
        targetBinding.questionRevision,
      );
      const commandId =
        options.frozenCommandId ||
        nextCommandId(action === 'cancel_question' ? 'qcancel' : 'qans');
      const ctrl = new AbortController();
      let timedOut = false;
      const timer = window.setTimeout(() => {
        timedOut = true;
        ctrl.abort();
      }, requestTimeoutMs);
      submitCtrlRef.current = ctrl;
      inFlightMetaRef.current = {
        key: itemKey,
        commandId,
        action,
        summaryLabel,
        binding: targetBinding,
        answerPayload: options.answerPayload,
        cancelReason: effectiveCancelReason,
      };
      setSubmitting(true);
      setErrorMessage('');

      try {
        const out =
          action === 'cancel_question'
            ? await client.cancelBoardQuestion(
                {
                  command_id: commandId,
                  goal_id: targetBinding.goalId,
                  expected_revision: targetBinding.goalRevision,
                  question_id: targetBinding.questionId,
                  ...(effectiveCancelReason ? { reason: effectiveCancelReason } : {}),
                  expected_backend_instance_id: targetBinding.instanceId,
                },
                ctrl.signal,
              )
            : await client.answerBoardQuestion(
                {
                  command_id: commandId,
                  goal_id: targetBinding.goalId,
                  expected_revision: targetBinding.goalRevision,
                  question_id: targetBinding.questionId,
                  question_revision: targetBinding.questionRevision,
                  expected_backend_instance_id: targetBinding.instanceId,
                  ...(shouldContinuePresales ? { continue_presales: true } : {}),
                  ...(options.answerPayload ?? {}),
                },
                ctrl.signal,
              );

        if (ctrl.signal.aborted) return;

        if (out.instance_id && targetBinding.instanceId && out.instance_id !== targetBinding.instanceId) {
          onInstanceMismatch(out.instance_id);
          return;
        }
        const observedWorkspaceId = (out.workspace?.workspace_id ?? '').trim();
        if (observedWorkspaceId && targetBinding.workspaceId && observedWorkspaceId !== targetBinding.workspaceId) {
          setOpen(false);
          setBinding(null);
          setErrorMessage('');
          onNotice('检测到后台工作区与当前待答绑定不一致，已丢弃跨工作区回执；原输入草稿已保留。');
          void onReadOnlySync({ forceTaskGet: false, forceBoardGet: true });
          return;
        }

        const nextGoal = out.goals.find((g) => g.id === targetBinding.goalId) ?? null;
        const goalRef = nextGoal ? `目标 ${nextGoal.id} r${nextGoal.revision}` : `目标 ${targetBinding.goalId}`;

        clearUncertainForKey(itemKey);
        onBoardUpdate(out);
        setOpen(false);
        setBinding(null);
        setErrorMessage('');

        if (action === 'cancel_question') {
          if (isSecretTarget) {
            const wasUncertain = isSecretDeliveryUncertain({
              kind: targetBinding.kind,
              secret: liveGoal?.pending_question?.secret ?? targetBinding.secret ?? undefined,
            });
            onNotice(
              wasUncertain
                ? `已安全结束未确认凭据问题（${goalRef}，命令 ${commandId}，已归档为交付未确认，未标为已交付），原输入草稿已保留。`
                : `已取消凭据待答问题（${goalRef}，命令 ${commandId}，未提交凭据），原输入草稿已保留。`,
            );
          } else {
            onNotice(`已取消待答问题（${goalRef}，命令 ${commandId}），原输入草稿已保留。`);
          }
        } else if (shouldContinuePresales && nextGoal?.pending_question?.kind === 'score') {
          onNotice(
            `已提交答复「${summaryLabel}」（${goalRef}，命令 ${commandId}），原客服目标已生成待人工复核草稿并进入评分待答（未外发），原输入草稿已保留。`,
          );
        } else if (nextGoal?.pending_question) {
          onNotice(
            `已提交答复「${summaryLabel}」（${goalRef}，命令 ${commandId}），同一目标出现下一道待答问题，原输入草稿已保留。`,
          );
        } else if (shouldContinuePresales && out.presales?.summary) {
          onNotice(
            `已提交答复「${summaryLabel}」（${goalRef}，命令 ${commandId}）：${sanitizePresalesUserText(out.presales.summary)}，原输入草稿已保留。`,
          );
        } else if (nextGoal?.current_task?.task_id) {
          onNotice(
            `已提交答复「${summaryLabel}」（${goalRef}，命令 ${commandId}），正在恢复原目标步骤，原输入草稿已保留。`,
          );
          // 仅做只读任务同步以跟进原目标步骤恢复，绝不另开新目标或替代权限审批
          void onReadOnlySync({ forceTaskGet: true, forceBoardGet: false });
        } else {
          onNotice(
            `已提交答复「${summaryLabel}」（${goalRef}，命令 ${commandId}），已回到原目标步骤，原输入草稿已保留。`,
          );
        }
      } catch (err: unknown) {
        if (ctrl.signal.aborted && !timedOut) return;
        if (isBackendChangedError(err)) {
          setOpen(false);
          setBinding(null);
          return;
        }

        const rawMsg = timedOut
          ? `${action === 'cancel_question' ? '取消问题' : '提交答复'}等待回执超时（${Math.round(requestTimeoutMs / 1000)} 秒）`
          : formatProblemNotice(
              err,
              action === 'cancel_question' ? '取消问题失败。' : '提交答复失败。',
            );
        const msg = sanitizePresalesUserText(rawMsg) || rawMsg;
        if (!timedOut && isDefinitiveRejectionError(err)) {
          clearUncertainForKey(itemKey);
          setErrorMessage(msg);
          void onReadOnlySync({ forceTaskGet: false, forceBoardGet: true });
        } else if (timedOut || isUncertainCommandError(err)) {
          setUncertainByItem((prev) => ({
            ...prev,
            [itemKey]: {
              commandId,
              action,
              summaryLabel,
              binding: targetBinding,
              answerPayload: options.answerPayload,
              cancelReason: effectiveCancelReason,
              reason: `${msg}（后台是否已生效未知，禁止自动重发，请先只读核对最新状态。）`,
            },
          }));
          setErrorMessage('');
        } else {
          setErrorMessage(msg);
        }
      } finally {
        window.clearTimeout(timer);
        if (submitCtrlRef.current === ctrl) {
          submitCtrlRef.current = null;
        }
        if (inFlightMetaRef.current?.commandId === commandId) {
          inFlightMetaRef.current = null;
        }
        setSubmitting(false);
      }
    },
    [
      canBoardApply,
      clearUncertainForKey,
      client,
      liveGoal,
      onBoardUpdate,
      onInstanceMismatch,
      onNotice,
      onReadOnlySync,
      requestTimeoutMs,
      sessionInstanceId,
      workspaceId,
    ],
  );

  const submitAnswer = useCallback(
    (payload: QuestionAnswerPayload, summaryLabel: string) => {
      if (!binding || submitting || currentUncertain) {
        return;
      }
      void executeQuestionCommand(binding, 'answer_question', summaryLabel, {
        answerPayload: payload,
      });
    },
    [binding, currentUncertain, executeQuestionCommand, submitting],
  );

  const submitCancel = useCallback(
    (reason: string) => {
      if (!binding || submitting || currentUncertain) {
        return;
      }
      const isSecret = String(binding.kind ?? '').trim().toLowerCase() === 'secret';
      const isUncertainSecret =
        isSecret &&
        isSecretDeliveryUncertain({
          kind: binding.kind,
          secret: liveGoal?.pending_question?.secret ?? binding.secret ?? undefined,
        });
      void executeQuestionCommand(
        binding,
        'cancel_question',
        isUncertainSecret
          ? '安全结束未确认凭据问题'
          : isSecret
            ? '取消凭据待答问题'
            : '取消此待答问题',
        {
          cancelReason: isSecret ? undefined : reason.trim() || undefined,
        },
      );
    },
    [binding, currentUncertain, executeQuestionCommand, liveGoal, submitting],
  );

  // 结果未知或凭据转宿主场景下只读查验最新看板状态（绝不发写入请求）
  const verifyReadOnly = useCallback(async () => {
    if (!binding || verifying) {
      return;
    }
    const itemKey = questionKey(
      binding.goalId,
      binding.questionId,
      binding.questionRevision,
    );
    setVerifying(true);
    setErrorMessage('');
    setNowMs(Date.now());
    try {
      const res = await onReadOnlySync({
        forceTaskGet: Boolean(liveGoal?.current_task?.task_id),
        forceBoardGet: true,
      });
      if (res.instanceMismatch) {
        setOpen(false);
        setBinding(null);
        return;
      }
      const nextGoal = res.board?.goals.find((g) => g.id === binding.goalId) ?? liveGoal;
      const observedWorkspaceId = (res.board?.workspace?.workspace_id ?? workspaceId).trim();
      const check = validateQuestionBindingAgainstLive(
        binding,
        sessionInstanceId,
        nextGoal,
        Date.now(),
        observedWorkspaceId,
      );

      if (check.state === 'handled') {
        const wasSecret = binding.kind === 'secret';
        const goalRef = `${binding.goalId} r${nextGoal?.revision ?? binding.goalRevision}`;
        clearUncertainForKey(itemKey);
        setOpen(false);
        setBinding(null);
        onNotice(
          wasSecret
            ? `只读核对确认：本机受信宿主已完成同一目标（${goalRef}）的凭据提交，双端已恢复原目标步骤；原输入草稿已保留。`
            : `只读核对确认：${check.reason}已恢复原目标状态，原输入草稿已保留。`,
        );
        return;
      }

      if (!currentUncertain) {
        const nextPending = nextGoal?.pending_question ?? null;
        if (
          nextGoal &&
          nextPending &&
          nextPending.id === binding.questionId &&
          isSecretDeliveryUncertain(nextPending)
        ) {
          setBinding(createQuestionBinding(sessionInstanceId, nextGoal, nextPending, observedWorkspaceId));
          setErrorMessage(
            '只读核对结果：该凭据交付仍未收到接收方确认回执（系统已禁止重发）；请先向接收方核对状态，核实后可安全结束本题以允许另行发起。',
          );
          return;
        }
        // 凭据转宿主核对：若宿主尚未完成，保留提示
        setErrorMessage(
          check.state === 'active'
            ? '只读核对结果：该问题当前仍待完成，请在本机受信宿主终端完成后再次核对。'
            : check.reason,
        );
        return;
      }

      if (check.state === 'active') {
        setUncertainByItem((prev) => {
          const cur = prev[itemKey];
          if (!cur) return prev;
          return {
            ...prev,
            [itemKey]: {
              ...cur,
              verifiedAt: new Date().toISOString(),
              verifiedStillPending: true,
              verifiedSummary: `后台仍待答且修订未变（目标 r${nextGoal?.revision ?? binding.goalRevision}），未自动重发；如需继续可显式按原命令编号核对提交。`,
            },
          };
        });
        return;
      }

      setUncertainByItem((prev) => {
        const cur = prev[itemKey];
        if (!cur) return prev;
        return {
          ...prev,
          [itemKey]: {
            ...cur,
            verifiedAt: new Date().toISOString(),
            verifiedStillPending: false,
            verifiedSummary: check.reason,
          },
        };
      });
    } catch (err: unknown) {
      setErrorMessage(formatProblemNotice(err, '只读查验失败，请稍后重试。'));
    } finally {
      setVerifying(false);
    }
  }, [
    binding,
    clearUncertainForKey,
    currentUncertain,
    liveGoal,
    onNotice,
    onReadOnlySync,
    sessionInstanceId,
    verifying,
    workspaceId,
  ]);

  const retryUncertainSameCommand = useCallback(() => {
    if (!binding || !currentUncertain || !currentUncertain.verifiedStillPending || submitting || verifying) {
      return;
    }
    void executeQuestionCommand(
      currentUncertain.binding,
      currentUncertain.action,
      currentUncertain.summaryLabel,
      {
        answerPayload: currentUncertain.answerPayload,
        cancelReason: currentUncertain.cancelReason,
        frozenCommandId: currentUncertain.commandId,
      },
    );
  }, [binding, currentUncertain, executeQuestionCommand, submitting, verifying]);

  return {
    open,
    binding,
    liveValidation,
    submitting,
    verifying,
    errorMessage,
    uncertain: currentUncertain,
    openQuestion,
    closeQuestion,
    submitAnswer,
    submitCancel,
    verifyReadOnly,
    retryUncertainSameCommand,
    resetOnScopeOrLogout,
  };
}
