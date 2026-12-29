import type {
  BoardGoal, TaskDeliveryBindingOut, TaskDeliveryPreviewFileOut, TaskDeliveryPreviewReadOut, TaskDetailOut,
} from '../api/types';
import { currentCodingDelivery } from '../components/deliveryReview';

// 看板的 run_id 是委托编号。实际执行编号由独验回执和任务的当前运行给出。
export function frozenDelivery(task: TaskDetailOut, goal: BoardGoal | null, instanceId: string) {
  const run = task.runs?.[0]?.run;
  const sop = task.coding_sop;
  const delivery = currentCodingDelivery(goal);
  const evidence = delivery?.review?.evidence;
  const patch = task.artifacts?.find(a => a.kind === 'patch' && a.run === run);
  if (!instanceId || task.instance_id !== instanceId || !goal?.id || !task.workspace_ref || !run ||
      task.stage !== 'succeeded' || goal.current_task?.task_id !== task.task_id ||
      !sop?.deliverable || sop.auto_merged || sop.goal_id !== goal.id || !sop.goal_revision ||
      !patch?.candidate_id || !patch.patch_digest || patch.patch_digest !== sop.patch_digest ||
      !patch.tree_digest || !patch.baseline_digest || !sop.snapshot_digest ||
      evidence?.verdict !== 'verified' || !evidence.verifier_digest ||
      (task.verifier_digest && task.verifier_digest !== evidence.verifier_digest) ||
      evidence.run_id !== run || evidence.candidate_id !== patch.candidate_id ||
      evidence.patch_digest !== patch.patch_digest || evidence.snapshot_digest !== sop.snapshot_digest ||
      !evidence.report_digest || !evidence.report_ref || evidence.report_ref !== task.verification?.report_ref ||
      evidence.verifier_digest !== task.verification?.verifier_digest || task.verification?.verdict !== 'verified' ||
      delivery?.status === 'withdrawn') return null;
  return {
    request: {
      expected_backend_instance_id: instanceId,
      task_id: task.task_id,
      expected_goal_id: goal.id,
      expected_workspace_ref: task.workspace_ref,
      expected_run: run,
      expected_candidate_id: patch.candidate_id,
      expected_patch_digest: patch.patch_digest,
      expected_verifier_digest: evidence.verifier_digest,
    },
    goalRevision: sop.goal_revision,
    baselineDigest: patch.baseline_digest,
    treeDigest: patch.tree_digest,
    snapshotDigest: sop.snapshot_digest,
    reportDigest: evidence.report_digest,
  };
}

export type FrozenDelivery = NonNullable<ReturnType<typeof frozenDelivery>>;

export function checkCopy(delivery: FrozenDelivery, result: { instance_id: string; binding: TaskDeliveryBindingOut }) {
  const { request } = delivery;
  const b = result.binding;
  if (result.instance_id !== request.expected_backend_instance_id || !b?.read_only ||
      b.copy_kind !== 'frozen_candidate' || b.task_id !== request.task_id ||
      b.goal_id !== request.expected_goal_id || b.goal_revision !== delivery.goalRevision ||
      b.workspace_ref !== request.expected_workspace_ref || b.run !== request.expected_run ||
      b.candidate_id !== request.expected_candidate_id || b.patch_digest !== request.expected_patch_digest ||
      b.verifier_digest !== request.expected_verifier_digest || b.snapshot_digest !== delivery.snapshotDigest ||
      b.baseline_digest !== delivery.baselineDigest || b.tree_digest !== delivery.treeDigest) {
    throw new Error('独立副本与当前目标或验收版本不一致，请返回原任务重新核对。');
  }
}

export async function checkDigest(text: string, expected: string) {
  if (!globalThis.crypto?.subtle) throw new Error('无法核对文件摘要，请在本机或安全连接中打开。');
  const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(text));
  const actual = Array.from(new Uint8Array(digest), byte => byte.toString(16).padStart(2, '0')).join('');
  if (actual !== expected) throw new Error('内容与登记的 SHA-256 摘要不一致，已停止读取。');
}

export async function checkFile(delivery: FrozenDelivery, entry: TaskDeliveryPreviewFileOut, result: TaskDeliveryPreviewReadOut) {
  checkCopy(delivery, result);
  const { file, data } = result;
  if (!result.eof || !file || file.binary || !file.in_allowed_scope || !file.changed ||
      file.file_ref !== entry.file_ref || file.rel_path !== entry.rel_path ||
      file.sha256 !== entry.sha256 || file.size !== entry.size ||
      typeof data !== 'string' || data.includes('\0') || new TextEncoder().encode(data).length !== entry.size) {
    throw new Error('未取回清单中的完整文本，请重新核对原任务。');
  }
  await checkDigest(data, entry.sha256);
}
