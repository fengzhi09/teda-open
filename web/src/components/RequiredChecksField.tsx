import { useId, useState } from 'react';
import type { BoardRequiredCheck, TaskWorkspaceOut } from '../api/types';

export function sameRequiredCheck(a: BoardRequiredCheck, b: BoardRequiredCheck): boolean {
  return a.id === b.id && a.verifier_ref === b.verifier_ref && a.scope === b.scope && a.label === b.label;
}

export function RequiredChecksField({ workspaces, initial, selected, onChange, message, disabled, locked = [] }: {
  workspaces: TaskWorkspaceOut[];
  initial: BoardRequiredCheck[];
  selected: BoardRequiredCheck[];
  onChange: (checks: BoardRequiredCheck[]) => void;
  message?: string;
  disabled: boolean;
  locked?: BoardRequiredCheck[];
}) {
  const id = useId();
  const [workspaceRef, setWorkspaceRef] = useState('');
  const workspace = workspaces.find(w => w.ref === workspaceRef) ?? workspaces[0];
  const available = (workspace?.evidence_verifiers ?? []).flatMap(verifier =>
    Object.entries(verifier.checks).sort(([a], [b]) => a.localeCompare(b)).map(([checkId, scope]) =>
      [...locked, ...initial].find(check => check.id === checkId && check.verifier_ref === verifier.ref && check.scope === scope) ??
      { id: checkId, label: scope, scope, verifier_ref: verifier.ref }));
  const retained = [...initial, ...selected.filter(check => !initial.some(item => sameRequiredCheck(check, item)))];
  const choices = [...available, ...retained.filter(check => !available.some(item => sameRequiredCheck(check, item)))];
  return (
    <fieldset className="delivery-review-checks" disabled={disabled}>
      <legend>必验项</legend>
      {workspaces.length > 1 ? (
        <div className="field-group">
          <label htmlFor={id}>查看工程的可用检查</label>
          <select className="text-input" id={id} value={workspace?.ref ?? ''} onChange={event => setWorkspaceRef(event.target.value)}>
            {workspaces.map(item => <option key={item.ref} value={item.ref}>{item.label}</option>)}
          </select>
        </div>
      ) : workspace ? <p>工程：{workspace.label}</p> : null}
      {message ? <p role="status">{message}</p> : null}
      {choices.map(check => {
        const checked = selected.some(item => sameRequiredCheck(check, item));
        const offered = available.some(item => sameRequiredCheck(check, item));
        const wasRequired = initial.some(item => sameRequiredCheck(check, item));
        const mandatory = locked.some(item => sameRequiredCheck(item, check));
        const conflicting = selected.some(item => item.id === check.id && !sameRequiredCheck(check, item));
        return (
          <label key={JSON.stringify(check)}>
            <input type="checkbox" checked={checked} disabled={mandatory || conflicting || (!checked && selected.length >= 32)}
              onChange={event => onChange(event.target.checked ?
                [...selected, check] : selected.filter(item => !sameRequiredCheck(item, check)))} />
            <span>{check.label}{check.label === check.scope ? '' : ' · ' + check.scope}
              {' · '}{check.verifier_ref}{mandatory ? ' · 当前验收档位必验' : ''}
              {!offered ? wasRequired ? ' · 原目标必验项，当前工程未列出' : ' · 其他工程已选' : ''}
            </span>
          </label>
        );
      })}
    </fieldset>
  );
}
