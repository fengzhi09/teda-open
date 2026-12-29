import { useCallback, useEffect, useRef, useState } from 'react';
import { WebAPIError, normalizeProblemCode, type TedaWebClient, type WebProjectDraftEntry, type WebProjectDraftOut, type WebProjectDraftRequest } from '../api/client';
import type { WebSessionOut } from '../api/types';
import { getRouteWindowId, readBoardField, removeBoardField, writeBoardField } from './useGoalRouting';

export interface BoardDraftScope {
  client: TedaWebClient;
  session: WebSessionOut;
  workspaceId: string;
  entry: WebProjectDraftEntry;
  advisorId: string;
  goalId: string;
  goalRevision: number;
}

export type BoardDraftPhase = 'idle' | 'loading' | 'empty' | 'saved' | 'unsaved' | 'saving' | 'error' | 'denied' | 'changed';

export interface BoardDraftState {
  phase: BoardDraftPhase;
  message: string;
}

export interface BoardDraftSendToken {
  scope: BoardDraftScope;
  scopeKey: string;
  revision: number;
  editVersion: number;
}

const EMPTY_STATE: BoardDraftState = { phase: 'idle', message: '' };

function unassignedKey(scope: BoardDraftScope) {
  return 'unassigned:' + JSON.stringify([getRouteWindowId(), scope.session.instance_id,
    scope.workspaceId, scope.entry, scope.goalId, scope.goalRevision]);
}

function isHiddenError(error: WebAPIError): boolean {
  const code = normalizeProblemCode(error.code);
  return error.status === 401 || error.status === 403 || error.status === 404 ||
    (error.status === 409 && (code === 'revisionmismatch' || code === 'backendchanged'));
}

/**
 * 总看板宿主草稿。正文只在当前页面内存与宿主短期内存之间流动，不写浏览器持久存储。
 * 每次写入都以读回的编辑版本为前提；迟到响应、旧范围回执和注销后的响应都不会覆盖当前页。
 */
