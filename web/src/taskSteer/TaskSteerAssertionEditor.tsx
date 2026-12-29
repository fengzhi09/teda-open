import { DeleteOutlined, PlusOutlined } from '@ant-design/icons';
import {
  assertionKindLabel,
  createEmptyAssertionDraft,
  validateAssertionDrafts,
} from './taskSteerUtils';
import type { TaskSteerAssertionDraft, TaskSteerAssertionKind } from './types';

export interface TaskSteerAssertionEditorProps {
  drafts: TaskSteerAssertionDraft[];
  onChange: (next: TaskSteerAssertionDraft[]) => void;
  disabled?: boolean;
  emptyHint: string;
  addLabel?: string;
  idPrefix: string;
  testId?: string;
}

const ASSERTION_KINDS: TaskSteerAssertionKind[] = [
  'file_contains',
  'file_not_contains',
  'json_equals',
  'file_refs',
];

/**
 * 纯声明式补充验收断言编辑器（可复用于补充要求输入与冻结候选补断言复验）：
 * - 仅允许后端封闭声明式类型（file_contains / file_not_contains / json_equals / file_refs）；
 * - 纯数据描述，不提供任意命令或可执行脚本输入；
 * - 即时按后端规则校验相对路径、JSON 路径与合法 JSON 值。
 */
export function TaskSteerAssertionEditor({
  drafts,
  onChange,
  disabled = false,
  emptyHint,
  addLabel = '添加声明式断言',
  idPrefix,
  testId = 'ts-assertion-editor',
}: TaskSteerAssertionEditorProps) {
  const validation = validateAssertionDrafts(drafts);

  const handleAdd = () => {
    onChange([...drafts, createEmptyAssertionDraft('file_contains')]);
  };

  const handleRemove = (id: string) => {
    onChange(drafts.filter((item) => item.id !== id));
  };

  const handleUpdate = (id: string, patch: Partial<TaskSteerAssertionDraft>) => {
    onChange(drafts.map((item) => (item.id === id ? { ...item, ...patch } : item)));
  };

  return (
    <div className="ts-assertion-editor" data-testid={testId}>
      <div className="ts-assertion-head">
        <span className="field-help">
          仅支持声明式纯数据断言（不含脚本或命令）；路径须为候选内相对路径。
        </span>
        <button
          type="button"
          className="btn btn-sm"
          disabled={disabled || drafts.length >= 256}
          onClick={handleAdd}
        >
          <PlusOutlined aria-hidden="true" />
          <span>{addLabel}</span>
        </button>
      </div>

      {drafts.length === 0 ? (
        <div className="ts-note" data-testid={`${testId}-empty`}>
          {emptyHint}
        </div>
      ) : (
        <div className="ts-assertion-list">
          {drafts.map((item, idx) => {
            const rowErr = validation.errorsById[item.id];
            const kindId = `${idPrefix}-kind-${item.id}`;
            const nameId = `${idPrefix}-name-${item.id}`;
            const pathId = `${idPrefix}-path-${item.id}`;
            const textId = `${idPrefix}-text-${item.id}`;
            const jsonPathId = `${idPrefix}-jsonpath-${item.id}`;
            const valueId = `${idPrefix}-value-${item.id}`;
            const needsText =
              item.kind === 'file_contains' || item.kind === 'file_not_contains';
            const needsJsonPath =
              item.kind === 'json_equals' || item.kind === 'file_refs';
            const needsValue = item.kind === 'json_equals';

            return (
              <div
                key={item.id}
                className={`ts-assertion-card${rowErr ? ' is-error' : ''}`}
                data-testid={`${testId}-row-${idx}`}
              >
                <div className="ts-assertion-card-head">
                  <span className="badge">断言 #{idx + 1}</span>
                  <button
                    type="button"
                    className="btn btn-sm btn-ghost"
                    disabled={disabled}
                    aria-label={`移除断言 #${idx + 1}`}
                    onClick={() => handleRemove(item.id)}
                  >
                    <DeleteOutlined aria-hidden="true" />
                    <span>移除</span>
                  </button>
                </div>

                <div className="ts-form-grid">
                  <div className="ts-form-row">
                    <label htmlFor={kindId} className="field-label">
                      断言类型
                    </label>
                    <select
                      id={kindId}
                      className="ts-select"
                      value={item.kind}
                      disabled={disabled}
                      onChange={(e) =>
                        handleUpdate(item.id, {
                          kind: e.target.value as TaskSteerAssertionKind,
                        })
                      }
                    >
                      {ASSERTION_KINDS.map((kind) => (
                        <option key={kind} value={kind}>
                          {assertionKindLabel(kind)}
                        </option>
                      ))}
                    </select>
                  </div>

                  <div className="ts-form-row">
                    <label htmlFor={nameId} className="field-label">
                      断言名称（可选）
                    </label>
                    <input
                      id={nameId}
                      type="text"
                      className="ts-input"
                      value={item.name}
                      disabled={disabled}
                      placeholder="例如：校验导出说明"
                      onChange={(e) => handleUpdate(item.id, { name: e.target.value })}
                    />
                  </div>
                </div>

                <div className="ts-form-row">
                  <label htmlFor={pathId} className="field-label">
                    目标文件相对路径
                  </label>
                  <input
                    id={pathId}
                    type="text"
                    className="ts-input mono"
                    value={item.path}
                    disabled={disabled}
                    placeholder="例如：src/summary.md 或 config/result.json"
                    onChange={(e) => handleUpdate(item.id, { path: e.target.value })}
                  />
                </div>

                {needsText ? (
                  <div className="ts-form-row">
                    <label htmlFor={textId} className="field-label">
                      {item.kind === 'file_contains' ? '必须包含的文本' : '禁止包含的文本'}
                    </label>
                    <input
                      id={textId}
                      type="text"
                      className="ts-input"
                      value={item.text}
                      disabled={disabled}
                      placeholder="输入精确匹配子串"
                      onChange={(e) => handleUpdate(item.id, { text: e.target.value })}
                    />
                  </div>
                ) : null}

                {needsJsonPath ? (
                  <div className={needsValue ? 'ts-form-grid' : undefined}>
                    <div className="ts-form-row">
                      <label htmlFor={jsonPathId} className="field-label">
                        JSON 字段路径（点分或 JSON 字符串数组）
                      </label>
                      <input
                        id={jsonPathId}
                        type="text"
                        className="ts-input mono"
                        value={item.jsonPathText}
                        disabled={disabled}
                        placeholder='例如：meta.version 或 ["files","entry"]'
                        onChange={(e) => handleUpdate(item.id, { jsonPathText: e.target.value })}
                      />
                    </div>

                    {needsValue ? (
                      <div className="ts-form-row">
                        <label htmlFor={valueId} className="field-label">
                          期望 JSON 值
                        </label>
                        <input
                          id={valueId}
                          type="text"
                          className="ts-input mono"
                          value={item.valueText}
                          disabled={disabled}
                          placeholder='例如："ok"、true、2'
                          onChange={(e) => handleUpdate(item.id, { valueText: e.target.value })}
                        />
                      </div>
                    ) : null}
                  </div>
                ) : null}

                {rowErr ? (
                  <div className="ts-assertion-error" role="alert">
                    {rowErr}
                  </div>
                ) : null}
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}
