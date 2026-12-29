import { useId, useState } from 'react';
import { CHAT_AGENT_REF_L3_MODEL } from '../api/chatL3';
import type {
  GoalsPreviewExecutionOut,
  GoalsPreviewManualOption,
  GoalsPreviewOut,
  PresalesMaterialsOut,
  ResourceSuggestionGroup,
  ResourceSuggestions,
  SuggestedResourceCandidate,
  SuggestedResourceScope,
  SuggestedResourceSource,
  SuggestedResourceValidity,
  SuiteCandidate,
  SuiteSuggestion,
} from '../api/types';
import { sanitizePresalesUserText } from '../presalesWorkflow/presalesWorkflowUtils';

export interface ResourceSuggestionsSectionProps {
  resources?: ResourceSuggestions | null;
  suggestion?: SuiteSuggestion | null;
  manualOptions?: GoalsPreviewManualOption[];
  execution?: GoalsPreviewExecutionOut | null;
  presalesMaterials?: PresalesMaterialsOut | null;
  isPresales?: boolean;
  adviserLabel?: string;
  blockingGaps?: string[];
  compact?: boolean;
  inlineDetails?: boolean;
}

export function resolvePreviewResources(
  preview: Pick<GoalsPreviewOut, 'resources' | 'suggestion'> | null | undefined,
): ResourceSuggestions | null {
  if (!preview) return null;
  return preview.resources ?? preview.suggestion?.resources ?? null;
}

export function resourceGroupTitle(kind: string): string {
  switch (kind.trim()) {
    case 'knowledge':
      return '知识';
    case 'experience':
      return '核验经验';
    case 'tool':
      return '工具';
    default:
      return kind.trim() || '其他';
  }
}

export function countResourceCandidates(candidates: SuggestedResourceCandidate[] | undefined): {
  ready: number;
  unavailable: number;
} {
  let ready = 0;
  let unavailable = 0;
  for (const cand of candidates ?? []) {
    if (cand.available && cand.status === 'ready') {
      ready += 1;
    } else {
      unavailable += 1;
    }
  }
  return { ready, unavailable };
}

/**
 * 如实压缩单组召回状态：
 * - 未配置必写“未检索”，绝不把未配置资源说成已查过；
 * - 不可用工具绝不说成具备，混合状态区分就绪与不可用条数。
 */
export function formatResourceGroupStatus(group: ResourceSuggestionGroup): string {
  const status = (group.status || '').trim();
  const candidates = group.candidates ?? [];
  const total = candidates.length;
  const { ready, unavailable } = countResourceCandidates(candidates);

  if (!group.configured) {
    return '未配置（未检索）';
  }
  if (status === 'needs_authorization') {
    return '待授权（已拦截）';
  }
  if (!group.available && group.degraded) {
    return '不可用（通道故障）';
  }
  if (status === 'unverified') {
    return total > 0 ? `未核验（${total} 项不可直接使用）` : '未核验（未返回可用候选）';
  }
  if (status === 'unavailable') {
    return total > 0 ? `${total} 项不可用（不具备）` : '不可用（未返回候选）';
  }
  if (total === 0) {
    if (!group.available && status === 'needs_config') {
      return '待配置（不可用）';
    }
    if (status === 'empty') {
      return '已检索无匹配';
    }
    if (status === 'ready' && group.available) {
      return '已就绪（当前无匹配候选）';
    }
    return group.status_label || status || '状态待核实';
  }
  if (ready > 0 && unavailable > 0) {
    return `${ready} 项就绪 / ${unavailable} 项不可用${group.degraded ? '（通道降级）' : ''}`;
  }
  if (ready > 0) {
    return `${ready} 项已就绪${group.degraded ? '（通道降级）' : ''}`;
  }
  return `${unavailable} 项不可用（${group.status_label || '不具备'}）`;
}

export function formatResourceCompactSummary(resources: ResourceSuggestions | null | undefined): string {
  if (!resources) return '';
  const groups = [resources.knowledge, resources.experiences, resources.tools].filter(Boolean);
  return groups
    .map((group) => `${resourceGroupTitle(group.kind)} ${formatResourceGroupStatus(group)}`)
    .join(' · ');
}

