import { useSyncExternalStore } from 'react';
import type {
  InteractionAction,
  InteractionControlRef,
  InteractionDeliveryMode,
  InteractionDeliveryVerification,
  InteractionTargetRef,
} from '../api/types';

export interface DeliveryGrantPreset {
  mode: InteractionDeliveryMode;
  deliveryId: string;
  deliveryVersion: number;
  previewPath?: string;
  driverId?: string;
  practiceWindow?: boolean;
}

export interface DeliveryProposePreset {
  mode: InteractionDeliveryMode;
  deliveryId: string;
  deliveryVersion: number;
  previewPath?: string;
  driverId?: string;
  action?: InteractionAction;
  control?: InteractionControlRef;
}

export interface InteractionDeliveryContextSnapshot {
  goalId: string;
  deliveryVerifications: InteractionDeliveryVerification[];
  boundTargets: InteractionTargetRef[];
  safeControls: InteractionControlRef[];
  grantPreset: DeliveryGrantPreset | null;
  proposePreset: DeliveryProposePreset | null;
}

const EMPTY_SNAPSHOT: InteractionDeliveryContextSnapshot = {
  goalId: '',
  deliveryVerifications: [],
  boundTargets: [],
  safeControls: [],
  grantPreset: null,
  proposePreset: null,
};

const snapshotsByGoal = new Map<string, InteractionDeliveryContextSnapshot>();
const listeners = new Set<() => void>();

function emitChange(): void {
  for (const listener of listeners) {
    listener();
  }
}

export function getInteractionDeliveryContext(
  goalId: string | null | undefined,
): InteractionDeliveryContextSnapshot {
  if (!goalId) return EMPTY_SNAPSHOT;
  return snapshotsByGoal.get(goalId) ?? EMPTY_SNAPSHOT;
}

export function updateInteractionDeliveryContext(
  goalId: string,
  patch: Partial<Omit<InteractionDeliveryContextSnapshot, 'goalId'>>,
): void {
  if (!goalId) return;
  const prev = snapshotsByGoal.get(goalId) ?? { ...EMPTY_SNAPSHOT, goalId };
  const next: InteractionDeliveryContextSnapshot = {
    ...prev,
    ...patch,
    goalId,
  };
  snapshotsByGoal.set(goalId, next);
  emitChange();
}

export function clearInteractionDeliveryContext(goalId?: string | null): void {
  if (!goalId) {
    if (snapshotsByGoal.size === 0) return;
    snapshotsByGoal.clear();
    emitChange();
    return;
  }
  if (!snapshotsByGoal.has(goalId)) return;
  snapshotsByGoal.delete(goalId);
  emitChange();
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

export function useInteractionDeliveryContext(
  goalId: string | null | undefined,
): InteractionDeliveryContextSnapshot {
  return useSyncExternalStore(
    subscribe,
    () => getInteractionDeliveryContext(goalId),
    () => EMPTY_SNAPSHOT,
  );
}
