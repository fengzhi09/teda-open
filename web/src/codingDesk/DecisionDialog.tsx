import { useId, useRef, type FormEvent } from 'react';
import { NativeDialog } from '../components/NativeDialog';
import type { Action, Decision, Pull } from './protocol';

export const actions: Record<Action, string> = {
  create: '创建 PR', approve: '审核通过', request_changes: '要求修改', merge: '合并 PR',
};

const consequence = {
  create: '将本次交付的变更提交到源分支，并以目标标题创建合并请求。目标分支保持不变。',
  approve: '确认已复核本次变更。通过后，合并者可以将它写入目标分支。',
  request_changes: '作者将看到这条意见。再次通过审核前禁止合并。',
  merge: '将已审核的变更写入目标分支。合并后如需撤回，须另行提交回退变更。',
};

export function DecisionDialog({ action, binding, pull, demo, onDecide, onClose }: {
  action?: Action; binding: string; pull: Pull; demo: boolean;
  onDecide: (decision: Decision) => void; onClose: () => void;
}) {
  const cancel = useRef<HTMLButtonElement>(null);
  const comment = useRef<HTMLTextAreaElement>(null);
  const id = useId();
  const feedback = action === 'approve' || action === 'request_changes';
  const required = action === 'request_changes';
  function submit(event: FormEvent) {
    event.preventDefault();
    const field = comment.current;
    const value = field?.value.trim();
    if (field && ((required && !value) || new TextEncoder().encode(value).length > 1024)) {
      field.setCustomValidity(value ? '请将意见缩短到 1024 字节以内。' : '请填写具体的修改意见。');
      field.reportValidity();
      return;
    }
    if (action) onDecide({ action, binding, ...(value && { comment: value }) });
  }
  return <NativeDialog open={Boolean(action)} className="pr-confirm" initialFocusRef={feedback ? comment : cancel}
    title={action ? (demo ? '模板 · ' : '') + actions[action] : '确认操作'} onClose={onClose}>
    {action && <form onSubmit={submit}>
      <p><strong>{pull.repository}{pull.number > 0 && ' · PR #' + pull.number}</strong></p>
      <p><code>{pull.head_branch} {pull.head_sha.slice(0, 8)} → {pull.base_branch} {pull.base_sha.slice(0, 8)}</code></p>
      <p>{consequence[action]}</p>
      <p>{demo ? '仅本页生效，不会更改真实仓库。' : '本机托管账号 ' + pull.actor + ' · 仅授权本次操作。'}</p>
      {feedback && <>
        <label htmlFor={id}>审核意见（{required ? '必填' : '选填'}，最多 1024 字节）</label>
        <textarea id={id} rows={3} ref={comment} required={required} onInput={e => e.currentTarget.setCustomValidity('')} />
      </>}
      <div className="pr-row">
        <button type="button" ref={cancel} onClick={onClose}>取消</button>
        <button type="submit" className="pr-primary">确认{actions[action]}</button>
      </div>
    </form>}
  </NativeDialog>;
}