export function collectOptionalResourceGaps(resources: ResourceSuggestions | null | undefined): string[] {
  if (!resources) return [];
  const out: string[] = [];
  const seen = new Set<string>();
  for (const group of [resources.knowledge, resources.experiences, resources.tools]) {
    if (!group) continue;
    const title = resourceGroupTitle(group.kind);
    for (const raw of group.gaps ?? []) {
      const clean = sanitizePresalesUserText(raw).trim();
      if (!clean) continue;
      const item = `${title}：${clean}`;
      if (!seen.has(item)) {
        seen.add(item);
        out.push(item);
      }
    }
  }
  return out;
}

function formatSourceMeta(src: SuggestedResourceSource): string {
  const parts: string[] = [];
  if (src.service) parts.push(src.service);
  if (src.ref) parts.push(`引用 ${src.ref}`);
  if (src.item_id) parts.push(`对象 ${src.item_id}`);
  if (src.version) parts.push(`版本 ${src.version}`);
  if (src.upstream_version) parts.push(`上游版本 ${src.upstream_version}`);
  if (src.snapshot_ref) parts.push(`快照 ${src.snapshot_ref}`);
  if (src.release_ref) parts.push(`发布 ${src.release_ref}`);
  if (src.index_revision) parts.push(`索引 ${src.index_revision}`);
  if (src.endpoint_host) parts.push(`主机 ${src.endpoint_host}`);
  return parts.join(' · ');
}

function scopeKindLabel(kind: string): string {
  switch (kind.trim()) {
    case 'workspace':
      return '当前工作区';
    case 'task':
      return '当前任务';
    case 'suite':
      return '当前套件';
    case 'store':
      return '当前单店';
    case 'driver':
      return '当前受控驱动';
    default:
      return kind.trim();
  }
}

function formatScopeMeta(scope: SuggestedResourceScope): string {
  const parts: string[] = [];
  const kind = scopeKindLabel(scope.kind || '');
  if (kind) parts.push(kind);
  if (scope.workspace_id) parts.push(`工作区 ${scope.workspace_id}`);
  if (scope.task_id) parts.push(`任务 ${scope.task_id}`);
  if (scope.purpose) parts.push(`用途 ${scope.purpose}`);
  if (scope.suite_id) parts.push(`套件 ${scope.suite_id}`);
  if (scope.store) parts.push(`单店 ${scope.store}`);
  if (scope.actions?.length) parts.push(`动作 ${scope.actions.join('/')}`);
  if (scope.scopes?.length) parts.push(`权限 ${scope.scopes.join('/')}`);
  if (scope.isolation_note) parts.push(scope.isolation_note);
  return parts.join(' · ');
}

function formatValidityMeta(v: SuggestedResourceValidity | undefined): string {
  if (!v) return '';
  const parts: string[] = [];
  if (v.eligibility) parts.push(`资格 ${v.eligibility}`);
  if (v.validation) {
    const val = v.validation;
    const allPass =
      val.source_faithfulness?.toLowerCase() === 'pass' &&
      val.professional_correctness?.toLowerCase() === 'pass' &&
      val.task_applicability?.toLowerCase() === 'pass';
    parts.push(
      allPass
        ? '三项核验通过'
        : `核验(${val.source_faithfulness || '-'}/${val.professional_correctness || '-'}/${val.task_applicability || '-'})`,
    );
    if (val.record_ref) parts.push(`记录 ${val.record_ref}`);
  } else if (v.verified) {
    parts.push('已核验');
  }
  if (v.authorization_revision) parts.push(`授权 r${v.authorization_revision}`);
  if (v.checked_at) parts.push(`核验于 ${v.checked_at}`);
  return parts.join(' · ');
}

function groupBadgeClass(group: ResourceSuggestionGroup): string {
  if (!group.configured) return 'resource-pill muted';
  if (group.status === 'needs_authorization' || group.status === 'unavailable' || !group.available) {
    return 'resource-pill blocked';
  }
  const { ready, unavailable } = countResourceCandidates(group.candidates);
  if (ready > 0 && unavailable === 0) return 'resource-pill ready';
  if (ready > 0) return 'resource-pill warn';
  return 'resource-pill muted';
}

function candidateBadgeClass(cand: SuggestedResourceCandidate): string {
  if (cand.available && cand.status === 'ready') return 'resource-pill ready';
  if (cand.status === 'needs_authorization' || cand.status === 'unavailable' || !cand.available) {
    return 'resource-pill blocked';
  }
  return 'resource-pill warn';
}

export interface MergedSuiteSuggestionItem {
  key: string;
  suite_id: string;
  suite_revision: string;
  name: string;
  match_level: string;
  status: string;
  status_label: string;
  sources: string[];
  summary: string;
  candidate_reason: string;
  option_reason: string;
  required: string[];
  effects: string[];
}

