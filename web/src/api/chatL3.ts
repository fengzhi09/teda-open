import type { ChatAgent, ChatCapabilities, ChatL3Mode, ChatUsage } from './types';

export const CHAT_AGENT_REF_L3_MODEL = 'l3-model';

export interface ResolvedL3ChatSelection {
  mode: ChatL3Mode | string;
  agent: ChatAgent | null;
  agentRef: string;
  label: string;
  model: string;
  adviserSummary: string;
  error: string;
  blocked: boolean;
}

/**
 * 严格按优先级解析 L3 对话入口：
 *  1. 存在 L3 配置错误时就地阻断，绝不静默回退到 mcode/codex；
 *  2. independent 模式优先选中 l3-model，绝不被已安装的 mcode/codex 覆盖；
 *  3. fixed_adviser 模式优先选中指定 adviser_agent，不可用或未登记时阻断且不回退；
 *  4. 未配置或 default 模式沿用已有默认策略。
 */
export function resolveL3ChatSelection(chatCaps?: ChatCapabilities | null): ResolvedL3ChatSelection {
  const agents = chatCaps?.agents ?? [];
  const l3 = chatCaps?.l3;

  if (l3) {
    const explicitErr = l3.error?.trim() ?? '';
    if (explicitErr || l3.mode === 'error') {
      const error = explicitErr || 'L3 模型配置无效，已阻止静默外发。';
      return {
        mode: 'error',
        agent: null,
        agentRef: '',
        label: 'L3 配置错误',
        model: l3.model?.trim() || '',
        adviserSummary: 'L3 配置错误',
        error,
        blocked: true,
      };
    }

    if (l3.mode === 'independent') {
      const found = agents.find((a) => a.ref === CHAT_AGENT_REF_L3_MODEL) ?? null;
      const model = l3.model?.trim() || found?.default_model?.trim() || '';
      if (found && found.available) {
        const label = l3.label?.trim() || found.label || 'L3 独立推理模型';
        return {
          mode: 'independent',
          agent: found,
          agentRef: found.ref,
          label,
          model,
          adviserSummary: model ? `L3 独立模型 · ${model}` : `L3 独立模型 · ${label}`,
          error: '',
          blocked: false,
        };
      }
      return {
        mode: 'independent',
        agent: found,
        agentRef: '',
        label: 'L3 独立模型（不可用）',
        model,
        adviserSummary: model ? `L3 独立模型（不可用 · ${model}）` : 'L3 独立模型（不可用）',
        error:
          found?.unavailable_reason?.trim() ||
          '已配置 L3 独立推理模型（l3-model），但当前不可用（不会静默改用 mcode/codex），请检查 L3 配置。',
        blocked: true,
      };
    }

    if (l3.mode === 'fixed_adviser') {
      const target = l3.adviser_agent?.trim() || '';
      const model = l3.model?.trim() || '';
      const found = target ? agents.find((a) => a.ref === target) ?? null : null;
      if (found && found.available) {
        const label = found.label || found.ref;
        return {
          mode: 'fixed_adviser',
          agent: found,
          agentRef: found.ref,
          label,
          model: model || found.default_model?.trim() || '',
          adviserSummary: model ? `L3 固定顾问 · ${found.ref}（${model}）` : `L3 固定顾问 · ${found.ref}`,
          error: '',
          blocked: false,
        };
      }
      const reason = found
        ? `固定顾问指定的 Agent（${target}）当前不可用：${found.unavailable_reason?.trim() || '未安装或未完成本机配置'}（不会静默改用其他 Agent）。`
        : `固定顾问指定的 Agent（${target || '未指定'}）未在后台登记（不会静默改用其他 Agent），请检查 L3 配置。`;
      return {
        mode: 'fixed_adviser',
        agent: found,
        agentRef: '',
        label: `L3 固定顾问（${target || '未指定'}不可用）`,
        model,
        adviserSummary: `L3 固定顾问（${target || '未指定'}不可用）`,
        error: reason,
        blocked: true,
      };
    }
  }

  const fallback = agents.find((a) => a.available) ?? agents[0] ?? null;
  const label = fallback?.label || fallback?.ref || '默认顾问';
  return {
    mode: 'default',
    agent: fallback,
    agentRef: fallback?.ref ?? 'default',
    label,
    model: fallback?.default_model?.trim() || '',
    adviserSummary: label,
    error: '',
    blocked: false,
  };
}

export function formatChatUsageSummary(usage?: ChatUsage | null): string {
  if (!usage) return '';
  const parts: string[] = [];
  if (usage.model?.trim()) {
    parts.push(`L3 模型 ${usage.model.trim()}`);
  }
  if (typeof usage.total_tokens === 'number' && usage.total_tokens > 0) {
    const prompt = usage.prompt_tokens ?? 0;
    const comp = usage.completion_tokens ?? 0;
    parts.push(`${usage.total_tokens} tok（输入 ${prompt} / 输出 ${comp}）`);
  }
  if (typeof usage.elapsed_ms === 'number' && usage.elapsed_ms > 0) {
    parts.push(`${(usage.elapsed_ms / 1000).toFixed(1)}s`);
  }
  return parts.join(' · ');
}
