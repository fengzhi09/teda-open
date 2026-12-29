import type { ChatGoalAssertion } from './types';

function deepCloneJsonValue<T>(value: T): T {
  if (Array.isArray(value)) {
    return value.map((entry) => deepCloneJsonValue(entry)) as unknown as T;
  }
  if (value !== null && typeof value === 'object') {
    const out: Record<string, unknown> = {};
    for (const [key, entry] of Object.entries(value as Record<string, unknown>)) {
      out[key] = deepCloneJsonValue(entry);
    }
    return out as unknown as T;
  }
  return value;
}

/**
 * 把提议断言转换为可提交的纯契约数据：只保留 kind/name/path/text/json_path/value，
 * 深拷贝嵌套数组与 JSON 值，绝不把界面临时字段或共享引用带入 ui.goals.start。
 */
export function cloneGoalAssertionForStart(item: ChatGoalAssertion): ChatGoalAssertion {
  const out: ChatGoalAssertion = { kind: item.kind, path: item.path };
  if (item.name) out.name = item.name;
  if (item.text !== undefined) out.text = item.text;
  if (item.json_path && item.json_path.length > 0) out.json_path = [...item.json_path];
  if (item.value !== undefined) out.value = deepCloneJsonValue(item.value);
  return out;
}

// 只根据已校验数据生成展示文字，不执行任何项目代码；文本检查与行为检查明确区分。
export function formatGoalAssertion(item: ChatGoalAssertion): string {
  const name = item.name ? `${item.name}：` : '';
  switch (item.kind) {
    case 'file_contains':
      return `${name}文本检查 · ${item.path} 包含 ${JSON.stringify(item.text ?? '')}`;
    case 'file_not_contains':
      return `${name}文本检查 · ${item.path} 不包含 ${JSON.stringify(item.text ?? '')}`;
    case 'json_equals':
      return `${name}值检查 · ${item.path} 字段 ${(item.json_path ?? []).join('.')} = ${JSON.stringify(item.value)}`;
    case 'file_refs':
      return `${name}引用检查 · ${item.path} 字段 ${(item.json_path ?? []).join('.')}`;
    case 'js_export_equals': {
      const value = (item.value ?? null) as { args?: unknown; expected?: unknown } | null;
      const args = Array.isArray(value?.args) ? value.args : [];
      return `${name}行为检查 · ${item.path} 导出 ${item.text}；入参 ${JSON.stringify(args)}；预期 ${JSON.stringify(value?.expected)}；仅隔离验收容器内调用，预览不执行`;
    }
    default:
      return `${name}${item.kind} · ${item.path}`;
  }
}
