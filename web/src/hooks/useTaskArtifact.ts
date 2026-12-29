import { useCallback, useLayoutEffect, useRef, useState } from 'react';
import { buildArtifactReadBinding, type TedaWebClient } from '../api/client';
import type { ArtifactReadBinding, ArtifactsGetOut, TaskDetailOut } from '../api/types';
import { resolveExpectedRun } from '../taskSteer/taskSteerUtils';

export function useTaskArtifact(
  client: TedaWebClient,
  activeTaskId: string | null,
  taskDetail: TaskDetailOut | null,
  taskDetailById: Record<string, TaskDetailOut>,
  goalId: string | null,
  canReadTask: (taskId: string) => boolean,
) {
  const [artifact, setArtifact] = useState<ArtifactsGetOut | null>(null);
  const [artifactLoading, setArtifactLoading] = useState(false);
  const [artifactError, setArtifactError] = useState('');
  const inFlight = useRef<AbortController | null>(null);
  const currentAccess = useRef(canReadTask);
  useLayoutEffect(() => {
    currentAccess.current = canReadTask;
  }, [canReadTask]);

  const resetArtifact = useCallback(() => {
    inFlight.current?.abort();
    inFlight.current = null;
    setArtifact(null);
    setArtifactError('');
    setArtifactLoading(false);
  }, []);

  const run = resolveExpectedRun(taskDetail);
  useLayoutEffect(() => {
    resetArtifact();
    return () => inFlight.current?.abort();
  }, [activeTaskId, goalId, run, client, resetArtifact]);

  const handleLoadArtifact = useCallback(
    async (taskId: string, ref: string, binding?: ArtifactReadBinding) => {
      if (!canReadTask(taskId)) return;
      resetArtifact();
      const ctrl = new AbortController();
      inFlight.current = ctrl;
      setArtifactLoading(true);
      try {
        const detail = taskDetailById[taskId] ?? (taskDetail?.task_id === taskId ? taskDetail : null);
        const derived = buildArtifactReadBinding({
          ref,
          expectedRun: resolveExpectedRun(detail),
          expectedPatchDigest: detail?.coding_sop?.patch_digest,
          expectedVerifierDigest: ref.startsWith('report/')
            ? detail?.verification?.verifier_digest
            : undefined,
        });
        const out = await client.getArtifact({
          task_id: taskId,
          ref,
          offset: 0,
          expected_run: binding?.expected_run || derived.expected_run,
          expected_candidate_id: binding?.expected_candidate_id || derived.expected_candidate_id,
          expected_patch_digest: binding?.expected_patch_digest || derived.expected_patch_digest,
          expected_verifier_digest: binding?.expected_verifier_digest || derived.expected_verifier_digest,
        }, ctrl.signal);
        if (!ctrl.signal.aborted && out.task_id === taskId && currentAccess.current(taskId)) {
          setArtifact(out);
        }
      } catch (err: unknown) {
        if (!ctrl.signal.aborted && currentAccess.current(taskId)) {
          setArtifactError(err instanceof Error ? err.message : '读取产物失败。');
        }
      } finally {
        if (inFlight.current === ctrl) {
          inFlight.current = null;
          setArtifactLoading(false);
        }
      }
    },
    [canReadTask, client, resetArtifact, taskDetail, taskDetailById],
  );

  const visibleArtifact = artifact && canReadTask(artifact.task_id) ? artifact : null;
  return { artifact: visibleArtifact, artifactLoading, artifactError, resetArtifact, handleLoadArtifact };
}
