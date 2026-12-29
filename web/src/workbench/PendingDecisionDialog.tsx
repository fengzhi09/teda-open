import React, { useEffect, useId, useRef, useState } from 'react';
import type { BoardGoal, RetryWorkspaceOptionsOut } from '../api/types';
import { NativeDialog } from '../components/NativeDialog';
import {
  type LivePermissionValidation,
  type PendingDecision,
  type PendingDecisionValidation,
  permissionOptionLabel,
  utteranceSourceLabel,
  type FrozenPermissionOption,
} from './pendingDecision';
import './PendingDecisionDialog.css';

export interface ExecutableSuiteOption {
  suite_id: string;
  suite_revision: string;
  name: string;
  mode?: string;
  summary?: string;
  status_label?: string;
}

export interface DecisionConfirmSelection {
  suiteId?: string;
  suiteRevision?: string;
  profileRef?: string;
  workspaceRef?: string;
  verifierRef?: string;
  readRefs?: string[];
  permissionOptionId?: string;
}

export interface PendingDecisionDialogProps {
  decision: PendingDecision | null;
  validation: PendingDecisionValidation;
  liveGoal: BoardGoal | null;
  dispatchOptions: RetryWorkspaceOptionsOut | null;
  dispatchOptionsLoading: boolean;
  dispatchOptionsError: string;
  suites: ExecutableSuiteOption[];
  costCapText: string;
  costEstimateText: string;
  authModeText: string;
  permissionValidation: LivePermissionValidation | null;
  submitting: boolean;
  errorMessage: string;
  onClose: () => void;
  onConfirm: (selection: DecisionConfirmSelection) => void;
}

function textOrUnknown(value: string | undefined): string {
  const trimmed = (value || '').trim();
  return trimmed || '未知';
}

function joinOrUnknown(values: string[] | undefined, empty = '未知（未单列）'): string {
  const list = (values ?? []).map((v) => v.trim()).filter(Boolean);
  return list.length > 0 ? list.join('；') : empty;
}

function formatRefOption(label: string | undefined, ref: string | undefined): string {
  if (!ref) return '';
  return label ? `${label}（${ref}）` : ref;
}

type DecisionTabId = 'decision' | '5w3h';

type FiveW3HDimensionKey =
  | 'why'
  | 'what'
  | 'who'
  | 'when'
  | 'where'
  | 'how'
  | 'how_much'
  | 'how_to_measure';

interface FiveW3HField {
  label: string;
  value: string;
}

interface FiveW3HRecord {
  label: string;
  value: string;
}

interface FiveW3HRow {
  key: FiveW3HDimensionKey;
  title: string;
  fields: FiveW3HField[];
  source: string;
  evidence: FiveW3HRecord[];
}