function appendUniqueStrings(target: string[], items: readonly string[] | undefined): void {
  for (const raw of items ?? []) {
    const clean = raw.trim();
    if (clean && !target.includes(clean)) {
      target.push(clean);
    }
  }
}

/**
 * 按同一套件 ID 与修订合并召回候选与手动选项，避免同一套件在展开详情中重复出现，
 * 同时保留召回来源、摘要、匹配解释、就绪状态与所需能力/受控效果。
 */
export function mergeSuiteSuggestionEntries(
  candidates: readonly SuiteCandidate[] | undefined,
  manualOptions: readonly GoalsPreviewManualOption[] | undefined,
): MergedSuiteSuggestionItem[] {
  const byKey = new Map<string, MergedSuiteSuggestionItem>();
  const ordered: MergedSuiteSuggestionItem[] = [];

  const ensureEntry = (suiteIdRaw: string, suiteRevisionRaw: string | undefined): MergedSuiteSuggestionItem => {
    const suite_id = suiteIdRaw.trim();
    const suite_revision = (suiteRevisionRaw ?? '').trim();
    const key = `${suite_id}@${suite_revision}`;
    let existing = byKey.get(key);
    if (!existing) {
      existing = {
        key,
        suite_id,
        suite_revision,
        name: suite_id,
        match_level: '',
        status: '',
        status_label: '',
        sources: [],
        summary: '',
        candidate_reason: '',
        option_reason: '',
        required: [],
        effects: [],
      };
      byKey.set(key, existing);
      ordered.push(existing);
    }
    return existing;
  };

  for (const cand of candidates ?? []) {
    const suiteId = (cand.suite_id || '').trim();
    if (!suiteId) continue;
    const entry = ensureEntry(suiteId, cand.suite_revision);
    if (cand.name?.trim() && (!entry.name || entry.name === entry.suite_id)) {
      entry.name = cand.name.trim();
    }
    if (cand.match_level?.trim() && !entry.match_level) {
      entry.match_level = cand.match_level.trim();
    }
    appendUniqueStrings(entry.sources, cand.sources);
    const cleanReason = sanitizePresalesUserText(cand.reason).trim();
    if (cleanReason) {
      if (!entry.candidate_reason) {
        entry.candidate_reason = cleanReason;
      } else if (!entry.candidate_reason.includes(cleanReason)) {
        entry.candidate_reason = `${entry.candidate_reason}；${cleanReason}`;
      }
    }
  }

  for (const opt of manualOptions ?? []) {
    const suiteId = (opt.suite_id || '').trim();
    if (!suiteId) continue;
    const entry = ensureEntry(suiteId, opt.suite_revision);
    if (opt.name?.trim()) {
      entry.name = opt.name.trim();
    }
    if (opt.status?.trim()) {
      entry.status = opt.status.trim();
    }
    if (opt.status_label?.trim()) {
      entry.status_label = opt.status_label.trim();
    }
    const cleanSummary = sanitizePresalesUserText(opt.summary).trim();
    if (cleanSummary && !entry.summary) {
      entry.summary = cleanSummary;
    }
    const cleanReason = sanitizePresalesUserText(opt.reason).trim();
    if (cleanReason) {
      if (!entry.option_reason) {
        entry.option_reason = cleanReason;
      } else if (!entry.option_reason.includes(cleanReason)) {
        entry.option_reason = `${entry.option_reason}；${cleanReason}`;
      }
    }
    appendUniqueStrings(entry.required, opt.required);
    appendUniqueStrings(entry.effects, opt.effects);
  }

  return ordered;
}

