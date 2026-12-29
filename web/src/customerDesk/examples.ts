import type { Generate } from './channel';

export const questions = [
  ['白 M 库存', 'D17 白色 M 码有货吗？'],
  ['可换红色', 'D17 白 M 缺货，可以换红色 M，多少钱？'],
  ['红 M 数量', 'D17 红色 M 码还有几件？'],
  ['只要白色', 'D17 白色 M 码，我只要白色。'],
] as const;

// 离线模板只回放已知示例，不对任意输入猜测意图。
const white = '这款连衣裙白色 M 码暂时缺货。';
const red = '这款连衣裙红色 M 码有 3 件，单价 299 元。';
const alternate = '白色 M 码暂时缺货，同款红色 M 码有 3 件，单价 299 元。';
const examples = new Map([
  [questions[0][1], white], [questions[2][1], red], [questions[3][1], white],
  [questions[1][1], alternate],
  [questions[0][1] + questions[1][1], alternate],
  [questions[0][1] + questions[3][1], white],
]);

export const replay: Generate = async messages => {
  const draft = examples.get(messages.join('')) ?? '';
  return {
    can_send: Boolean(draft), draft, model: '内置示例', elapsed_ms: 0,
    reason: draft ? '仅回放内置示例' : '这组问题不在离线示例中，请店员手动回复。',
  };
};