function buildFiveW3HRows({
  decision,
  liveGoal,
  selectedSuite,
  selectedProfile,
  selectedWorkspace,
  selectedVerifier,
  costCapText,
  costEstimateText,
  authModeText,
}: {
  decision: PendingDecision;
  liveGoal: BoardGoal | null;
  selectedSuite: ExecutableSuiteOption | null;
  selectedProfile: { ref: string; label?: string } | null;
  selectedWorkspace: { ref: string; label?: string; read_only?: { ref: string; label?: string }[] } | null;
  selectedVerifier: { ref: string; label?: string } | null;
  costCapText: string;
  costEstimateText: string;
  authModeText: string;
}): FiveW3HRow[] {
  const source = utteranceSourceLabel(decision.utteranceSource, decision.utteranceTurnSequence);
  const rawUtterance = decision.utterance.trim();
  const utterance = rawUtterance || '未知（未提供原话）';
  const goalEvidence = liveGoal && liveGoal.id === decision.goalId ? liveGoal : null;
  const operatorText = '本机会话用户（后端未返回具体账号）';
  const requiredChecksText = goalEvidence?.required_checks?.length
    ? goalEvidence.required_checks.map((rc) => `${rc.label}（${rc.scope} · ${rc.verifier_ref}）`).join('；')
    : '未知（未登记 required_checks）';
  const verifierRefsText = goalEvidence?.required_checks?.length
    ? Array.from(new Set(goalEvidence.required_checks.map((rc) => rc.verifier_ref))).join('、')
    : '未知（后端未返回）';
  const frozenGoalRevision = decision.goalRevision || goalEvidence?.revision || 0;
  const goalNameRevision = decision.goalId
    ? `${decision.goalTitle || goalEvidence?.title || '未命名目标'}（${decision.goalId} · r${frozenGoalRevision}）`
    : '未知（未关联目标）';

  if (decision.kind === 'create_goal') {
    const contextGoalText = decision.contextGoalId
      ? `${decision.contextGoalTitle || decision.contextGoalId}（${decision.contextGoalId} · r${decision.contextGoalRevision}）`
      : '当前未选择目标';
    return [
      {
        key: 'why',
        title: 'Why · 业务动机',
        fields: [{ label: '业务动机', value: '未知' }],
        source: '后端未返回业务动机字段',
        evidence: [{ label: '业务动机记录', value: '未知（后端未返回业务动机字段）' }],
      },
      {
        key: 'what',
        title: 'What · 原话目标与验收标准',
        fields: [
          { label: '原话目标', value: utterance },
          { label: '验收标准', value: '未知（新建目标尚未提供）' },
        ],
        source: `${source}；新目标尚未有验收记录`,
        evidence: [
          { label: '本轮原话', value: utterance },
          { label: '原话来源', value: source },
          {
            label: '目标名称与修订',
            value: `新建目标（尚未生成标识与修订）；归属工程 ${decision.workspaceLabel}（${decision.workspaceId || '未知'}）`,
          },
          { label: '验收标准', value: '未知（新建目标尚未提供）' },
        ],
      },
      {
        key: 'who',
        title: 'Who · 人员与执行者',
        fields: [
          { label: '操作人', value: operatorText },
          { label: '执行者', value: '尚未选择（不启动）' },
        ],
        source: '当前会话；未启动执行',
        evidence: [
          { label: '操作人记录', value: operatorText },
          { label: '执行者记录', value: '尚未选择（不启动执行）' },
        ],
      },
      {
        key: 'when',
        title: 'When · 时间',
        fields: [{ label: '时间记录', value: '未知（后端未返回）' }],
        source: '后端未返回时间字段',
        evidence: [{ label: '时间记录', value: '未知（后端未返回）' }],
      },
      {
        key: 'where',
        title: 'Where · 工程与目标范围',
        fields: [
          { label: '工程', value: `${decision.workspaceLabel}（${decision.workspaceId || '未知'}）` },
          { label: '目标范围', value: '新目标归属当前工程；现有目标不会被修改或接收这段文字' },
        ],
        source: '会话工程与当前目标上下文',
        evidence: [
          { label: '工程记录', value: `${decision.workspaceLabel}（${decision.workspaceId || '未知'}）` },
          { label: '现有目标', value: contextGoalText },
          { label: '范围说明', value: '仅新建目标，现有目标不会被修改或接收这段文字' },
        ],
      },
      {
        key: 'how',
        title: 'How · 执行方式',
        fields: [{ label: '执行方式', value: '仅新建目标：不选择套件、不启动执行、不发送给旧目标' }],
        source: '＋目标入口与既有创建目标接口边界',
        evidence: [
          { label: '操作入口', value: '＋目标入口' },
          { label: '执行边界', value: '仅新建目标；不选择套件、不启动执行、不发送给旧目标' },
        ],
      },
      {
        key: 'how_much',
        title: 'How much · 成本上限与本轮估价',
        fields: [
          { label: '成本上限', value: '不适用' },
          { label: '本轮估价', value: '不适用（不启动执行）' },
        ],
        source: '不启动执行，无任务费用',
        evidence: [
          { label: '成本上限记录', value: '不适用（不启动执行）' },
          { label: '本轮估价记录', value: '不适用（不启动执行）' },
        ],
      },
      {
        key: 'how_to_measure',
        title: 'How to Measure · 独立核验方法',
        fields: [{ label: '独立核验方法', value: '未知（新建目标不启动执行，未提供独立验收方法）' }],
        source: '新目标尚无 required_checks / 验收器',
        evidence: [{ label: '核验记录', value: '未知（新目标尚无 required_checks / 验收器）' }],
      },
    ];
  }

  if (decision.kind === 'dispatch_l2') {
    const readOnlyText = selectedWorkspace?.read_only?.length
      ? selectedWorkspace.read_only.map((r) => r.label || r.ref).join('、')
      : '未知（未提供只读参考目录）';
    const profileText = selectedProfile
      ? formatRefOption(selectedProfile.label, selectedProfile.ref)
      : '未知（未取得可用执行档位）';
    const workspaceText = selectedWorkspace
      ? formatRefOption(selectedWorkspace.label, selectedWorkspace.ref)
      : '未知（未取得可用工程）';
    const suiteText = selectedSuite
      ? `${selectedSuite.name}（${selectedSuite.suite_id}@${selectedSuite.suite_revision}）`
      : '未知（后端未提供可用套件）';
    const verifierText = selectedVerifier
      ? formatRefOption(selectedVerifier.label, selectedVerifier.ref)
      : '未知（未取得独立验收器）';
    const targetRecord = decision.goalId
      ? goalNameRevision
      : `将新建目标（尚未生成标识与修订）；归属工程 ${decision.workspaceLabel}（${decision.workspaceId || '未知'}）`;
    return [
      {
        key: 'why',
        title: 'Why · 业务动机',
        fields: [{ label: '业务动机', value: '未知' }],
        source: '后端未返回业务动机字段',
        evidence: [{ label: '业务动机记录', value: '未知（后端未返回业务动机字段）' }],
      },
      {
        key: 'what',
        title: 'What · 原话目标与验收标准',
        fields: [
          { label: '原话目标', value: utterance },
          { label: '目标说明', value: textOrUnknown(goalEvidence?.objective) },
          { label: '验收标准', value: joinOrUnknown(goalEvidence?.acceptance) },
        ],
        source: `${source}；目标对象 board.goals 说明与 acceptance 字段`,
        evidence: [
          { label: '本轮原话', value: utterance },
          { label: '原话来源', value: source },
          { label: '目标名称与修订', value: targetRecord },
          { label: '目标说明', value: textOrUnknown(goalEvidence?.objective) },
          { label: '验收标准', value: joinOrUnknown(goalEvidence?.acceptance) },
          { label: '必检项', value: requiredChecksText },
        ],
      },
      {
        key: 'who',
        title: 'Who · 人员与执行者',
        fields: [
          { label: '操作人', value: operatorText },
          { label: '执行者', value: profileText },
        ],
        source: '当前会话；后端执行档位列表',
        evidence: [
          { label: '操作人记录', value: operatorText },
          { label: '执行者记录', value: profileText },
          { label: '执行档位标识', value: selectedProfile?.ref || '未知（未取得可用执行档位）' },
        ],
      },
      {
        key: 'when',
        title: 'When · 时间',
        fields: [{ label: '时间记录', value: '未知（后端未返回）' }],
        source: '后端未返回排期或时间字段',
        evidence: [{ label: '时间记录', value: '未知（后端未返回排期或时间字段）' }],
      },
      {
        key: 'where',
        title: 'Where · 工程与目标范围',
        fields: [
          { label: '工程', value: `${decision.workspaceLabel}（${decision.workspaceId || '未知'}）` },
          { label: '目标', value: decision.goalId ? goalNameRevision : '将新建目标' },
          { label: '编码工程', value: workspaceText },
          { label: '只读', value: readOnlyText },
        ],
        source: '会话工程/目标归属；后端可用工程与只读目录',
        evidence: [
          { label: '工程记录', value: `${decision.workspaceLabel}（${decision.workspaceId || '未知'}）` },
          { label: '目标归属', value: decision.goalId ? goalNameRevision : '将新建目标（尚未生成标识与修订）' },
          { label: '编码工程', value: workspaceText },
          { label: '只读参考目录', value: readOnlyText },
        ],
      },
      {
        key: 'how',
        title: 'How · 执行方式',
        fields: [
          { label: '执行方式', value: '隔离副本 + 独立验收；沿用现有目标更新、套件选择与启动接口' },
          { label: '执行套件', value: suiteText },
          { label: '权限模式', value: authModeText },
        ],
        source: '后端套件清单、能力字段与界面点选配置',
        evidence: [
          { label: '执行套件', value: suiteText },
          { label: '执行者', value: profileText },
          { label: '权限模式', value: authModeText },
          { label: '隔离方式', value: '隔离副本 + 独立验收' },
        ],
      },
      {
        key: 'how_much',
        title: 'How much · 成本上限与本轮估价',
        fields: [
          { label: '成本上限', value: costCapText },
          { label: '本轮估价', value: costEstimateText },
        ],
        source: '预算接口返回；未返回时标未知',
        evidence: [
          { label: '成本上限记录', value: costCapText },
          { label: '本轮估价记录', value: costEstimateText },
        ],
      },
      {
        key: 'how_to_measure',
        title: 'How to Measure · 独立核验方法',
        fields: [
          { label: '独立验收器', value: verifierText },
          { label: '必检项', value: requiredChecksText },
        ],
        source: '后端验收器列表；目标 required_checks 字段',
        evidence: [
          { label: '独立验收器', value: verifierText },
          { label: '验收器标识', value: selectedVerifier?.ref || '未知（未取得独立验收器）' },
          { label: '必检项', value: requiredChecksText },
          { label: '目标', value: targetRecord },
        ],
      },
    ];
  }

  const optionIds = decision.options.map((o) => o.id).join(' / ') || '无';
  return [
    {
      key: 'why',
      title: 'Why · 业务动机',
      fields: [{ label: '业务动机', value: '未知' }],
      source: '后端未返回业务动机字段',
      evidence: [{ label: '业务动机记录', value: '未知（后端未返回业务动机字段）' }],
    },
    {
      key: 'what',
      title: 'What · 原话目标与验收标准',
      fields: [
        { label: '原话目标（任务请求）', value: textOrUnknown(decision.taskGoal) },
        { label: '本轮原话', value: utterance },
        { label: '验收标准', value: joinOrUnknown(goalEvidence?.acceptance) },
      ],
      source: '任务详情 goal 字段（冻结）；目标 acceptance 字段',
      evidence: [
        { label: '本轮原话', value: utterance },
        { label: '原话来源', value: source },
        { label: '任务请求', value: textOrUnknown(decision.taskGoal) },
        { label: '目标名称与修订', value: goalNameRevision },
        { label: '验收标准', value: joinOrUnknown(goalEvidence?.acceptance) },
      ],
    },
    {
      key: 'who',
      title: 'Who · 人员与执行者',
      fields: [
        { label: '操作人', value: operatorText },
        { label: '执行者', value: textOrUnknown(decision.taskProfileRef) },
      ],
      source: '当前会话；任务详情 profile_ref',
      evidence: [
        { label: '操作人记录', value: operatorText },
        { label: '任务执行者', value: textOrUnknown(decision.taskProfileRef) },
        { label: '任务标识', value: `${decision.taskId}（修订 r${decision.taskRevision}）` },
      ],
    },
    {
      key: 'when',
      title: 'When · 时间',
      fields: [
        { label: '权限发起时间', value: decision.permissionAt ? decision.permissionAt : '未知（后端未返回）' },
      ],
      source: decision.permissionAt ? '权限请求 at 字段' : '后端未返回时间字段',
      evidence: [
        { label: '权限发起时间', value: decision.permissionAt ? decision.permissionAt : '未知（后端未返回）' },
        { label: '任务标识', value: `${decision.taskId}（修订 r${decision.taskRevision}）` },
      ],
    },
    {
      key: 'where',
      title: 'Where · 工程与目标范围',
      fields: [
        { label: '工程', value: `${decision.workspaceLabel}（${decision.workspaceId || '未知'}）` },
        { label: '目标', value: goalNameRevision },
        { label: '任务', value: decision.taskId },
        { label: '运行', value: decision.run },
        { label: '许可引用', value: decision.permissionRef },
      ],
      source: '当前工程/目标归属；任务详情 pending 权限记录',
      evidence: [
        { label: '工程记录', value: `${decision.workspaceLabel}（${decision.workspaceId || '未知'}）` },
        { label: '目标归属', value: goalNameRevision },
        { label: '任务标识', value: `${decision.taskId}（修订 r${decision.taskRevision}）` },
        { label: '运行标识', value: decision.run },
        { label: '许可引用', value: decision.permissionRef },
      ],
    },
    {
      key: 'how',
      title: 'How · 执行方式',
      fields: [
        { label: '执行方式', value: '仅按所选后端明确选项提交（allow_once 或 reject）；不推断、不兜底放行' },
        { label: '当前可用选项', value: optionIds },
      ],
      source: `后端权限 options 原始 id；权限请求：${decision.permissionRef}；可用选项：${optionIds}`,
      evidence: [
        { label: '可选权限项', value: optionIds },
        { label: '权限引用', value: decision.permissionRef },
        { label: '权限用途', value: decision.purpose || '未知（后端未返回用途）' },
        { label: '运行标识', value: decision.run },
        { label: '任务标识', value: `${decision.taskId}（修订 r${decision.taskRevision}）` },
      ],
    },
    {
      key: 'how_much',
      title: 'How much · 成本上限与本轮估价',
      fields: [
        { label: '成本上限', value: '未知（后端未返回）' },
        { label: '本轮估价', value: '未知（后端未返回任务实际费用）' },
      ],
      source: '权限决定不新增启动费用；任务费用接口未返回',
      evidence: [
        { label: '成本上限记录', value: '未知（后端未返回）' },
        { label: '本轮估价记录', value: '未知（后端未返回任务实际费用）' },
      ],
    },
    {
      key: 'how_to_measure',
      title: 'How to Measure · 独立核验方法',
      fields: [
        { label: '必检项', value: requiredChecksText },
        { label: '独立验收器', value: verifierRefsText },
      ],
      source: '目标 required_checks 字段（后端返回）',
      evidence: [
        { label: '必检项', value: requiredChecksText },
        { label: '独立验收器', value: verifierRefsText },
        { label: '目标', value: goalNameRevision },
      ],
    },
  ];
}

