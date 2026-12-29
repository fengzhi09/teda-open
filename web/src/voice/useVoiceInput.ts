import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { WebAPIError } from '../api/client';
import type { TedaWebClient } from '../api/client';
import type { WebSessionOut } from '../api/types';
import { canRecordVoice, recordVoice } from './recording';

export interface VoiceTarget {
  binding: string;
  label: string;
  client: TedaWebClient;
  session: WebSessionOut;
  workspaceId: string;
  draft: string;
  setDraft: (text: string) => void;
}

interface VoiceOperation {
  controller: AbortController;
  stop?: () => void;
  sending: boolean;
}

type VoiceState =
  | { kind: 'idle'; notice?: string; error?: boolean }
  | { kind: 'permission' | 'recording' | 'transcribing'; label: string }
  | { kind: 'held'; target: VoiceTarget; text: string };

function sameTarget(current: VoiceTarget | null, original: VoiceTarget): current is VoiceTarget {
  return current?.binding === original.binding && current.client === original.client &&
    current.session.csrf === original.session.csrf && current.workspaceId === original.workspaceId;
}

function appendTranscript(draft: string, text: string): string {
  return draft && !draft.endsWith('\n') ? draft + '\n' + text : draft + text;
}

function voiceError(error: unknown): string {
  if (error instanceof WebAPIError) return error.message;
  if (error instanceof DOMException && error.name === 'NotAllowedError') return '麦克风权限未授予。';
  if (error instanceof DOMException && error.name === 'NotFoundError') return '未找到可用的麦克风。';
  return '语音输入未完成，请检查麦克风或稍后重试。';
}

export function useVoiceInput(target: VoiceTarget | null, visible: boolean) {
  const [state, setState] = useState<VoiceState>({ kind: 'idle' });
  const currentTarget = useRef(target);
  const editCount = useRef(0);
  const composing = useRef(false);
  const operation = useRef<VoiceOperation | null>(null);

  useLayoutEffect(() => { currentTarget.current = target; }, [target]);

  const abort = useCallback(() => {
    const active = operation.current;
    operation.current = null;
    active?.controller.abort();
  }, []);

  useEffect(() => () => abort(), [abort]);
  useEffect(() => {
    if (!visible && operation.current && !operation.current.sending) {
      abort();
      setState({ kind: 'idle', notice: '录音已取消。' });
    }
  }, [visible, abort]);

  const cancel = () => {
    abort();
    setState({ kind: 'idle', notice: '语音输入已取消。' });
  };

  const start = () => {
    const original = currentTarget.current;
    if (!original || operation.current || state.kind === 'held' || !canRecordVoice()) return;
    const editAtStart = editCount.current;
    const active: VoiceOperation = {
      controller: new AbortController(), sending: false,
    };
    const { signal } = active.controller;
    operation.current = active;
    setState({ kind: 'permission', label: original.label });

    void (async () => {
      let timeout: number | undefined;
      let timedOut = false;
      try {
        const pcm = await recordVoice(signal, stop => {
          active.stop = stop;
          setState({ kind: 'recording', label: original.label });
        });
        signal.throwIfAborted();
        if (!pcm) throw new WebAPIError(422, 'NoSpeech', '未录到语音，请重新录音。');
        active.sending = true;
        setState({ kind: 'transcribing', label: original.label });
        timeout = window.setTimeout(() => {
          timedOut = true;
          active.controller.abort();
        }, 80_000);
        const text = await original.client.transcribeVoice(
          original.session, original.workspaceId, pcm, signal,
        );
        if (operation.current !== active || signal.aborted) return;
        const current = currentTarget.current;
        if (sameTarget(current, original) && current.draft === original.draft &&
            editCount.current === editAtStart && !composing.current) {
          current.setDraft(appendTranscript(current.draft, text));
          setState({ kind: 'idle', notice: '转写已填入草稿。' });
        } else {
          setState({ kind: 'held', target: original, text });
        }
      } catch (error) {
        if (operation.current === active && (!signal.aborted || timedOut)) {
          setState({ kind: 'idle', notice: timedOut ? '本机转写超时，请重新录音。' : voiceError(error), error: true });
        }
      } finally {
        clearTimeout(timeout);
        if (operation.current === active) operation.current = null;
      }
    })();
  };

  return {
    state,
    canStart: Boolean(target) && canRecordVoice() && state.kind === 'idle',
    start,
    cancel,
    stop: () => operation.current?.stop?.(),
    noteEdit: () => { editCount.current += 1; },
    setComposing: useCallback((value: boolean) => {
      composing.current = value;
      if (value) editCount.current += 1;
    }, []),
    canInsert: state.kind === 'held' && sameTarget(target, state.target),
    insert: () => {
      const current = currentTarget.current;
      if (state.kind !== 'held' || !sameTarget(current, state.target) || composing.current) return;
      current.setDraft(appendTranscript(current.draft, state.text));
      setState({ kind: 'idle', notice: '转写已填入草稿。' });
    },
    dismiss: () => setState({ kind: 'idle' }),
  };
}

export type VoiceInput = ReturnType<typeof useVoiceInput>;
