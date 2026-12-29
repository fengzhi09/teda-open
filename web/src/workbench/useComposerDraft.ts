import { useLayoutEffect, useRef, useState } from 'react';

export interface ComposerAttachment {
  id: string;
  name: string;
  kind: 'text' | 'image';
  mime: string;
  size: number;
  ref: string;
  content?: string;
  previewUrl?: string;
  note?: string;
}

interface Draft {
  text: string;
  attachments: ComposerAttachment[];
  missingAttachments?: boolean;
  storageUnavailable?: boolean;
}

const empty: Draft = { text: '', attachments: [] };

function load(key: string): Draft {
  if (!key) return empty;
  try {
    const raw = window.sessionStorage.getItem(key);
    if (!raw) return empty;
    const saved = JSON.parse(raw);
    if (typeof saved?.text === 'string') {
      return { text: saved.text, attachments: [], missingAttachments: saved.hasAttachments === true };
    }
  } catch {
    return { ...empty, storageUnavailable: true };
  }
  return empty;
}

function save(key: string, draft: Draft): Draft {
  const hasAttachments = draft.attachments.length > 0 || draft.missingAttachments;
  try {
    if (draft.text || hasAttachments) {
      window.sessionStorage.setItem(key, JSON.stringify({ text: draft.text, hasAttachments }));
    } else {
      window.sessionStorage.removeItem(key);
    }
    return { ...draft, storageUnavailable: false };
  } catch {
    return { ...draft, storageUnavailable: true };
  }
}

export function useComposerDraft(instanceId: string, workspaceId: string, goalId: string) {
  const key = instanceId && workspaceId ? 'teda.l3.draft.v1:' + JSON.stringify([instanceId, workspaceId, goalId]) : '';
  const byGoal = useRef(new Map<string, Draft>());
  const activeKey = useRef('');
  const [draft, setDraft] = useState(empty);

  useLayoutEffect(() => {
    activeKey.current = key;
    const next = byGoal.current.get(key) ?? load(key);
    byGoal.current.set(key, next);
    setDraft(next);
  }, [key]);

  // 文件读取和提交回执可能晚于目标切换，只修改原目标的草稿。
  function update(change: (previous: Draft) => Draft) {
    if (!key) return;
    const current = byGoal.current.get(key) ?? empty;
    const next = change(current);
    if (next === current) return;
    const saved = save(key, next);
    byGoal.current.set(key, saved);
    if (activeKey.current === key) setDraft(saved);
  }

  return {
    draft,
    update,
    clearSubmitted: () => update(previous => previous === draft ? empty : previous),
  };
}