function DecisionFiveW3HPanel({
  rows,
  onOpenEvidence,
}: {
  rows: FiveW3HRow[];
  onOpenEvidence: (row: FiveW3HRow, trigger: HTMLElement) => void;
}) {
  return (
    <div className="l3wb-5w3h-list">
      {rows.map((row) => (
        <section key={row.key} className="l3wb-5w3h-row" aria-label={row.title}>
          <div className="l3wb-5w3h-head">
            <h3 className="l3wb-5w3h-title">{row.title}</h3>
            <button
              type="button"
              className="l3wb-evidence-trigger"
              aria-label={`查看依据：${row.title}`}
              onClick={(e) => onOpenEvidence(row, e.currentTarget)}
            >
              查看依据
            </button>
          </div>
          <dl className="l3wb-5w3h-fields">
            {row.fields.map((field) => (
              <div key={field.label} className="l3wb-5w3h-field">
                <dt>{field.label}</dt>
                <dd>{field.value}</dd>
              </div>
            ))}
          </dl>
        </section>
      ))}
    </div>
  );
}

function DecisionEvidenceDrawer({
  row,
  onClose,
  fallbackFocusRef,
}: {
  row: FiveW3HRow | null;
  onClose: () => void;
  fallbackFocusRef: React.RefObject<HTMLElement | null>;
}) {
  return (
    <NativeDialog
      open={Boolean(row)}
      title={row ? `依据：${row.title}` : '决策依据'}
      onClose={onClose}
      closeLabel="关闭依据"
      className="l3wb-evidence-drawer"
      fallbackFocusRef={fallbackFocusRef}
      footer={
        row ? (
          <button type="button" className="btn" onClick={onClose}>
            返回决策
          </button>
        ) : undefined
      }
    >
      {row ? (
        <div className="l3wb-evidence-content">
          <section className="l3wb-evidence-section" aria-label="当前值">
            <h3>当前值</h3>
            <dl className="l3wb-evidence-dl">
              {row.fields.map((field) => (
                <div key={field.label} className="l3wb-evidence-row">
                  <dt>{field.label}</dt>
                  <dd>{field.value}</dd>
                </div>
              ))}
            </dl>
          </section>
          <section className="l3wb-evidence-section" aria-label="来源说明">
            <h3>来源说明</h3>
            <p className="l3wb-evidence-source">{row.source}</p>
          </section>
          <section className="l3wb-evidence-section" aria-label="具体记录">
            <h3>具体记录</h3>
            <dl className="l3wb-evidence-dl">
              {row.evidence.map((record) => (
                <div key={record.label} className="l3wb-evidence-row">
                  <dt>{record.label}</dt>
                  <dd>{record.value}</dd>
                </div>
              ))}
            </dl>
          </section>
        </div>
      ) : null}
    </NativeDialog>
  );
}