export function ResourceSuggestionsSection({
  resources,
  suggestion,
  manualOptions = [],
  execution,
  presalesMaterials,
  isPresales = false,
  adviserLabel = '',
  blockingGaps = [],
  compact = false,
  inlineDetails = false,
}: ResourceSuggestionsSectionProps) {
  const [expanded, setExpanded] = useState(false);
  const [page, setPage] = useState(0);
  const [category, setCategory] = useState('');
  const bodyId = useId();

  const mergedSuites = mergeSuiteSuggestionEntries(suggestion?.candidates, manualOptions);
  const hasSuiteDetails = mergedSuites.length > 0;
  const l2Profiles = (execution?.profiles ?? []).filter(
    (p) => p.ref !== CHAT_AGENT_REF_L3_MODEL && p.agent !== CHAT_AGENT_REF_L3_MODEL,
  );
  const hasModelDetails = Boolean(adviserLabel || l2Profiles.length || isPresales);
  const hasAny = Boolean(resources || hasSuiteDetails || hasModelDetails);
  if (!hasAny) {
    return null;
  }

  const categories = [
    ...(resources ? [resources.knowledge, resources.experiences, resources.tools].filter(Boolean)
      .map(group => ({ id: group.kind, label: resourceGroupTitle(group.kind) })) : []),
    ...(hasSuiteDetails ? [{ id: 'suites', label: '套件' }] : []),
    ...(hasModelDetails ? [{ id: 'models', label: '模型' }] : []),
    { id: 'gaps', label: '缺项' },
  ];
  const selected = categories.find(item => item.id === category)?.id ?? categories[0].id;
  const compactSummary = formatResourceCompactSummary(resources);
  const optionalGaps = collectOptionalResourceGaps(resources);
  const cleanBlockingGaps = blockingGaps
    .map((g) => sanitizePresalesUserText(g).trim())
    .filter(Boolean);

  return (
    <section
      className={`resource-suggest-box${compact ? ' is-compact' : ''}`}
      aria-label="资源与能力建议"
      data-testid="resource-suggestions-section"
    >
      <div className="resource-suggest-head">
        <div className="resource-suggest-summary">
          <div className="resource-suggest-title-row">
            <span className="resource-suggest-title">能力与资源候选</span>
            <span className="resource-pill hint">可选参考 · 不阻断启动</span>
          </div>
          <div className="resource-suggest-compact-line" data-testid="resource-suggestions-summary">
            {compactSummary || '本次预览未返回资源召回快照（未检索）。'}
          </div>
        </div>
        {!inlineDetails && <button
          type="button"
          className="btn btn-sm resource-suggest-toggle"
          aria-expanded={expanded}
          aria-controls={bodyId}
          onClick={() => setExpanded((prev) => !prev)}
        >
          {expanded ? '返回执行条件' : '查看资源'}
        </button>}
      </div>

      {inlineDetails || expanded ? (
        <div
          id={bodyId}
          className="resource-suggest-body"
          role="region"
          aria-label="能力与资源候选展开详情"
          tabIndex={0}
          data-testid="resource-suggestions-details"
        >
          <div className="resource-suggest-boundary">
            仅展示后台实时核实的只读元数据候选：不会替代用户选择，绝不自动安装、自动授权或向外发送私有上下文。
            {resources?.checked_at ? `（核实时间：${resources.checked_at}）` : ''}
          </div>

          <div role="group" aria-label="可选资源分类" className="resource-suggest-head">
            {categories.map(item => <button type="button" key={item.id} className={`btn btn-sm${selected === item.id ? ' btn-primary' : ''}`}
              aria-pressed={selected === item.id} onClick={() => { setCategory(item.id); setPage(0); }}>{item.label}</button>)}
          </div>
          {selected === 'suites' && hasSuiteDetails ? (
            <div className="resource-suggest-group">
              <div className="resource-suggest-group-head">
                <strong>建议套件与能力</strong>
                <span className="resource-pill muted">仅供参考 · 需人工选择</span>
              </div>
              {suggestion ? (
                <div className="resource-suggest-group-note">
                  {suggestion.unavailable
                    ? `建议通道不可用：${sanitizePresalesUserText(suggestion.reason || '暂不可用')}`
                    : suggestion.needs_clarify
                      ? `存在歧义或需澄清（不会自动代选）：${sanitizePresalesUserText(suggestion.clarify_prompt || suggestion.reason || '请手动确认')}`
                      : suggestion.recommended
                        ? `推荐参考：${suggestion.recommended}${suggestion.recommended_revision ? `@${suggestion.recommended_revision}` : ''}${suggestion.decided_by ? ` · 来源 ${suggestion.decided_by}` : ''}${suggestion.reason ? ` · ${sanitizePresalesUserText(suggestion.reason)}` : ''}`
                        : '暂无唯一推荐（请按需手动选择）'}
                </div>
              ) : null}
              {mergedSuites.length ? (
                <ul className="resource-cand-list">
                  {mergedSuites.map((entry) => {
                    const showOptionReason =
                      Boolean(entry.option_reason) && entry.option_reason !== entry.candidate_reason;
                    return (
                      <li key={entry.key} className="resource-cand-item">
                        <div className="resource-cand-head">
                          <span className="resource-cand-title">
                            {entry.name}（{entry.suite_id}
                            {entry.suite_revision ? `@${entry.suite_revision}` : ''}）
                          </span>
                          <span className="ix-scope-pills">
                            {entry.match_level ? (
                              <span className="resource-pill hint">{entry.match_level}</span>
                            ) : null}
                            {entry.status ? (
                              <span className={`resource-pill ${entry.status === 'ready' ? 'ready' : 'blocked'}`}>
                                {entry.status_label || entry.status}
                              </span>
                            ) : null}
                          </span>
                        </div>
                        {entry.sources.length || entry.candidate_reason ? (
                          <div className="resource-cand-meta">
                            {entry.sources.length ? `召回 ${entry.sources.join('+')}` : ''}
                            {entry.sources.length && entry.candidate_reason ? ' · ' : ''}
                            {entry.candidate_reason}
                          </div>
                        ) : null}
                        {entry.summary ? (
                          <div className="resource-cand-meta">摘要：{entry.summary}</div>
                        ) : null}
                        {showOptionReason ? (
                          <div className="resource-cand-meta">{entry.option_reason}</div>
                        ) : null}
                        {entry.required.length ? (
                          <div className="resource-cand-meta">所需能力：{entry.required.join('、')}</div>
                        ) : null}
                        {entry.effects.length ? (
                          <div className="resource-cand-meta">受控效果：{entry.effects.join('、')}</div>
                        ) : null}
                      </li>
                    );
                  })}
                </ul>
              ) : null}
            </div>
          ) : null}

          {selected === 'models' && hasModelDetails ? (
            <div className="resource-suggest-group">
              <div className="resource-suggest-group-head">
                <strong>L3 顾问与 L2 执行模型</strong>
                <span className="resource-pill muted">身份严格分离</span>
              </div>
              {adviserLabel ? (
                <div className="resource-suggest-group-note">L3 顾问：{adviserLabel}</div>
              ) : null}
              {isPresales ? (
                <div className="resource-suggest-group-note">
                  客服售前草稿工作流不依赖编程 L2 模型档位、工程副本或代码验收器；
                  {presalesMaterials?.formal_imported && !presalesMaterials.synthetic
                    ? `当前绑定正式单店 ${presalesMaterials.store} / 团队 ${presalesMaterials.team}（v${presalesMaterials.revision || '-'}）。`
                    : presalesMaterials?.synthetic
                      ? '当前为显式合成演示模式（非真实门店）。'
                      : '当前单店正式资料尚未就绪（不会回退演示）。'}
                </div>
              ) : l2Profiles.length > 0 ? (
                <ul className="resource-cand-list">
                  {l2Profiles.map((prof) => (
                    <li key={prof.ref} className="resource-cand-item">
                      <div className="resource-cand-head">
                        <span className="resource-cand-title">
                          {prof.label || prof.ref} · {prof.agent} / {prof.model || prof.model_ref}
                        </span>
                        <span className={`resource-pill ${prof.available ? 'ready' : 'blocked'}`}>
                          {prof.available ? '已核验可用' : '不可用'}
                        </span>
                      </div>
                      <div className="resource-cand-meta">
                        档位 {prof.ref} · 网络 {prof.network_mode || (prof.network ? '受限联网' : '无外网')}
                        {prof.destination ? ` · 目标 ${prof.destination}` : ''}
                        {!prof.available && prof.unavailable_reason
                          ? ` · 不可用原因：${prof.unavailable_reason}`
                          : ''}
                      </div>
                    </li>
                  ))}
                </ul>
              ) : (
                <div className="resource-suggest-group-note">
                  当前预览未列出已登记的 L2 执行模型档位（确认前不伪造已配置）。
                </div>
              )}
            </div>
          ) : null}

          {resources ? (
            [resources.tools, resources.knowledge, resources.experiences]
              .filter(group => group?.kind === selected)
              .map((group) => (
                <div key={group.kind} className="resource-suggest-group" data-resource-group={group.kind}>
                  <div className="resource-suggest-group-head">
                    <strong>{resourceGroupTitle(group.kind)}候选</strong>
                    <span className={groupBadgeClass(group)}>{formatResourceGroupStatus(group)}</span>
                  </div>
                  {group.reason ? (
                    <div className="resource-suggest-group-note">
                      {sanitizePresalesUserText(group.reason)}
                    </div>
                  ) : null}
                  {group.candidates?.length ? (
                    <>
                    {group.candidates.length > 3 && <div className="resource-suggest-head">
                      <button type="button" className="btn btn-sm" disabled={page === 0} onClick={() => setPage(page - 1)}>上一页</button>
                      <span role="status">{page + 1} / {Math.ceil(group.candidates.length / 3)}</span>
                      <button type="button" className="btn btn-sm" disabled={(page + 1) * 3 >= group.candidates.length} onClick={() => setPage(page + 1)}>下一页</button>
                    </div>}
                    <ul className="resource-cand-list">
                      {group.candidates.slice(page * 3, page * 3 + 3).map((cand, idx) => {
                        const srcText = formatSourceMeta(cand.source);
                        const scopeText = formatScopeMeta(cand.scope);
                        const validityText = formatValidityMeta(cand.validity);
                        const availText =
                          cand.available && cand.status === 'ready'
                            ? cand.status_label || '已就绪'
                            : `${cand.status_label || cand.status || '不可用'}${
                                (cand.status_label || '').includes('不可用') ? '' : '·不可用'
                              }`;
                        return (
                          <li
                            key={`${cand.source?.ref || cand.title}-${idx}`}
                            className="resource-cand-item"
                          >
                            <div className="resource-cand-head">
                              <span className="resource-cand-title">{cand.title || '未命名候选'}</span>
                              <span className={candidateBadgeClass(cand)}>{availText}</span>
                            </div>
                            {cand.reason ? (
                              <div className="resource-cand-meta">
                                可用性与原因：{sanitizePresalesUserText(cand.reason)}
                              </div>
                            ) : null}
                            <details name={bodyId + '-sources'}><summary>来源与适用范围</summary>
                            {srcText ? (
                              <div className="resource-cand-meta">稳定来源/版本：{srcText}</div>
                            ) : null}
                            {scopeText ? (
                              <div className="resource-cand-meta">适用范围：{scopeText}</div>
                            ) : null}
                            {cand.evidence_tags?.length || cand.recall_sources?.length || cand.match_level ? (
                              <div className="resource-cand-meta">
                                标签依据：
                                {[
                                  cand.evidence_tags?.length ? `标签 ${cand.evidence_tags.join('、')}` : '',
                                  cand.recall_sources?.length ? `召回 ${cand.recall_sources.join('+')}` : '',
                                  cand.match_level ? `匹配 ${cand.match_level}` : '',
                                ]
                                  .filter(Boolean)
                                  .join(' · ')}
                              </div>
                            ) : null}
                            {validityText ? (
                              <div className="resource-cand-meta">核验记录：{validityText}</div>
                            ) : null}
                            {cand.requires?.length || cand.effects?.length ? (
                              <div className="resource-cand-meta">
                                {[
                                  cand.requires?.length ? `所需：${cand.requires.join('、')}` : '',
                                  cand.effects?.length ? `影响：${cand.effects.join('、')}` : '',
                                ]
                                  .filter(Boolean)
                                  .join(' · ')}
                              </div>
                            ) : null}
                            </details>
                          </li>
                        );
                      })}
                    </ul>
                    </>
                  ) : null}
                  {group.gaps?.length ? (
                    <div className="resource-suggest-gap optional">
                      可选参考缺项（不阻断启动）：
                      {group.gaps.map((g) => sanitizePresalesUserText(g)).join('；')}
                    </div>
                  ) : null}
                  {group.channel_notes?.length ? (
                    <div className="resource-suggest-group-note">
                      通道说明：{group.channel_notes.map((n) => sanitizePresalesUserText(n)).join('；')}
                    </div>
                  ) : null}
                </div>
              ))
          ) : (
            <div className="resource-suggest-group-note">
              知识 / 核验经验 / 工具召回：本次预览未返回资源召回快照（未检索，不伪造命中）。
            </div>
          )}

          {selected === 'gaps' ? (
            <div className="resource-suggest-gap-summary">
              {cleanBlockingGaps.length > 0 ? (
                <div className="resource-suggest-gap blocking">
                  <strong>阻塞原因（需补齐后方可启动）：</strong>
                  {cleanBlockingGaps.join('；')}
                </div>
              ) : (
                <div className="resource-suggest-group-note">
                  <strong>阻塞原因：</strong>无（核心启动条件已核实）。
                </div>
              )}
              {optionalGaps.length > 0 ? (
                <div className="resource-suggest-gap optional">
                  <strong>可选参考缺项（不阻断启动）：</strong>
                  {optionalGaps.join('；')}
                </div>
              ) : null}
            </div>
          ) : null}
        </div>
      ) : null}
    </section>
  );
}
