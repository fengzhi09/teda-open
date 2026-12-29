import { useEffect, useState } from 'react';
import type { TedaWebClient } from '../api/client';
import type { TaskDetailOut } from '../api/types';

interface TaskFocusOptions {
  client: TedaWebClient;
  instanceId: string;
  taskId: string | null;
  canTasksGet: boolean;
  createController: () => AbortController;
  releaseController: (controller: AbortController) => void;
  onDetail: (detail: TaskDetailOut) => void;
  onInstanceMismatch: (observedInstance: string) => void;
}

export function useTaskFocus({
  client, instanceId, taskId, canTasksGet,
  createController, releaseController, onDetail, onInstanceMismatch,
}: TaskFocusOptions) {
  const [taskLoading, setTaskLoading] = useState(false);
  const [taskError, setTaskError] = useState('');

  useEffect(() => {
    setTaskError('');
    setTaskLoading(false);
    if (!taskId || !canTasksGet) return;
    const ctrl = createController();
    let disposed = false;
    const load = async () => {
      try {
        setTaskLoading(true);
        const detail = await client.getTask(taskId, ctrl.signal);
        if (ctrl.signal.aborted || detail.task_id !== taskId) return;
        if (detail.instance_id && instanceId && detail.instance_id !== instanceId) {
          onInstanceMismatch(detail.instance_id);
          return;
        }
        onDetail(detail);
      } catch (err: unknown) {
        if (!ctrl.signal.aborted && taskId) {
          setTaskError(err instanceof Error ? err.message : '加载任务详情失败。');
        }
      } finally {
        releaseController(ctrl);
        if (!disposed) setTaskLoading(false);
      }
    };
    void load();
    return () => {
      disposed = true;
      ctrl.abort();
    };
  }, [
    client, instanceId, taskId, canTasksGet,
    createController, releaseController, onDetail, onInstanceMismatch,
  ]);

  return { taskLoading, taskError };
}
