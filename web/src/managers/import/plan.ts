import type { Candidate, Catalog, Destination, Installed, Selection } from './protocol';

export function targetKey(d: { suite_id?: string; profession?: string }) {
  return d.suite_id && d.profession ? JSON.stringify([d.suite_id, d.profession]) : '';
}

export function itemKey(i: Candidate | Installed, target: string) {
  return JSON.stringify([target, i.kind, i.name.toLowerCase()]);
}

export const eligible = (i: Candidate) => i.status === 'ready' || i.status === 'conflict';

export type Row = { id: number; item: Candidate; target: string; checked: boolean };

export function createPlan(data: Catalog, chosen?: Set<string>) {
  const destinations = new Set(data.destinations.map(targetKey));
  const existing = new Set(data.installed.map(i => itemKey(i, targetKey(i))));
  return data.items.filter(i => eligible(i) && (!chosen || chosen.has(i.id))).map((item, id) => {
    const key = targetKey(item);
    const target = destinations.has(key) ? key : '';
    const checked = Boolean(target) && item.status === 'ready' && !existing.has(itemKey(item, target));
    return { id, item, target, checked };
  });
}

export function reviewPlan(rows: Row[], data: Catalog) {
  const installed = new Map(data.installed.map(i => [itemKey(i, targetKey(i)), i]));
  const destinations = new Map(data.destinations.map(d => [targetKey(d), d]));
  const used = new Set<string>();
  const conflicts = new Set<string>();
  for (const { checked, item, target } of rows) {
    if (!checked || !target) continue;
    const key = itemKey(item, target);
    if (used.has(key)) conflicts.add(key);
    used.add(key);
  }
  const selections: Selection[] = [];
  const groups = new Map<string, { dest?: Destination; rows: Reviewed[] }>();
  let updates = 0, duplicates = 0, unassigned = 0;
  for (const row of rows) {
    const { item, target } = row;
    const dest = destinations.get(target);
    const key = itemKey(item, target);
    const old = installed.get(key);
    const duplicate = !!old && old.sha256 === item.sha256 && !old.stale && !(item.kind === 'mcp' && !old.local && item.local);
    const conflict = conflicts.has(key);
    if (!dest) unassigned++;
    if (duplicate) duplicates++;
    if (dest && row.checked && !duplicate && !conflict) {
      if (old) updates++;
      selections.push({
        id: item.id, sha256: item.sha256, suite_id: dest.suite_id, profession: dest.profession,
        ...(old && { replace: true }),
      });
    }
    if (!groups.has(target)) groups.set(target, { dest, rows: [] });
    groups.get(target)!.rows.push({ ...row, old, conflict, duplicate });
  }
  return { groups, selections, updates, duplicates, unassigned, conflicts: conflicts.size };
}
export type Reviewed = Row & { old?: Installed; conflict: boolean; duplicate: boolean };

export function toggle<T>(prev: Set<T>, ids: T[], select: boolean) {
  const next = new Set(prev);
  for (const id of ids) select ? next.add(id) : next.delete(id);
  return next;
}
