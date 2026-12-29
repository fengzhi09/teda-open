import { CHAT_AGENT_REF_L3_MODEL } from '../api/chatL3';
import { formatGoalAssertion } from './assertionDisplay';
import type { ChatGoalOffer } from './types';
import './goalStart.css';

export interface GoalOfferCardProps {
  offer: ChatGoalOffer;
  canPreview: boolean;
  canStart: boolean;
  bound?: boolean;
  onOpenPreview: (offer: ChatGoalOffer) => void;
}

export function GoalOfferCard({
  offer,
  canPreview,
  canStart,
  bound = false,
  onOpenPreview,
}: GoalOfferCardProps) {
  const constraints = offer.draft.constraints ?? [];
  const acceptance = offer.draft.acceptance ?? [];
  const steps = offer.steps ?? [];
  const assertions = offer.assertions ?? [];

  if (bound) return (
    <section className="goal-offer-card" aria-label="原目标方案" data-offer-id={offer.offer_id}>
      <h3 className="goal-offer-title">原目标方案</h3>
      {steps.length > 0 && <ol className="goal-offer-list">
        {steps.map((step, index) => <li key={index}>{step}</li>)}
      </ol>}
      <button type="button" className="btn btn-primary" disabled={!canPreview || !canStart}
        onClick={() => onOpenPreview(offer)}>核对方案</button>
    </section>
  );

  return (
    <section
      className="goal-offer-card"
      aria-label="结构化正式目标提议"
      data-offer-id={offer.offer_id}
    >
      <div className="goal-offer-head">
        <span className="goal-offer-badge">正式目标提议（未创建 · 未启动）</span>
        <span className="goal-offer-note">
          提议编号：{offer.offer_id}
          {offer.agent_ref === CHAT_AGENT_REF_L3_MODEL
            ? ' · 来源：L3 独立推理模型（l3-model，与 L2 执行器独立）'
            : offer.agent_ref
              ? ` · 顾问：${offer.agent_ref}`
              : ''}
        </span>
      </div>

      <h3 className="goal-offer-title">{offer.draft.title || '未命名目标提议'}</h3>
      {offer.draft.objective ? (
        <p className="goal-offer-objective">{offer.draft.objective}</p>
      ) : null}

      {steps.length > 0 ? (
        <div className="goal-offer-section">
          <div className="goal-offer-section-title">实施步骤</div>
          <ol className="goal-offer-list">
            {steps.map((step, idx) => (
              <li key={`${idx}-${step}`}>{step}</li>
            ))}
          </ol>
        </div>
      ) : null}

      {constraints.length > 0 ? (
        <div className="goal-offer-section">
          <div className="goal-offer-section-title">约束条件</div>
          <ul className="goal-offer-list">
            {constraints.map((item, idx) => (
              <li key={`${idx}-${item}`}>{item}</li>
            ))}
          </ul>
        </div>
      ) : null}

      {acceptance.length > 0 ? (
        <div className="goal-offer-section">
          <div className="goal-offer-section-title">验收条件</div>
          <ul className="goal-offer-list">
            {acceptance.map((item, idx) => (
              <li key={`${idx}-${item}`}>{item}</li>
            ))}
          </ul>
        </div>
      ) : null}

      {assertions.length > 0 ? (
        <div className="goal-offer-section">
          <div className="goal-offer-section-title">
            结构化可检查项（{assertions.length} 项）
          </div>
          <ul className="goal-offer-list">
            {assertions.map((item, idx) => (
              <li key={`${idx}-${item.path}`} data-assertion-kind={item.kind}>
                {formatGoalAssertion(item)}
              </li>
            ))}
          </ul>
          <div className="goal-offer-note">
            文本检查只核对文件中的字面文本，不等于行为已验证；行为检查仅在隔离验收容器内调用导出，预览与确认前不执行项目代码。
          </div>
        </div>
      ) : null}

      <div className="goal-offer-note">
        查看提议的任务设置。只有选择「确认执行」后，才会创建目标并开始任务。
      </div>

      <div className="goal-offer-actions">
        {canPreview && canStart ? (
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => onOpenPreview(offer)}
          >
            新建任务
          </button>
        ) : (
          <span className="goal-offer-note" role="status">
            当前会话无法查看任务设置或开始执行。
          </span>
        )}
      </div>
    </section>
  );
}
