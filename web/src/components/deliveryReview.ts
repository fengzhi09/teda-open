import type { BoardDelivery, BoardDeliveryReview, BoardGoal } from '../api/types';

export function currentCodingDelivery(goal?: BoardGoal | null): BoardDelivery | undefined {
  const taskId = goal?.current_task?.task_id;
  if (!taskId) return undefined;
  return latestReviewDelivery(goal, delivery => delivery.kind === 'coding_patch' && delivery.task_id === taskId);
}

export function currentReviewDelivery(goal?: BoardGoal | null): BoardDelivery | undefined {
  return goal?.suite?.suite_id === 'teda/customer-service'
    ? latestReviewDelivery(goal, delivery => delivery.kind === 'presales_draft')
    : currentCodingDelivery(goal);
}

function latestReviewDelivery(goal: BoardGoal | null | undefined, matches: (delivery: BoardDelivery) => boolean) {
  let latest: BoardDelivery | undefined;
  for (const delivery of goal?.deliveries ?? []) {
    if (matches(delivery) && (!latest || delivery.version >= latest.version)) latest = delivery;
  }
  return latest;
}

export function deliveryReviewLabel(status?: BoardDeliveryReview['status']): string {
  switch (status) {
    case 'accepted': return '用户已接受';
    case 'returned': return '用户已退回';
    case 'blocked': return '交付复核受阻';
    case 'pending': return '待你复核';
    default: return '用户验收未记录';
  }
}