export function PendingDecisionDialog({
  decision,
  validation,
  liveGoal,
  dispatchOptions,
  dispatchOptionsLoading,
  dispatchOptionsError,
  suites,
  costCapText,
  costEstimateText,
  authModeText,
  permissionValidation,
  submitting,
  errorMessage,
  onClose,
  onConfirm,
}: PendingDecisionDialogProps) {
  const [selectedSuiteKey, setSelectedSuiteKey] = useState('');
  const [profileRef, setProfileRef] = useState('');
  const [workspaceRef, setWorkspaceRef] = useState('');
  const [verifierRef, setVerifierRef] = useState('');
  const [activeTab, setActiveTab] = useState<DecisionTabId>('decision');
  const [evidenceKey, setEvidenceKey] = useState<FiveW3HDimensionKey | null>(null);
  const tabIdPrefix = useId();
  const tabRefs = useRef<Record<DecisionTabId, HTMLButtonElement | null>>({ decision: null, '5w3h': null });
  const evidenceTriggerRef = useRef<HTMLElement | null>(null);

  const decisionId = decision?.id ?? '';
  const decisionKind = decision?.kind ?? '';

  // 每次打开新决策都重置为当前可用默认配置；确认前不写任何后端状态
  useEffect(() => {
    setSelectedSuiteKey('');
    setProfileRef('');
    setWorkspaceRef('');
    setVerifierRef('');
    setActiveTab('decision');
    setEvidenceKey(null);
    evidenceTriggerRef.current = null;
  }, [decisionId]);

  const availableProfiles = (dispatchOptions?.profiles ?? []).filter((p) => p.available);
  const workspaces = dispatchOptions?.workspaces ?? [];
  const selectedWorkspaceCandidate = workspaces.find((w) => w.ref === workspaceRef) ?? null;
  const allowedVerifiers = (dispatchOptions?.verifiers ?? []).filter(
    (v) =>
      !selectedWorkspaceCandidate?.verifier_refs?.length ||
      selectedWorkspaceCandidate.verifier_refs.includes(v.ref),
  );

  useEffect(() => {
    if (decisionKind !== 'dispatch_l2' || submitting) return;
    if (suites.length > 0 && !suites.some((s) => `${s.suite_id}@${s.suite_revision}` === selectedSuiteKey)) {
      const preferred =
        suites.find(
          (s) =>
            s.suite_id === liveGoal?.suite?.suite_id &&
            s.suite_revision === liveGoal?.suite?.suite_revision,
        ) ?? suites[0];
      setSelectedSuiteKey(`${preferred.suite_id}@${preferred.suite_revision}`);
    }
  }, [decisionKind, liveGoal?.suite?.suite_id, liveGoal?.suite?.suite_revision, selectedSuiteKey, submitting, suites]);

  useEffect(() => {
    if (decisionKind !== 'dispatch_l2' || submitting) return;
    if (availableProfiles.length > 0 && !availableProfiles.some((p) => p.ref === profileRef)) {
      const preferred = availableProfiles.find((p) => p.ref === 'mcode') ?? availableProfiles[0];
      setProfileRef(preferred.ref);
    }
  }, [availableProfiles, decisionKind, profileRef, submitting]);

  useEffect(() => {
    if (decisionKind !== 'dispatch_l2' || submitting) return;
    if (workspaces.length > 0 && !workspaces.some((w) => w.ref === workspaceRef)) {
      setWorkspaceRef(workspaces[0].ref);
    }
  }, [decisionKind, submitting, workspaceRef, workspaces]);

  useEffect(() => {
    if (decisionKind !== 'dispatch_l2' || submitting) return;
    if (allowedVerifiers.length > 0) {
      if (!allowedVerifiers.some((v) => v.ref === verifierRef)) {
        setVerifierRef(allowedVerifiers[0].ref);
      }
    } else if (verifierRef) {
      setVerifierRef('');
    }
  }, [allowedVerifiers, decisionKind, submitting, verifierRef]);

  if (!decision) {
    return (
      <NativeDialog open={false} title="待决策确认" onClose={onClose}>
        {null}
      </NativeDialog>
    );
  }

  const baseBlocked = validation.status !== 'active';
  const selectedSuite =
    suites.find((s) => `${s.suite_id}@${s.suite_revision}` === selectedSuiteKey) ?? null;
  const selectedProfile = availableProfiles.find((p) => p.ref === profileRef) ?? null;
  const selectedWorkspace = workspaces.find((w) => w.ref === workspaceRef) ?? null;
  const selectedVerifier = allowedVerifiers.find((v) => v.ref === verifierRef) ?? null;
  const permissionBlocked =
    decision.kind === 'permission' && (!permissionValidation || !permissionValidation.ok);
  const effectiveBlocked = baseBlocked || permissionBlocked;
  const blockedReason = baseBlocked
    ? validation.reason
    : decision.kind === 'permission' && permissionValidation && !permissionValidation.ok
      ? permissionValidation.reason
      : '';

  const utteranceText = decision.utterance.trim();
  const sourceLabel = utteranceSourceLabel(decision.utteranceSource, decision.utteranceTurnSequence);
  const fiveW3HRows = buildFiveW3HRows({
    decision,
    liveGoal,
    selectedSuite,
    selectedProfile,
    selectedWorkspace,
    selectedVerifier,
    costCapText,
    costEstimateText,
    authModeText,
  });
  const evidenceRow = fiveW3HRows.find((row) => row.key === evidenceKey) ?? null;

  const handleTabKeyDown = (e: React.KeyboardEvent<HTMLDivElement>) => {
    const order: DecisionTabId[] = ['decision', '5w3h'];
    const current = order.indexOf(activeTab);
    let next: DecisionTabId | null = null;
    if (e.key === 'ArrowRight' || e.key === 'ArrowDown') next = order[(current + 1) % order.length];
    else if (e.key === 'ArrowLeft' || e.key === 'ArrowUp') next = order[(current - 1 + order.length) % order.length];
    else if (e.key === 'Home') next = order[0];
    else if (e.key === 'End') next = order[order.length - 1];
    if (!next) return;
    e.preventDefault();
    setActiveTab(next);
    tabRefs.current[next]?.focus();
  };

  const handleOpenEvidence = (row: FiveW3HRow, trigger: HTMLElement) => {
    evidenceTriggerRef.current = trigger;
    setEvidenceKey(row.key);
  };

  const canConfirmCreate =
    decision.kind === 'create_goal' && !submitting && !effectiveBlocked && Boolean(utteranceText);
  const canConfirmDispatch =
    decision.kind === 'dispatch_l2' &&
    !submitting &&
    !effectiveBlocked &&
    Boolean(utteranceText) &&
    !dispatchOptionsLoading &&
    !dispatchOptionsError &&
    Boolean(selectedSuite && selectedProfile && selectedWorkspace && selectedVerifier);
  const canConfirm =
    decision.kind === 'create_goal'
      ? canConfirmCreate
      : decision.kind === 'dispatch_l2'
        ? canConfirmDispatch
        : false;

  const dialogTitle =
    decision.kind === 'create_goal'
      ? '从当前文字新建目标'
      : decision.kind === 'dispatch_l2'
        ? '确认交棒 L2 执行'
        : '权限决策';

  const handleFormSubmit = (e: React.FormEvent) => {
    e.preventDefault();
    if (decision.kind === 'create_goal') {
      if (canConfirmCreate) onConfirm({});
      return;
    }
    if (decision.kind === 'dispatch_l2') {
      if (!canConfirmDispatch || !selectedSuite || !selectedProfile || !selectedWorkspace || !selectedVerifier) return;
      onConfirm({
        suiteId: selectedSuite.suite_id,
        suiteRevision: selectedSuite.suite_revision,
        profileRef: selectedProfile.ref,
        workspaceRef: selectedWorkspace.ref,
        verifierRef: selectedVerifier.ref,
        readRefs: (selectedWorkspace.read_only ?? []).map((r) => r.ref),
      });
    }
  };

  const permissionOptions: FrozenPermissionOption[] =
    decision.kind === 'permission' && permissionValidation?.ok ? permissionValidation.options : [];
  const canChoosePermission = decision.kind === 'permission' && !submitting && !effectiveBlocked;

  let footer: React.ReactNode;
  if (decision.kind === 'permission') {
    footer = (
      <>
        <button type="button" className="btn" onClick={onClose} disabled={submitting}>
          返回（保留待处理）
        </button>
        {canChoosePermission
          ? permissionOptions.map((opt) => (
              <button
                key={opt.id}
                type="button"
                className={`btn ${opt.id === 'reject' ? 'btn-danger' : 'btn-primary'}`}
                disabled={submitting}
                onClick={() => onConfirm({ permissionOptionId: opt.id })}
              >
                {submitting ? '提交中...' : permissionOptionLabel(opt.id)}
              </button>
            ))
          : null}
      </>
    );
  } else {
    footer = (
      <>
        <button type="button" className="btn" onClick={onClose} disabled={submitting}>
          {decision.kind === 'dispatch_l2' ? '返回（保留原话）' : '取消'}
        </button>
        <button
          type="submit"
          form="l3wb-pending-decision-form"
          className="btn btn-primary"
          disabled={!canConfirm}
        >
          {submitting
            ? '处理中...'
            : decision.kind === 'create_goal'
              ? '确认新建目标'
              : '授权并启动 L2 执行'}
        </button>
      </>
    );
  }

  return (
    <>
      <NativeDialog
        open
        title={dialogTitle}
        onClose={onClose}
        size="wide"
        closeDisabled={submitting}
        footer={footer}
        className="l3wb-decision-dialog"
      >
        <form
          id="l3wb-pending-decision-form"
          key={decision.id}
          className="t55-dialog-stack l3wb-decision-stack"
          onSubmit={handleFormSubmit}
        >
          <div
            className="l3wb-decision-tabs"
            role="tablist"
            aria-label="决策内容页签"
            onKeyDown={handleTabKeyDown}
          >
            <button
              ref={(el) => { tabRefs.current.decision = el; }}
              type="button"
              role="tab"
              id={`${tabIdPrefix}-tab-decision`}
              className="l3wb-decision-tab"
              aria-selected={activeTab === 'decision'}
              aria-controls={`${tabIdPrefix}-panel-decision`}
              tabIndex={activeTab === 'decision' ? 0 : -1}
              onClick={() => setActiveTab('decision')}
            >
              本次决策
            </button>
            <button
              ref={(el) => { tabRefs.current['5w3h'] = el; }}
              type="button"
              role="tab"
              id={`${tabIdPrefix}-tab-5w3h`}
              className="l3wb-decision-tab"
              aria-selected={activeTab === '5w3h'}
              aria-controls={`${tabIdPrefix}-panel-5w3h`}
              tabIndex={activeTab === '5w3h' ? 0 : -1}
              onClick={() => setActiveTab('5w3h')}
            >
              5W3H
            </button>
          </div>
          <div
            id={`${tabIdPrefix}-panel-decision`}
            role="tabpanel"
            aria-labelledby={`${tabIdPrefix}-tab-decision`}
            hidden={activeTab !== 'decision'}
            className="l3wb-decision-tabpanel"
          >
        <section className="t55-section-box" aria-label="本次待决策">
          {decision.kind === 'dispatch_l2' ? (
            <>
              <div className="t55-question-prompt">
                {decision.goalId
                  ? `用本轮原话启动「${decision.goalTitle}」的受控 L2 执行？`
                  : '当前没有目标：用本轮原话新建目标并启动受控 L2 执行？'}
              </div>
              <div className="field-help">本轮原话（{sourceLabel}）：</div>
              <blockquote className="t55-inline-code" style={{ margin: 0 }}>
                {utteranceText || '未知'}
              </blockquote>
              <dl className="t55-meta-grid">
                <div className="t55-meta-row">
                  <dt>目标归属</dt>
                  <dd>
                    {decision.goalId
                      ? `${decision.goalTitle}（${decision.goalId} · r${decision.goalRevision}）`
                      : '将新建目标（当前未选择目标）'}
                  </dd>
                </div>
                <div className="t55-meta-row">
                  <dt>执行套件</dt>
                  <dd>
                    {selectedSuite
                      ? `${selectedSuite.name}（${selectedSuite.suite_id}@${selectedSuite.suite_revision}）`
                      : '未知（后端未提供可用编码套件）'}
                  </dd>
                </div>
                <div className="t55-meta-row">
                  <dt>执行者</dt>
                  <dd>
                    {selectedProfile
                      ? formatRefOption(selectedProfile.label, selectedProfile.ref)
                      : '未知（未取得可用执行档位）'}
                  </dd>
                </div>
                <div className="t55-meta-row">
                  <dt>编码工程</dt>
                  <dd>
                    {selectedWorkspace
                      ? formatRefOption(selectedWorkspace.label, selectedWorkspace.ref)
                      : '未知（未取得可用工程）'}
                    {selectedWorkspace?.read_only?.length
                      ? `；只读：${selectedWorkspace.read_only.map((r) => r.label || r.ref).join('、')}`
                      : ''}
                  </dd>
                </div>
                <div className="t55-meta-row">
                  <dt>独立验收器</dt>
                  <dd>
                    {selectedVerifier
                      ? formatRefOption(selectedVerifier.label, selectedVerifier.ref)
                      : '未知（未取得独立验收器）'}
                  </dd>
                </div>
                <div className="t55-meta-row">
                  <dt>成本上限</dt>
                  <dd>{costCapText}</dd>
                </div>
                <div className="t55-meta-row">
                  <dt>本轮估价</dt>
                  <dd>{costEstimateText}</dd>
                </div>
                <div className="t55-meta-row">
                  <dt>权限模式</dt>
                  <dd>{authModeText}</dd>
                </div>
              </dl>
            </>
          ) : null}

          {decision.kind === 'create_goal' ? (
            <>
              <div className="t55-question-prompt">用主输入框这段文字新建目标？</div>
              <div className="field-help">本轮原话（{sourceLabel}）：</div>
              <blockquote className="t55-inline-code" style={{ margin: 0 }}>
                {utteranceText || '未知'}
              </blockquote>
              <dl className="t55-meta-grid">
                <div className="t55-meta-row">
                  <dt>目标归属</dt>
                  <dd>{decision.workspaceLabel}（{decision.workspaceId || '未知工程标识'}）</dd>
                </div>
                <div className="t55-meta-row">
                  <dt>现有目标</dt>
                  <dd>
                    {decision.contextGoalId
                      ? `${decision.contextGoalTitle || decision.contextGoalId}（不会被修改或接收这段文字）`
                      : '当前未选择目标'}
                  </dd>
                </div>
                <div className="t55-meta-row">
                  <dt>费用</dt>
                  <dd>不适用（不启动执行）</dd>
                </div>
              </dl>
            </>
          ) : null}

          {decision.kind === 'permission' ? (
            <>
              <div className="t55-question-prompt">
                {decision.goalTitle || decision.contextGoalTitle} 的执行任务请求权限确认？
              </div>
              <div className="field-help">本轮原话（{sourceLabel}）：</div>
              <blockquote className="t55-inline-code" style={{ margin: 0 }}>
                {utteranceText || '未知'}
              </blockquote>
              <dl className="t55-meta-grid">
                <div className="t55-meta-row">
                  <dt>归属目标</dt>
                  <dd>
                    {decision.goalTitle || decision.contextGoalTitle}（{decision.goalId} · r{decision.goalRevision}）
                  </dd>
                </div>
                <div className="t55-meta-row">
                  <dt>工程</dt>
                  <dd>{decision.workspaceLabel}（{decision.workspaceId || '未知工程标识'}）</dd>
                </div>
                <div className="t55-meta-row">
                  <dt>执行者</dt>
                  <dd>{textOrUnknown(decision.taskProfileRef)}</dd>
                </div>
                <div className="t55-meta-row">
                  <dt>权限用途</dt>
                  <dd>{decision.purpose || '未知（后端未返回用途）'}</dd>
                </div>
                <div className="t55-meta-row">
                  <dt>费用</dt>
                  <dd>未知（后端未返回任务实际费用）</dd>
                </div>
              </dl>
            </>
          ) : null}

          {blockedReason ? (
            <div className="status-banner warn" role="alert" aria-live="polite">
              {blockedReason}
            </div>
          ) : null}

          {decision.kind === 'dispatch_l2' && dispatchOptionsLoading ? (
            <div className="field-help" role="status">正在读取可用执行配置…</div>
          ) : null}
          {decision.kind === 'dispatch_l2' && dispatchOptionsError ? (
            <div className="status-banner warn" role="alert">{dispatchOptionsError}</div>
          ) : null}
          {decision.kind === 'dispatch_l2' && !effectiveBlocked && !dispatchOptionsLoading && !dispatchOptionsError && (!selectedSuite || !selectedProfile || !selectedWorkspace || !selectedVerifier) ? (
            <div className="status-banner warn" role="status">
              当前缺少可用执行配置：{!selectedSuite ? '编码套件' : ''}{!selectedProfile ? ' 执行者' : ''}{!selectedWorkspace ? ' 编码工程' : ''}{!selectedVerifier ? ' 独立验收器' : ''}；缺失时不会启动。
            </div>
          ) : null}
        </section>

        {decision.kind === 'dispatch_l2' ? (
          <>
            <details className="t55-source-details" aria-label="更改执行配置">
              <summary>更改执行配置</summary>
              <div className="t55-source-body">
                <div
                  className="l3wb-dispatch-grid"
                  style={{ gridTemplateColumns: 'repeat(2, minmax(0, 1fr))' }}
                >
                  <label className="l3wb-field">
                    <span>执行套件</span>
                    <select
                      aria-label="执行套件"
                      value={selectedSuite ? selectedSuiteKey : ''}
                      disabled={effectiveBlocked || submitting || dispatchOptionsLoading}
                      onChange={(e) => setSelectedSuiteKey(e.target.value)}
                    >
                      {suites.length === 0 ? <option value="">未知（未取得可用套件）</option> : null}
                      {suites.map((s) => {
                        const key = `${s.suite_id}@${s.suite_revision}`;
                        return (
                          <option key={key} value={key}>
                            {s.name || s.suite_id} ({s.suite_id}@{s.suite_revision})
                          </option>
                        );
                      })}
                    </select>
                  </label>
                  <label className="l3wb-field">
                    <span>执行者</span>
                    <select
                      aria-label="执行者"
                      value={selectedProfile ? selectedProfile.ref : ''}
                      disabled={effectiveBlocked || submitting || dispatchOptionsLoading}
                      onChange={(e) => setProfileRef(e.target.value)}
                    >
                      {availableProfiles.length === 0 ? <option value="">未知（未取得可用执行档位）</option> : null}
                      {availableProfiles.map((p) => (
                        <option key={p.ref} value={p.ref}>{p.label || p.ref} ({p.ref})</option>
                      ))}
                    </select>
                  </label>
                  <label className="l3wb-field">
                    <span>编码工程</span>
                    <select
                      aria-label="编码工程"
                      value={selectedWorkspace ? selectedWorkspace.ref : ''}
                      disabled={effectiveBlocked || submitting || dispatchOptionsLoading}
                      onChange={(e) => setWorkspaceRef(e.target.value)}
                    >
                      {workspaces.length === 0 ? <option value="">未知（未取得可用工程）</option> : null}
                      {workspaces.map((w) => (
                        <option key={w.ref} value={w.ref}>{w.label} ({w.ref})</option>
                      ))}
                    </select>
                  </label>
                  <label className="l3wb-field">
                    <span>独立验收器</span>
                    <select
                      aria-label="独立验收器"
                      value={selectedVerifier ? selectedVerifier.ref : ''}
                      disabled={effectiveBlocked || submitting || dispatchOptionsLoading}
                      onChange={(e) => setVerifierRef(e.target.value)}
                    >
                      {allowedVerifiers.length === 0 ? <option value="">未知（未取得独立验收器）</option> : null}
                      {allowedVerifiers.map((v) => (
                        <option key={v.ref} value={v.ref}>{v.label} ({v.ref})</option>
                      ))}
                    </select>
                  </label>
                </div>
              </div>
            </details>
          </>
        ) : null}


          </div>
          <div
            id={`${tabIdPrefix}-panel-5w3h`}
            role="tabpanel"
            aria-labelledby={`${tabIdPrefix}-tab-5w3h`}
            hidden={activeTab !== '5w3h'}
            className="l3wb-decision-tabpanel"
          >
            <DecisionFiveW3HPanel rows={fiveW3HRows} onOpenEvidence={handleOpenEvidence} />
          </div>
        {errorMessage ? (
          <div className="status-banner error" role="alert" aria-live="assertive">
            <strong>处理失败：</strong>
            {errorMessage}
          </div>
        ) : null}
        </form>
      </NativeDialog>
      <DecisionEvidenceDrawer
        row={evidenceRow}
        onClose={() => setEvidenceKey(null)}
        fallbackFocusRef={evidenceTriggerRef}
      />
    </>
  );
}