export function useBoardDraft(scope: BoardDraftScope | null, active: boolean) {
  const [text, setText] = useState('');
  const [revision, setRevision] = useState(0);
  const [loadedKey, setLoadedKey] = useState('');
  const [state, setState] = useState<BoardDraftState>(EMPTY_STATE);
  const scopeRef = useRef(scope);
  scopeRef.current = scope;
  const activeRef = useRef(active);
  activeRef.current = active;
  const textRef = useRef('');
  const revisionRef = useRef(0);
  const tokenRef = useRef(0);
  const editVersionRef = useRef(0);
  const ackedRef = useRef<{ revision: number; text: string; version: number }>({ revision: 0, text: '', version: 0 });
  const savingRef = useRef(false);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const controllerRef = useRef<AbortController | null>(null);
  const consumeRef = useRef<BoardDraftSendToken | null>(null);
  const sendTokensRef = useRef<Set<BoardDraftSendToken>>(new Set());
  const editedRef = useRef(false);
  const restoredRef = useRef(false);
  const consumedRef = useRef<{ editVersion: number; text: string } | null>(null);
  const frozenRevisionsRef = useRef<Map<number, { text: string; revision: number }>>(new Map());
  const mountedRef = useRef(true);

  const scopeKey = scope && active
    ? JSON.stringify([scope.session.instance_id, scope.workspaceId, scope.entry, getRouteWindowId(), scope.advisorId,
      scope.goalId, scope.goalRevision, scope.session.expires_at, scope.session.csrf])
    : '';
  const scopeKeyRef = useRef(scopeKey);
  scopeKeyRef.current = scopeKey;

  const stop = useCallback(() => {
    tokenRef.current += 1;
    if (timerRef.current) {
      clearTimeout(timerRef.current);
      timerRef.current = null;
    }
    controllerRef.current?.abort();
    controllerRef.current = null;
    savingRef.current = false;
    consumeRef.current = null;
    editedRef.current = false;
    restoredRef.current = false;
  }, []);

  const resetLocal = useCallback(() => {
    textRef.current = '';
    revisionRef.current += 1;
    setText('');
    setRevision(revisionRef.current);
  }, []);

  const deleteOriginalScope = useCallback(async (token: Pick<BoardDraftSendToken, 'scope' | 'editVersion'>) => {
    if (token.editVersion <= 0) return;
    try {
      await token.scope.client.projectDraft(token.scope.session, token.scope.workspaceId, {
        entry: token.scope.entry, op: 'delete', edit_version: token.editVersion, tab_locator: getRouteWindowId(),
        advisor_id: token.scope.advisorId, goal_id: token.scope.goalId, goal_revision: token.scope.goalRevision,
      });
    } catch { /* 原范围已失效或已有更新稿，保留较新内容。 */ }
  }, []);

  const request = useCallback(async (
    current: BoardDraftScope,
    token: number,
    body: { op: WebProjectDraftRequest['op']; edit_version?: number; text?: string; command_id?: string },
  ): Promise<WebProjectDraftOut | null> => {
    const controller = new AbortController();
    controllerRef.current = controller;
    try {
      const out = await current.client.projectDraft(current.session, current.workspaceId, {
        ...body,
        entry: current.entry,
        tab_locator: getRouteWindowId(),
        advisor_id: current.advisorId,
        goal_id: current.goalId,
        goal_revision: current.goalRevision,
      }, controller.signal);
      if (!mountedRef.current || tokenRef.current !== token) return null;
      return out;
    } catch (error) {
      if (controller.signal.aborted || tokenRef.current !== token || !mountedRef.current) return null;
      throw error;
    } finally {
      if (controllerRef.current === controller) controllerRef.current = null;
    }
  }, []);

  const hideFor = useCallback((error: WebAPIError) => {
    const code = normalizeProblemCode(error.code);
    if (timerRef.current) {
      clearTimeout(timerRef.current);
      timerRef.current = null;
    }
    consumeRef.current = null;
    sendTokensRef.current.clear();
    consumedRef.current = null;
    frozenRevisionsRef.current.clear();
    editVersionRef.current = 0;
    ackedRef.current = { revision: 0, text: '', version: 0 };
    resetLocal();
    if (error.status === 401 || error.status === 403) {
      setState({ phase: 'denied', message: '当前会话无权访问或已注销，草稿已隐藏。' });
    } else if (error.status === 409 && code === 'revisionmismatch') {
      setState({ phase: 'changed', message: '原目标版本已变化，未核对的草稿已隐藏，请重新核对目标。' });
    } else if (error.status === 404) {
      setState({ phase: 'changed', message: '原目标已不可用，草稿已隐藏。' });
    } else {
      setState({ phase: 'changed', message: '后台实例已变动或交接尚未核验，草稿已隐藏，请重新加载页面。' });
    }
  }, [resetLocal]);

  const freezePending = useCallback(async (commandId: string): Promise<{ editVersion: number; text: string } | null> => {
    const current = scopeRef.current;
    if (!current || !activeRef.current || current.entry !== 'board_pending' || !mountedRef.current || !commandId) return null;
    const textNow = textRef.current;
    if (!textNow) return null;
    const startKey = scopeKeyRef.current;
    const startRevision = revisionRef.current;
    if (timerRef.current) {
      clearTimeout(timerRef.current);
      timerRef.current = null;
    }
    controllerRef.current?.abort();
    const controller = new AbortController();
    controllerRef.current = controller;
    savingRef.current = false;
    tokenRef.current += 1;
    const token = tokenRef.current;
    try {
      const out = await current.client.projectDraft(current.session, current.workspaceId, {
        entry: current.entry, op: 'freeze', tab_locator: getRouteWindowId(),
        advisor_id: current.advisorId, goal_id: current.goalId, goal_revision: current.goalRevision,
        command_id: commandId, edit_version: editVersionRef.current, text: textNow,
      }, controller.signal);
      if (!mountedRef.current || controller.signal.aborted || tokenRef.current !== token) return null;
      if (scopeKeyRef.current !== startKey) {
        return { editVersion: out.edit_version, text: textNow };
      }
      editVersionRef.current = out.edit_version;
      frozenRevisionsRef.current.set(out.edit_version, { text: textNow, revision: startRevision });
      if (revisionRef.current === startRevision && textRef.current === textNow) {
        ackedRef.current = { revision: startRevision, text: textNow, version: out.edit_version };
        if (out.has_draft && out.text === textNow) setState({ phase: 'saved', message: '已保存到宿主草稿。' });
      } else {
        ackedRef.current = { ...ackedRef.current, version: Math.max(ackedRef.current.version, out.edit_version) };
        schedulePumpRef.current?.(0);
      }
      return { editVersion: out.edit_version, text: textNow };
    } catch (error) {
      if (controller.signal.aborted || tokenRef.current !== token || !mountedRef.current) return null;
      if (error instanceof WebAPIError && isHiddenError(error)) {
        hideFor(error);
        return null;
      }
      setState({ phase: 'error', message: '冻结草稿失败，内容仅在本页，尚未确认。' });
      return null;
    } finally {
      if (controllerRef.current === controller) controllerRef.current = null;
    }
  }, [hideFor]);

  const applyFrozenConsumed = useCallback((editVersion: number, text: string, scopeKey?: string) => {
    const current = scopeRef.current;
    if (!current || current.entry !== 'board_pending' || editVersion <= 0 || !text) return;
    if (scopeKey !== undefined && scopeKeyRef.current !== scopeKey) return;
    const frozen = frozenRevisionsRef.current.get(editVersion);
    if (frozen) {
      if (frozen.text !== text || frozen.revision !== revisionRef.current || textRef.current !== text) return;
    } else if (textRef.current !== '' || editVersionRef.current !== 0) {
      if (textRef.current !== text || editVersionRef.current !== editVersion) return;
    }
    consumedRef.current = { editVersion, text };
    if (timerRef.current) {
      clearTimeout(timerRef.current);
      timerRef.current = null;
    }
    controllerRef.current?.abort();
    controllerRef.current = null;
    savingRef.current = false;
    tokenRef.current += 1;
    editVersionRef.current = editVersion;
    resetLocal();
    ackedRef.current = { revision: revisionRef.current, text: '', version: editVersion };
    setState({ phase: 'empty', message: '已发送，草稿已清理。' });
  }, [resetLocal]);

  const finishConsume = useCallback(async (current: BoardDraftScope, guardToken: number) => {
    const sent = consumeRef.current;
    if (sent === null || savingRef.current) return;
    consumeRef.current = null;
    sendTokensRef.current.delete(sent);
    if (sent.scopeKey !== scopeKeyRef.current || revisionRef.current !== sent.revision) return;
    const version = editVersionRef.current;
    if (version === 0 || ackedRef.current.revision !== sent.revision) {
      // 宿主没有已确认的旧稿，只需清理本页内存。
      editVersionRef.current = 0;
      ackedRef.current = { revision: revisionRef.current, text: '', version: 0 };
      resetLocal();
      setState({ phase: 'empty', message: '已发送，草稿已清理。' });
      return;
    }
    savingRef.current = true;
    try {
      const out = await request(current, guardToken, { op: 'delete', edit_version: version });
      if (!out) return;
      editVersionRef.current = out.edit_version;
      if (scopeKeyRef.current === sent.scopeKey && revisionRef.current === sent.revision) {
        ackedRef.current = { revision: revisionRef.current, text: '', version: out.edit_version };
        resetLocal();
        setState({ phase: 'empty', message: '已发送，宿主草稿已清理。' });
      } else if (revisionRef.current !== sent.revision) {
        ackedRef.current = { revision: ackedRef.current.revision, text: '', version: out.edit_version };
        schedulePumpRef.current?.(0);
      }
    } catch (error) {
      if (error instanceof WebAPIError && isHiddenError(error)) hideFor(error);
      else if (error instanceof WebAPIError && error.status === 409 && normalizeProblemCode(error.code) === 'conflict') {
        setState({ phase: 'error', message: '发送已受理，但宿主已有更新草稿，已保留较新内容。' });
      } else {
        setState({ phase: 'error', message: '发送已受理，但宿主草稿尚未清理。' });
      }
    } finally {
      if (tokenRef.current === guardToken) savingRef.current = false;
    }
  }, [hideFor, request, resetLocal]);

  const pump = useCallback(async (token: number) => {
    const current = scopeRef.current;
    if (!current || !activeRef.current || tokenRef.current !== token || savingRef.current || !mountedRef.current) return;
    if (consumeRef.current !== null) {
      await finishConsume(current, token);
      return;
    }
    const textNow = textRef.current;
    const revNow = revisionRef.current;
    if (ackedRef.current.text === textNow && ackedRef.current.revision === revNow && editVersionRef.current > 0) {
      setState({ phase: 'saved', message: '已保存到宿主草稿。' });
      return;
    }
    savingRef.current = true;
    setState({ phase: 'saving', message: '正在保存草稿…' });
    try {
      const nextVersion = Math.max(editVersionRef.current, ackedRef.current.version) + 1;
      const out = await request(current, token, { op: 'upsert', edit_version: nextVersion, text: textNow });
      if (!out) return;
      if (!current.advisorId) {
        if (out.has_draft) writeBoardField(unassignedKey(current), true);
        else removeBoardField(unassignedKey(current));
      }
      if (tokenRef.current === token) savingRef.current = false;
      editVersionRef.current = out.edit_version;
      ackedRef.current = { revision: revNow, text: textNow, version: out.edit_version };
      for (const item of sendTokensRef.current) {
        if (item.scopeKey === scopeKeyRef.current && item.revision === revNow && item.editVersion < out.edit_version) {
          item.editVersion = out.edit_version;
        }
      }
      if (consumeRef.current !== null) {
        await finishConsume(current, token);
        return;
      }
      if (textRef.current === textNow && revisionRef.current === revNow) {
        setState({ phase: 'saved', message: '已保存到宿主草稿。' });
      } else {
        setState({ phase: 'unsaved', message: '有新编辑尚未确认保存。' });
        schedulePumpRef.current?.(350);
      }
    } catch (error) {
      if (tokenRef.current !== token) return;
      savingRef.current = false;
      if (error instanceof WebAPIError) {
        if (isHiddenError(error)) {
          hideFor(error);
          return;
        }
        if (error.status === 409 && normalizeProblemCode(error.code) === 'conflict') {
          // 先读回核对已有记录与版本，再决定是否覆盖，不盲目压过更新稿。
          try {
            const verified = await request(current, token, { op: 'read' });
            if (!verified) return;
            editVersionRef.current = Math.max(editVersionRef.current, verified.edit_version);
            ackedRef.current = { revision: ackedRef.current.revision, text: '', version: verified.edit_version };
            if (textRef.current === textNow && revisionRef.current === revNow && verified.has_draft && verified.text === textNow) {
              ackedRef.current = { revision: revNow, text: textNow, version: verified.edit_version };
              setState({ phase: 'saved', message: '已保存到宿主草稿。' });
            } else {
              schedulePumpRef.current?.(0);
            }
          } catch (verifyError) {
            if (tokenRef.current !== token) return;
            if (verifyError instanceof WebAPIError && isHiddenError(verifyError)) hideFor(verifyError);
            else setState({ phase: 'error', message: '保存失败，内容仅在本页，尚未确认。' });
          }
          return;
        }
      }
      setState({ phase: 'error', message: '保存失败，内容仅在本页，尚未确认。' });
      schedulePumpRef.current?.(2000);
    }
  }, [finishConsume, hideFor, request]);

  const schedulePumpRef = useRef<((delay: number) => void) | null>(null);
  const schedulePump = useCallback((delay: number) => {
    const current = scopeRef.current;
    if (!current || !activeRef.current) return;
    if (timerRef.current) clearTimeout(timerRef.current);
    const token = tokenRef.current;
    timerRef.current = setTimeout(() => {
      timerRef.current = null;
      void pump(token);
    }, delay);
  }, [pump]);
  schedulePumpRef.current = schedulePump;

  // 范围切换或未核定时重新读取；旧范围的迟到回执由 token 丢弃。
  useEffect(() => {
    stop();
    resetLocal();
    consumedRef.current = null;
    frozenRevisionsRef.current.clear();
    ackedRef.current = { revision: revisionRef.current, text: '', version: 0 };
    editVersionRef.current = 0;
    controllerRef.current?.abort();
    controllerRef.current = null;
    const current = scope;
    if (!scopeKey || !current || !active) {
      setLoadedKey('');
      setState(EMPTY_STATE);
      return;
    }
    setLoadedKey(scopeKey);
    const token = tokenRef.current;
    setState({ phase: 'loading', message: '正在读取宿主草稿…' });
    void (async () => {
      try {
        let out = await request(current, token, { op: 'read' });
        if (!out) return;
        // 只向同一工程下尚无草稿的智能体接续。新稿写入成功后才按旧版号清理未指定去向的草稿。
        if (!out.has_draft && current.advisorId && !editedRef.current && readBoardField(unassignedKey(current), false)) {
          const unassigned = { ...current, advisorId: '' };
          const source = await request(unassigned, token, { op: 'read' });
          if (!source) return;
          if (!source.has_draft) removeBoardField(unassignedKey(current));
          if (source.text && !editedRef.current) {
            out = await request(current, token, { op: 'upsert', edit_version: out.edit_version + 1, text: source.text });
            if (!out) return;
            if (out.text === source.text) {
              removeBoardField(unassignedKey(current));
              void deleteOriginalScope({ scope: unassigned, editVersion: source.edit_version });
            }
          }
        }
        const consumed = consumedRef.current;
        if (consumed && out.edit_version === consumed.editVersion && out.has_draft && out.text === consumed.text) {
          consumedRef.current = null;
          editVersionRef.current = consumed.editVersion;
          ackedRef.current = { revision: revisionRef.current, text: '', version: consumed.editVersion };
          setState({ phase: 'empty', message: '已发送，草稿已清理。' });
          return;
        }
        editVersionRef.current = out.edit_version;
        if (out.has_draft && typeof out.text === 'string') {
          if (editedRef.current || textRef.current) {
            // 用户已开始输入，不用读回结果覆盖当前页。
            ackedRef.current = { revision: 0, text: '', version: out.edit_version };
            schedulePumpRef.current?.(0);
            return;
          }
          textRef.current = out.text;
          revisionRef.current += 1;
          setLoadedKey(scopeKey);
          setText(out.text);
          setRevision(revisionRef.current);
          restoredRef.current = true;
          frozenRevisionsRef.current.set(out.edit_version, { text: out.text, revision: revisionRef.current });
          ackedRef.current = { revision: revisionRef.current, text: out.text, version: out.edit_version };
          setState({ phase: 'saved', message: '已恢复本机暂存的草稿。' });
        } else {
          ackedRef.current = { revision: revisionRef.current, text: '', version: out.edit_version };
          setState({ phase: 'empty', message: '当前范围无草稿。' });
        }
      } catch (error) {
        if (tokenRef.current !== token || !mountedRef.current) return;
        if (error instanceof WebAPIError && isHiddenError(error)) hideFor(error);
        else setState({ phase: 'error', message: '读取草稿失败，可继续输入并重试保存。' });
      }
    })();
    return () => { controllerRef.current?.abort(); };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scopeKey]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      stop();
      sendTokensRef.current.clear();
      textRef.current = '';
      revisionRef.current += 1;
      consumeRef.current = null;
      editVersionRef.current = 0;
      ackedRef.current = { revision: 0, text: '', version: 0 };
    };
  }, [stop]);

  useEffect(() => {
    if (!scope) return;
    return scope.client.subscribeSessionExpired(() => {
      stop();
      sendTokensRef.current.clear();
      editVersionRef.current = 0;
      ackedRef.current = { revision: 0, text: '', version: 0 };
      resetLocal();
      setState({ phase: 'denied', message: '当前会话已失效或已注销，草稿已隐藏。' });
    });
  }, [scope, stop, resetLocal]);

  useEffect(() => {
    if (!scope || !active) return;
    const flush = () => {
      if (!editedRef.current || revisionRef.current === ackedRef.current.revision) return;
      if (timerRef.current) {
        clearTimeout(timerRef.current);
        timerRef.current = null;
      }
      void pump(tokenRef.current);
    };
    const onVisibility = () => { if (document.visibilityState === 'hidden') flush(); };
    window.addEventListener('pagehide', flush);
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      window.removeEventListener('pagehide', flush);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, [scope, active, pump]);

  const change = useCallback((next: string) => {
    if (!scopeRef.current || !activeRef.current) return;
    consumedRef.current = null;
    editedRef.current = true;
    textRef.current = next;
    revisionRef.current += 1;
    setLoadedKey(scopeKeyRef.current);
    setText(next);
    setRevision(revisionRef.current);
    setState({ phase: 'unsaved', message: '有新编辑尚未确认保存。' });
    if (!savingRef.current) schedulePumpRef.current?.(0);
    else schedulePumpRef.current?.(350);
  }, []);

  const captureSend = useCallback((): BoardDraftSendToken | null => {
    const current = scopeRef.current;
    if (!current || !activeRef.current || !scopeKeyRef.current) return null;
    const token: BoardDraftSendToken = {
      scope: current, scopeKey: scopeKeyRef.current, revision: revisionRef.current,
      editVersion: editVersionRef.current,
    };
    sendTokensRef.current.add(token);
    return token;
  }, []);

  const captureArmSnapshot = useCallback(async (textNow: string): Promise<{ editVersion: number; text: string; scopeKey: string } | null> => {
    const current = scopeRef.current;
    if (!current || !activeRef.current || !scopeKeyRef.current || !mountedRef.current || !textNow) return null;
    const startKey = scopeKeyRef.current;
    const startRevision = revisionRef.current;
    if (ackedRef.current.text === textNow && ackedRef.current.revision === startRevision &&
        editVersionRef.current > 0 && ackedRef.current.version === editVersionRef.current) {
      for (const item of sendTokensRef.current) {
        if (item.scopeKey === startKey && item.revision === startRevision && item.editVersion < editVersionRef.current) {
          item.editVersion = editVersionRef.current;
        }
      }
      return { editVersion: editVersionRef.current, text: textNow, scopeKey: startKey };
    }
    if (timerRef.current) {
      clearTimeout(timerRef.current);
      timerRef.current = null;
    }
    controllerRef.current?.abort();
    const controller = new AbortController();
    controllerRef.current = controller;
    const token = tokenRef.current;
    const nextVersion = Math.max(editVersionRef.current, ackedRef.current.version) + 1;
    savingRef.current = true;
    try {
      const out = await current.client.projectDraft(current.session, current.workspaceId, {
        entry: current.entry, op: 'upsert', tab_locator: getRouteWindowId(),
        advisor_id: current.advisorId, goal_id: current.goalId, goal_revision: current.goalRevision,
        edit_version: nextVersion, text: textNow,
      }, controller.signal);
      if (!mountedRef.current || controller.signal.aborted || tokenRef.current !== token) return null;
      editVersionRef.current = Math.max(editVersionRef.current, out.edit_version);
      if (scopeKeyRef.current === startKey) {
        if (revisionRef.current === startRevision && textRef.current === textNow) {
          ackedRef.current = { revision: startRevision, text: textNow, version: out.edit_version };
        } else {
          ackedRef.current = { ...ackedRef.current, version: Math.max(ackedRef.current.version, out.edit_version) };
        }
        for (const item of sendTokensRef.current) {
          if (item.scopeKey === startKey && item.revision === startRevision && item.editVersion < out.edit_version) {
            item.editVersion = out.edit_version;
          }
        }
      }
      if (scopeKeyRef.current !== startKey) return null;
      return { editVersion: out.edit_version, text: textNow, scopeKey: startKey };
    } catch (error) {
      if (error instanceof WebAPIError && isHiddenError(error)) hideFor(error);
      else if (mountedRef.current && tokenRef.current === token) {
        setState({ phase: 'error', message: '原发送版本登记失败，原消息未发出。' });
      }
      return null;
    } finally {
      if (controllerRef.current === controller) controllerRef.current = null;
      if (tokenRef.current === token) {
        savingRef.current = false;
        if (mountedRef.current && (textRef.current !== textNow || revisionRef.current !== startRevision)) {
          schedulePumpRef.current?.(0);
        }
      }
    }
  }, [hideFor]);

  const armSend = useCallback(async (params: {
    commandId: string;
    chatSend: Record<string, unknown>;
    targetGoalId: string;
    targetGoalRevision: number;
    initialGoalId: string;
    initialGoalRevision: number;
    editVersion: number;
    text: string;
    scopeKey: string;
  }): Promise<boolean> => {
    const current = scopeRef.current;
    if (!current || !activeRef.current || !mountedRef.current || scopeKeyRef.current !== params.scopeKey ||
        params.editVersion <= 0 || !params.text || !params.commandId) return false;
    try {
      await current.client.projectDraft(current.session, current.workspaceId, {
        entry: current.entry, op: 'arm_send', tab_locator: getRouteWindowId(),
        advisor_id: current.advisorId, goal_id: current.goalId, goal_revision: current.goalRevision,
        command_id: params.commandId, edit_version: params.editVersion, text: params.text,
        target_goal_id: params.targetGoalId, target_goal_revision: params.targetGoalRevision,
        initial_goal_id: params.initialGoalId, initial_goal_revision: params.initialGoalRevision,
        chat_send: params.chatSend,
      });
      return true;
    } catch (error) {
      if (error instanceof WebAPIError && isHiddenError(error)) hideFor(error);
      else setState({ phase: 'error', message: '原发送登记失败，原消息未发出。' });
      return false;
    }
  }, [hideFor]);

  const consume = useCallback((token: BoardDraftSendToken | null) => {
    if (!token) return;
    if (token.scopeKey !== scopeKeyRef.current || !scopeRef.current || !activeRef.current) {
      sendTokensRef.current.delete(token);
      void deleteOriginalScope(token);
      return;
    }
    if (revisionRef.current !== token.revision) {
      sendTokensRef.current.delete(token);
      return;
    }
    if (timerRef.current) {
      clearTimeout(timerRef.current);
      timerRef.current = null;
    }
    consumeRef.current = token;
    if (!savingRef.current) void finishConsume(scopeRef.current, tokenRef.current);
  }, [deleteOriginalScope, finishConsume]);

  const clearLocal = useCallback(() => {
    stop();
    sendTokensRef.current.clear();
    consumedRef.current = null;
    frozenRevisionsRef.current.clear();
    editVersionRef.current = 0;
    ackedRef.current = { revision: 0, text: '', version: 0 };
    resetLocal();
    setLoadedKey(scopeKeyRef.current);
    setState(EMPTY_STATE);
  }, [resetLocal, stop]);

  const visibleKeyed = loadedKey === scopeKey;
  return {
    text: visibleKeyed ? text : '', revision: visibleKeyed ? revision : 0,
    state: scopeKey && !visibleKeyed ? { phase: 'loading', message: '正在读取宿主草稿…' } : state,
    scopeKey, change, captureSend, consume, clearLocal, freezePending, applyFrozenConsumed,
    captureArmSnapshot, armSend,
    restored: visibleKeyed && restoredRef.current,
  };
}
