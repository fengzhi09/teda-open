'use strict';
(function () {
  const $ = (id) => document.getElementById(id);
  let csrf = '';
  let scopeInfo = null;
  let detailSeq = 0;
  // sessionGen 是内存中的页面会话代次，只供 /api/item 判断详情结果是否仍属于当前页面会话，不参与服务端认证。
  let sessionGen = 0;
  // 资料模式仅由完整有效的 #project-plan? 查询进入；仅待核的随机命令号在当前标签页按授权隔离保存。
  let projectMode = null;
  let planGen = 0;
  let planInfo = null;
  let planBudget = null;
  let planCommand = null;
  let planExpiryTimer = 0;
  let planSendBusy = false;

  function setMessage(text) { $('message').textContent = text || ''; }
  function scopeText(scope) {
    if (!scope) return '';
    const parts = [];
    if (scope.person_id) parts.push('本人：' + scope.person_id);
    if (scope.project_ref) parts.push('工程：' + scope.project_ref);
    if (scope.role) parts.push('当前角色：' + scope.role);
    parts.push('只读范围：本人当前工程、当前角色下的原任务只读待办与详情');
    parts.push('查看费用：零（只读，不启动推理）');
    parts.push('原任务费用：待核对（无权威数据时不推算）');
    return parts.join('；');
  }
  // clearDetail 同步清空详情，并使此前发出的详情请求作废：迟到的旧响应不得再回填详情或提示。
  function clearDetail() {
    detailSeq++;
    $('detail').replaceChildren();
    $('detail-section').hidden = true;
  }
  function clearData() {
    scopeInfo = null;
    $('item-list').replaceChildren();
    clearDetail();
    $('list-empty').hidden = true;
    $('content-section').hidden = true;
    $('scope-section').hidden = true;
    $('scope-meta').textContent = '';
    $('content-meta').textContent = '';
  }
  function showLogin(msg) {
    // 当前会话已失效或结束：先推进页面会话代次，此前发出的详情请求不得再改动界面。
    sessionGen++;
    csrf = '';
    clearData();
    invalidateProjectPlan();
    $('project-plan-status').textContent = '';
    $('project-plan-message').textContent = '';
    $('status').hidden = false;
    if (projectMode) {
      $('scope-section').hidden = true;
      $('content-section').hidden = true;
      $('project-plan-section').hidden = false;
      if (msg && msg.indexOf('会话') === 0) {
        $('project-plan-message').textContent = '会话无效或已失效，旧信息已清空。请重新使用通行密钥登录；登录后会自动核对当前固定版本。';
      }
    }
    $('login-section').hidden = false;
    $('status').textContent = msg || '尚未登录。';
  }
  function showScope(scope) {
    clearData();
    scopeInfo = scope || null;
    $('login-section').hidden = true;
    $('status').textContent = '已通过通行密钥验证，尚未接受只读范围。';
    $('scope-section').hidden = false;
    $('scope-meta').textContent = scopeText(scope);
  }
  function showContent() {
    const keep = scopeInfo;
    clearData();
    scopeInfo = keep;
    $('login-section').hidden = true;
    $('scope-section').hidden = true;
    $('status').textContent = '已接受只读范围。';
    $('content-section').hidden = false;
    $('content-meta').textContent = scopeText(scopeInfo);
  }
  const part = name => $('project-plan-' + name);
  const clearPlanParts = (...names) => names.forEach(name => part(name).replaceChildren());
  const notifyPlan = text => {
    const node = part('message');
    node.textContent = text;
    node.hidden = !text;
  };
  const planRow = (label, value) => {
    const dt = document.createElement('dt');
    const dd = document.createElement('dd');
    dt.textContent = label;
    dd.textContent = value;
    return [dt, dd];
  };
  const isPlanCurrent = (gen, session) => gen === planGen && session === sessionGen;
  const planAlive = () => Boolean(planInfo && Date.parse(planInfo.expires_at) > Date.now());
  const clearPlanBudget = () => {
    planBudget = null;
    part('budget').hidden = true;
    clearPlanParts('budget-info');
    part('budget-confirm').disabled = part('budget-cancel').disabled = false;
  };
  const resetPlanWork = () => {
    clearPlanBudget();
    planCommand = null;
    part('form').reset();
    part('text').value = '';
    part('text').disabled = part('send').disabled = false;
    part('reply-section').hidden = true;
    clearPlanParts('reply-meta', 'reply-text');
  };
  const failPlan = text => {
    invalidateProjectPlan();
    notifyPlan(text);
  };
  const parseProjectMode = () => {
    const prefix = '#project-plan?';
    if (!location.hash.startsWith(prefix)) return null;
    const query = new URLSearchParams(location.hash.slice(prefix.length));
    const keys = ['instance_id', 'workspace_id', 'goal_id', 'spec_revision'];
    if ([...query.entries()].length !== 4 || !keys.every(key => query.getAll(key).length === 1)) return null;
    const values = keys.map(key => query.get(key));
    if (values.some(value => !value)) return null;
    const specRevision = Number(values[3]);
    if (!/^[1-9]\d*$/.test(values[3]) || !Number.isSafeInteger(specRevision)) return null;
    return { instance_id: values[0], workspace_id: values[1], goal_id: values[2], spec_revision: specRevision };
  };
  const enterProjectPlanPage = () => {
    ['help', 'status', 'scope-section', 'content-section'].forEach(id => { $(id).hidden = true; });
    part('section').hidden = false;
    const heading = document.querySelector('h1');
    if (heading) heading.textContent = '本人规划资料';
    document.title = '本人规划资料';
  };
  const showProjectPlanHome = () => { $('login-section').hidden = true; const staleStatus = $('status'); if (staleStatus) { staleStatus.hidden = true; staleStatus.textContent = ''; } };
  const invalidateProjectPlan = () => {
    clearTimeout(planExpiryTimer);
    planExpiryTimer = 0;
    planGen += 1;
    planInfo = null;
    planSendBusy = false;
    resetPlanWork();
    pendingKey = '';
    part('recovery').hidden = true;
    clearPlanParts('info', 'status', 'meta');
    ['approve', 'revoke', 'work', 'form', 'body'].forEach(name => { part(name).hidden = true; });
    notifyPlan('');
  };
  const terminalPlanMessage = status => status === 'revoked'
    ? '已撤回，原文件未改动。重新使用需登记新版本。'
    : '已失效，须核对新版本。';
  const isTerminalPlan = (plan, status) => Boolean(plan && typeof plan === 'object'
    && plan.goal_id === projectMode.goal_id
    && Number(plan.spec_revision) === projectMode.spec_revision
    && ['revoked', 'invalidated', 'superseded'].includes(plan.status)
    && (!status || plan.status === status));
  const showTerminalPlan = status => {
    clearPendingPlan();
    invalidateProjectPlan();
    notifyPlan(terminalPlanMessage(status));
  };
  const validPlan = (plan, status, sha) => {
    if (!plan || typeof plan !== 'object' || plan.goal_id !== projectMode.goal_id) return false;
    if (Number(plan.spec_revision) !== projectMode.spec_revision) return false;
    if (!['pending', 'active'].includes(plan.status)) return false;
    if ((status && plan.status !== status) || (sha && plan.sha256 !== sha)) return false;
    return ['title', 'path', 'model', 'purpose', 'sha256', 'ref', 'expires_at']
      .every(key => typeof plan[key] === 'string' && plan[key].length > 0)
      && Date.parse(plan.expires_at) > Date.now();
  };
  const renderPlan = plan => {
    planInfo = plan;
    planSendBusy = false;
    resetPlanWork();
    part('info').replaceChildren(...[
      ['本人', scopeInfo.person_id], ['工程', scopeInfo.project_ref],
      ['标题', plan.title], ['规格', String(plan.spec_revision)],
      ['路径', plan.path], ['用途', plan.purpose],
      ['顾问', plan.model], ['期限', new Date(plan.expires_at).toLocaleString()],
      ['摘要', plan.sha256],
    ].flatMap(([label, value]) => planRow(label, value)));
    part('status').textContent = {
      pending: '待批准（同一版本一次确认后可继续使用）',
      active: '已批准（同一版本一次确认后可继续使用）',
    }[plan.status] || '未知';
    part('meta').textContent = plan.status === 'pending'
      ? '已核对本机文件，当前仅预览。确认前不发送给顾问，不授权执行。'
      : plan.status === 'active'
        ? '可发送计划或继续提问，不授权执行，规划可能产生费用。'
        : '';
    const active = plan.status === 'active';
    part('body').hidden = false;
    part('approve').hidden = plan.status !== 'pending';
    part('revoke').hidden = !active;
    part('approve').disabled = part('revoke').disabled = false;
    part('work').hidden = part('form').hidden = !active;
    notifyPlan('');
    schedulePlanExpiry();
    if (active) void restorePendingPlan(plan);
  };
  const expirePlan = gen => {
    if (gen !== planGen || !planInfo) return;
    clearPendingPlan();
    invalidateProjectPlan();
    notifyPlan('规划资料已到期并清除，请重新核对当前版本。');
  };
  const schedulePlanExpiry = () => {
    clearTimeout(planExpiryTimer);
    if (!planInfo) return;
    const gen = planGen;
    const arm = () => {
      if (gen !== planGen) return;
      const left = planInfo ? Date.parse(planInfo.expires_at) - Date.now() : -1;
      if (left <= 0) return expirePlan(gen);
      planExpiryTimer = setTimeout(arm, Math.min(left, 0x7fffffff));
    };
    arm();
  };
  const runPlanPost = async (body, gen, session) => {
    try {
      const data = await post('/api/project-plan', body, true, session);
      return isPlanCurrent(gen, session) ? { data } : null;
    } catch (e) {
      handlePlanError(e, gen, session);
      return null;
    }
  };
  const inspectProjectPlan = async () => {
    const gen = planGen;
    const session = sessionGen;
    notifyPlan('正在核对当前规划资料…');
    const result = await runPlanPost({ ...projectMode, action: 'inspect' }, gen, session);
    if (!result) return;
    if (isTerminalPlan(result.data)) return showTerminalPlan(result.data.status);
    if (!validPlan(result.data)) return failPlan('规划资料与当前目标或版本不一致，请联系工程登记者重新核对。');
    renderPlan(result.data);
  };
  const startProjectPlanInspect = () => inspectProjectPlan();
  const refreshProjectPlan = () => {
    invalidateProjectPlan();
    inspectProjectPlan();
  };
  const approveProjectPlan = async () => {
    if (planSendBusy || !planInfo || planInfo.status !== 'pending') return;
    if (!planAlive()) return expirePlan(planGen);
    const current = planInfo;
    const gen = planGen;
    const session = sessionGen;
    const ref = current.ref;
    const sha = current.sha256;
    planSendBusy = true;
    part('approve').disabled = true;
    notifyPlan('正在提交批准…');
    const result = await runPlanPost({ ...projectMode, action: 'approve', ref }, gen, session);
    if (!result) return;
    if (!planAlive()) return expirePlan(gen);
    const data = result.data;
    const matched = validPlan(data, 'active', sha)
      && data.ref === ref
      && ['title', 'path', 'model', 'purpose', 'sha256', 'ref', 'expires_at']
        .every(key => data[key] === current[key]);
    if (!matched) return failPlan('批准结果与当前版本不一致，请联系工程登记者重新核对。');
    renderPlan(data);
  };
  const revokeProjectPlan = async () => {
    if (!planInfo || planInfo.status !== 'active') return;
    if (!planAlive()) return expirePlan(planGen);
    const key = pendingKey;
    const ref = planInfo.ref;
    const session = sessionGen;
    invalidateProjectPlan();
    const gen = planGen;
    notifyPlan('正在撤回并清空本页…');
    const result = await runPlanPost({ ...projectMode, action: 'revoke', ref }, gen, session);
    if (!result) return;
    if (!isTerminalPlan(result.data)) {
      notifyPlan('撤回结果未确认，请联系工程登记者重新核对当前版本。');
      return;
    }
    clearPendingPlan(key);
    showTerminalPlan(result.data.status);
  };
  const formatPlanMoney = (value, currency) => {
    if (typeof value !== 'number' || !Number.isFinite(value)) return '价格未知';
    const amount = (value / 1_000_000).toLocaleString('zh-CN', { maximumFractionDigits: 6 });
    return `${amount} ${currency}`;
  };
  const showBudget = (budget, commandId, gen) => {
    if (!isPlanCurrent(gen, sessionGen)) return;
    if (!planAlive()) return expirePlan(gen);
    const current = planInfo;
    const valid = budget && current && planCommand && planCommand.id === commandId
      && budget.needs_confirmation === true
      && typeof budget.approval_id === 'string' && budget.approval_id;
    if (!valid) return failPlan('报价信息与当前规划不一致，请联系工程登记者重新核对。');
    planBudget = budget;
    planSendBusy = false;
    const known = budget.known === true;
    const currency = typeof budget.currency === 'string' && budget.currency.trim() ? budget.currency.trim() : '未注明';
    const model = typeof budget.model === 'string' && budget.model.trim() ? budget.model.trim() : '未注明';
    const amount = known ? formatPlanMoney(budget.amount, currency) : '价格未知';
    const limit = known ? formatPlanMoney(budget.limit, currency) : '价格未知';
    const reason = typeof budget.reason === 'string' && budget.reason.trim() ? budget.reason.trim() : '未说明';
    part('budget-info').replaceChildren(...[
      ['参考计价模型', model], ['币种', currency],
      ['金额', amount], ['限额', limit],
      ['原因', reason],
    ].flatMap(([label, value]) => planRow(label, value)));
    part('budget').hidden = false;
    part('budget-confirm').disabled = part('budget-cancel').disabled = false;
    part('text').disabled = part('send').disabled = true;
    notifyPlan('已生成报价，请核对后确认或取消。确认前不会发送计划。');
  };
  let pendingKey = '';
  const clearAllPendingPlans = () => {
    try {
      for (let i = sessionStorage.length - 1; i >= 0; i--) {
        const key = sessionStorage.key(i);
        if (key && key.startsWith('teda-plan:')) sessionStorage.removeItem(key);
      }
    } catch (_) {}
  };
  const clearPendingPlan = (key = pendingKey) => {
    try {
      if (key) sessionStorage.removeItem(key);
    } catch (_) {}
  };
  const rememberPlan = id => {
    try {
      if (!pendingKey) return false;
      sessionStorage.setItem(pendingKey, id);
      return sessionStorage.getItem(pendingKey) === id;
    } catch (_) { return false; }
  };
  const validReceipt = receipt => Boolean(receipt && typeof receipt === 'object'
    && ['accepted', 'unknown', 'unconfirmed', 'completed'].includes(receipt.status));
  const receiptSummary = receipt => {
    const label = {
      accepted: '已受理，尚未结算',
      unknown: '结果不明',
      unconfirmed: '未查到，可能未受理',
      completed: '已完成（原答复不留存）',
    }[receipt.status] || '状态不明';
    const tokens = Number.isInteger(receipt.total_tokens) && receipt.total_tokens > 0
      ? receipt.total_tokens + ' 个词元'
      : '未知';
    return `原收据显示${label}，用量为${tokens}。`;
  };
  const showPlanRecovery = text => {
    planSendBusy = false;
    clearPlanBudget();
    clearPlanParts('reply-meta', 'reply-text');
    if (planCommand) planCommand.text = '';
    part('text').value = '';
    part('work').hidden = false;
    part('form').hidden = true;
    part('recovery').hidden = false;
    part('reply-section').hidden = true;
    part('text').disabled = part('send').disabled = true;
    part('check').disabled = part('new').disabled = false;
    notifyPlan(text);
  };
  const restorePendingPlan = async plan => {
    const gen = planGen, session = sessionGen;
    pendingKey = '';
    part('send').disabled = part('text').disabled = true;
    try {
      const scope = JSON.stringify([projectMode, scopeInfo.person_id, plan.ref]);
      const buf = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(scope));
      if (!isPlanCurrent(gen, session) || planInfo !== plan || !planAlive()) return;
      pendingKey = 'teda-plan:' + [...new Uint8Array(buf)].map(b => b.toString(16).padStart(2, '0')).join('');
      const id = sessionStorage.getItem(pendingKey);
      if (id) {
        if (!/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(id)) {
          return notifyPlan('本机待核命令号无效，暂时无法发送。');
        }
        planCommand = { id, text: '' };
        return showPlanRecovery('上次咨询可能已收费。请先查询原收据，不会自动重发。');
      }
      part('text').disabled = part('send').disabled = false;
    } catch (_) {
      if (isPlanCurrent(gen, session)) notifyPlan('无法核对原收据，暂时无法发送。');
    }
  };
  const matchesReceipt = (data, current, commandId) => data && current && current.status === 'active'
    && data.ref === current.ref && data.sha256 === current.sha256
    && data.goal_id === projectMode.goal_id && Number(data.spec_revision) === projectMode.spec_revision
    && data.command_id === commandId && validReceipt(data.receipt);
  async function checkProjectPlan() {
    if (planSendBusy || !planInfo || planInfo.status !== 'active' || !planCommand
      || !planCommand.id || part('recovery').hidden) return;
    if (!planAlive()) return expirePlan(planGen);
    const gen = planGen;
    const session = sessionGen;
    const plan = planInfo;
    const commandId = planCommand.id;
    planSendBusy = true;
    part('check').disabled = part('new').disabled = true;
    notifyPlan('正在查询原收据…');
    const result = await runPlanPost({
      ...projectMode,
      action: 'receipt',
      ref: plan.ref,
      command_id: commandId,
    }, gen, session);
    if (!result) return;
    if (!isPlanCurrent(gen, session) || planInfo !== plan) return;
    if (!planAlive()) return expirePlan(gen);
    const data = result.data;
    const current = planInfo;
    const receipt = data && data.receipt;
    const ok = matchesReceipt(data, current, commandId);
    if (!ok) {
      showPlanRecovery('查询结果不完整，已保留原单号；可稍后查询原收据或另开一笔咨询（可能再次计费），不会自动重发。');
      return;
    }
    showPlanRecovery(receiptSummary(receipt) + '不会自动重发；如需继续，可另开一笔咨询（可能再次计费）。');
  }
  function startAnotherPlan() {
    if (planSendBusy || !planInfo || planInfo.status !== 'active' || !planCommand
      || !planCommand.id || part('recovery').hidden) return;
    if (!planAlive()) return expirePlan(planGen);
    if (!window.confirm('另开咨询会清除原待核单号。提交新问题可能再次收费。确定继续吗？')) return;
    clearPendingPlan();
    resetPlanWork();
    part('recovery').hidden = true;
    part('form').hidden = false;
    part('work').hidden = false;
    part('text').disabled = part('send').disabled = false;
    notifyPlan('已清除原待核单号。提交新问题可能再次收费。');
  }
  const handlePlanError = (error, gen, session) => {
    const status = error && error.status;
    const message = error && error.message;
    if (!isPlanCurrent(gen, session)) return;
    if (status === 401 || status === 403 || message === 'stale' || message === 'not_authorized') {
      clearPendingPlan();
      return failPlan('请求未通过，请联系工程登记者并重新核对当前版本。');
    }
    if (planInfo && planCommand && planAlive()) {
      return showPlanRecovery('结果未明，已保留原单号。请查询原收据，或另开一笔咨询（可能再次计费）。不会自动重发。');
    }
    return failPlan('尚未核对成功，请检查服务并刷新本页。');
  };
  const sendProjectPlan = async approvalId => {
    if (!planInfo || planInfo.status !== 'active' || planSendBusy || !part('recovery').hidden) return;
    if (!planAlive()) return expirePlan(planGen);
    const confirming = typeof approvalId === 'string' && approvalId.length > 0;
    if (planBudget ? (!confirming || planBudget.approval_id !== approvalId || !planCommand) : confirming) return;
    const textarea = part('text');
    const text = planBudget ? planCommand.text : textarea.value;
    if (!text.trim()) {
      notifyPlan('请先填写规划需求。');
      return;
    }
    const commandId = planBudget ? planCommand.id : crypto.randomUUID();
    const gen = planGen;
    const session = sessionGen;
    const plan = planInfo;
    planSendBusy = true;
    part('send').disabled = textarea.disabled = true;
    part('budget-confirm').disabled = part('budget-cancel').disabled = true;
    notifyPlan(planBudget ? '正在按报价确认并发送规划请求…' : '正在发送规划请求…');
    if (!rememberPlan(commandId)) {
      planSendBusy = false;
      if (planBudget) part('budget-cancel').disabled = false;
      notifyPlan('无法保存本次命令号，未发送请求。请检查浏览器存储。');
      return;
    }
    if (!planBudget) planCommand = { id: commandId, text };
    const body = { ...projectMode, action: 'plan', ref: plan.ref, command_id: commandId, text };
    if (planBudget) body.budget_approval = approvalId;
    const result = await runPlanPost(body, gen, session);
    if (!result) return;
    if (!isPlanCurrent(gen, session) || planInfo !== plan) return;
    if (!planAlive()) return expirePlan(gen);
    const data = result.data;
    const current = planInfo;
    if (data && data.budget && data.budget.needs_confirmation === true) {
      const quoteMatches = current && data.ref === current.ref
        && data.sha256 === current.sha256
        && data.goal_id === projectMode.goal_id
        && Number(data.spec_revision) === projectMode.spec_revision
        && data.command_id === commandId
        && planCommand && planCommand.id === commandId;
      if (!quoteMatches) return showPlanRecovery('报价未确认。请查询原收据，不会自动重发。');
      part('recovery').hidden = true;
      showBudget(data.budget, commandId, gen);
      return;
    }
    const receipt = data && data.receipt;
    const ok = matchesReceipt(data, current, commandId);
    if (!ok) {
      showPlanRecovery('结果不完整，已保留原单号；请查询原收据或另开一笔咨询（可能再次计费），不会自动重发。');
      return;
    }
    if (receipt.status === 'completed'
      && typeof data.reply === 'string' && data.reply.trim().length > 0) {
      if (data.model !== current.model) return showPlanRecovery('顾问不匹配。请核对原收据。');
      planSendBusy = false;
      clearPendingPlan();
      resetPlanWork();
      part('recovery').hidden = true;
      part('reply-section').hidden = false;
      const tokens = Number.isInteger(receipt.total_tokens) && receipt.total_tokens > 0
        ? receipt.total_tokens
        : 0;
      part('reply-meta').textContent = `当前模型：${data.model} · 目标规格：${data.spec_revision} · 本次 SHA-256：${data.sha256}${tokens ? ` · 用量：${tokens} 个词元` : ' · 用量未知'}`;
      part('reply-text').textContent = data.reply;
      notifyPlan('规划回复已载入。');
      return;
    }
    showPlanRecovery(receiptSummary(receipt) + '请查询原收据或另开一笔咨询（可能再次计费），不会自动重发。');
  };
  const cancelBudget = () => {
    if (!planBudget || planSendBusy) return;
    clearPendingPlan();
    planCommand = null;
    clearPlanBudget();
    part('text').disabled = part('send').disabled = false;
    notifyPlan('已取消本次报价，输入已解锁，未发送计划。');
  };

  function b64urlToBytes(s) {
    const pad = '='.repeat((4 - (s.length % 4)) % 4);
    const bin = atob((s + pad).replace(/-/g, '+').replace(/_/g, '/'));
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  }
  function bytesToB64url(buf) {
    const bytes = new Uint8Array(buf);
    let bin = '';
    for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
    return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
  }
  function requestOptions(publicKey) {
    if (!publicKey) throw new Error('missing options');
    if (window.PublicKeyCredential && typeof PublicKeyCredential.parseRequestOptionsFromJSON === 'function') {
      return PublicKeyCredential.parseRequestOptionsFromJSON(publicKey);
    }
    const out = { challenge: b64urlToBytes(publicKey.challenge), rpId: publicKey.rpId, userVerification: publicKey.userVerification || 'required' };
    if (publicKey.timeout) out.timeout = publicKey.timeout;
    if (Array.isArray(publicKey.allowCredentials)) {
      out.allowCredentials = publicKey.allowCredentials.map(function (c) {
        return { type: c.type, id: b64urlToBytes(c.id), transports: c.transports || [] };
      });
    }
    return out;
  }
  function credentialJSON(cred) {
    if (cred && typeof cred.toJSON === 'function') return cred.toJSON();
    const r = cred.response;
    return {
      id: cred.id, rawId: cred.id, type: cred.type,
      response: {
        clientDataJSON: bytesToB64url(r.clientDataJSON),
        authenticatorData: bytesToB64url(r.authenticatorData),
        signature: bytesToB64url(r.signature),
        userHandle: r.userHandle ? bytesToB64url(r.userHandle) : undefined
      }
    };
  }
  async function post(path, body, withCsrf, gen) {
    const headers = { 'Content-Type': 'application/json' };
    if (withCsrf && csrf) headers['X-TEDA-Person-CSRF'] = csrf;
    const res = await fetch(path, { method: 'POST', credentials: 'same-origin', headers: headers, body: JSON.stringify(body || {}) });
    let data = null;
    try { data = await res.json(); } catch (_) { data = null; }
    if (res.status === 401) {
      // gen 是发起请求时的页面会话代次，仅详情传入：旧会话的迟到 401 只作废该次结果，不收起本人内容；
      // 当次会话的 401 仍回到登录页，即使同一会话内已切换详情或刷新列表。
      if (gen !== undefined && gen !== sessionGen) throw new Error('unauthenticated');
      if (data && data.error === 'unauthenticated') clearAllPendingPlans();
      showLogin('会话无效或已失效，请重新登录。');
      throw new Error('unauthenticated');
    }
    if (!res.ok) {
      const err = new Error(data && data.error ? data.error : 'request_failed');
      err.status = res.status;
      throw err;
    }
    return data;
  }
  async function loadItems() {
    clearDetail();
    $('item-list').replaceChildren();
    $('list-empty').hidden = true;
    try {
      const data = await post('/api/items', {}, true);
      const list = $('item-list');
      const items = Array.isArray(data.items) ? data.items : [];
      $('list-empty').hidden = items.length !== 0;
      items.forEach(function (it) {
        const li = document.createElement('li');
        const label = document.createElement('span');
        let text = it.title + '（' + it.status + '，到期 ' + it.expires_at + '）';
        if (it.reminder) text += '；提醒：' + it.reminder;
        label.textContent = text;
        const btn = document.createElement('button');
        btn.type = 'button';
        btn.textContent = '查看详情';
        btn.addEventListener('click', function () { loadDetail(it.task_id, it.request_ref); });
        li.appendChild(label);
        li.appendChild(document.createTextNode(' '));
        li.appendChild(btn);
        list.appendChild(li);
      });
    } catch (e) {
      if (e.message !== 'unauthenticated') setMessage('读取失败，请稍后重试。');
    }
  }
  async function loadDetail(taskId, requestRef) {
    // 打开任何详情先同步移除旧详情；之后若被更新的详情、列表刷新、登录重置或退出作废，则忽略本次结果。
    if ($('content-section').hidden) return;
    clearDetail();
    const seq = detailSeq;
    const gen = sessionGen;
    try {
      const data = await post('/api/item', { task_id: taskId, request_ref: requestRef }, true, gen);
      if (gen !== sessionGen || seq !== detailSeq) return;
      const it = data.item;
      const dl = $('detail');
      dl.replaceChildren();
      const rows = [
        ['标题', it.title], ['状态', it.status], ['任务', it.task_id], ['请求', it.request_ref],
        ['目标', it.goal_id], ['目标修订', String(it.goal_revision)], ['请求修订', String(it.request_revision)],
        ['到期', it.expires_at]
      ];
      if (it.reminder) rows.push(['提醒', it.reminder]);
      if (it.verification) {
        rows.push(['原服务', it.verification.service_name]);
        rows.push(['验证方式', it.verification.method]);
        rows.push(['验证用途', it.verification.purpose]);
        rows.push(['验证状态', it.verification.status]);
        rows.push(['验证到期', it.verification.expires_at]);
      }
      // 只读实物核对结果与本人的待办状态分开显示；只有服务明确给出 verified 才显示实物信息与“已核对”，
      // 未核对时不展示任何包元数据。
      if (it.artifact && it.artifact.status === 'verified') {
        rows.push(['实物类型', it.artifact.build_kind]);
        rows.push(['冻结候选', it.artifact.candidate_id]);
        rows.push(['实物摘要', it.artifact.digest, true]);
        rows.push(['实物核对', '已核对']);
      }
      rows.forEach(function (row) {
        const dt = document.createElement('dt'); dt.textContent = row[0];
        const dd = document.createElement('dd'); dd.textContent = row[1];
        if (row[2]) dd.style.wordBreak = 'break-all';
        dl.appendChild(dt); dl.appendChild(dd);
      });
      $('detail-section').hidden = false;
      setMessage('');
    } catch (e) {
      if (gen !== sessionGen || seq !== detailSeq) return;
      if (e.message !== 'unauthenticated') {
        if (e.status === 404) setMessage('未找到或不可见。');
        else setMessage('读取失败，请稍后重试。');
      }
    }
  }
  async function login() {
    // 新登录建立新的页面会话：先推进代次，上一会话遗留的详情请求不得再改动界面。
    sessionGen++;
    setMessage('');
    invalidateProjectPlan();
    try {
      if (!window.PublicKeyCredential || !navigator.credentials) {
        showLogin('未就绪，请联系已获准登记者。');
        return;
      }
      const optData = await post('/api/login/options', {}, false);
      const publicKey = requestOptions(optData.options && optData.options.publicKey);
      const cred = await navigator.credentials.get({ publicKey: publicKey });
      const ver = await post('/api/login/verify', { challenge_id: optData.challenge_id, credential: credentialJSON(cred) }, false);
      csrf = ver.csrf;
      scopeInfo = ver.scope || null;
      if (projectMode) {
        showProjectPlanHome();
        startProjectPlanInspect();
        return;
      }
      showScope(ver.scope);
    } catch (e) {
      if (e.message !== 'unauthenticated') {
        showLogin('未就绪，请联系已获准登记者。');
      }
    }
  }
  async function acceptScope() {
    if (projectMode) return;
    setMessage('');
    try {
      const data = await post('/api/scope/accept', {}, true);
      csrf = data.csrf;
      showContent();
      await loadItems();
    } catch (e) {
      if (e.message !== 'unauthenticated') setMessage('无法接受只读范围，请稍后重试。');
    }
  }
  async function logout() {
    // 退出一点击就同步作废并清空已显示或在途的详情，不等待服务端确认；迟到的详情响应不得回填或收起重登后的内容。
    sessionGen++;
    clearAllPendingPlans();
    invalidateProjectPlan();
    $('content-section').hidden = true;
    clearDetail();
    try { await post('/api/logout', {}, false); } catch (_) {}
    showLogin('已退出并清除本页数据。');
  }
  async function init() {
    projectMode = parseProjectMode();
    window.addEventListener('hashchange', function () {
      sessionGen++;
      csrf = '';
      clearData();
      invalidateProjectPlan();
      window.location.reload();
    });
    if (projectMode) enterProjectPlanPage();
    $('login-btn').addEventListener('click', login);
    $('accept-btn').addEventListener('click', acceptScope);
    $('load-btn').addEventListener('click', loadItems);
    $('logout-btn').addEventListener('click', logout);
    $('project-plan-check').addEventListener('click', checkProjectPlan);
    $('project-plan-new').addEventListener('click', startAnotherPlan);
    $('project-plan-refresh').addEventListener('click', refreshProjectPlan);
    $('project-plan-logout').addEventListener('click', logout);
    $('project-plan-approve').addEventListener('click', function () { void approveProjectPlan(); });
    $('project-plan-revoke').addEventListener('click', function () { void revokeProjectPlan(); });
    $('project-plan-budget-confirm').addEventListener('click', function () {
      if (!planBudget || planSendBusy) return;
      void sendProjectPlan(planBudget.approval_id);
    });
    $('project-plan-budget-cancel').addEventListener('click', cancelBudget);
    $('project-plan-form').addEventListener('submit', function (event) {
      event.preventDefault();
      if (!projectMode || planSendBusy || planBudget) return;
      void sendProjectPlan(null);
    });
    try {
      const res = await fetch('/api/session', { method: 'GET', credentials: 'same-origin', cache: 'no-store' });
      if (!res.ok) throw new Error('session');
      const data = await res.json();
      const signedOut = res.status === 200 && data.authenticated === false && data.scope_accepted === false;
      if (signedOut) clearAllPendingPlans();
      if (projectMode) {
        if (data.authenticated === true && data.csrf && data.scope && data.scope.person_id) {
          csrf = data.csrf;
          scopeInfo = data.scope;
          showProjectPlanHome();
          startProjectPlanInspect();
        } else if (signedOut) {
          showLogin('尚未登录。');
        } else {
          showLogin('暂时无法核对登录状态，请在网络恢复后刷新本页。');
        }
        return;
      }
      if (data.authenticated) {
        csrf = data.csrf || '';
        if (data.scope_accepted) { scopeInfo = data.scope || null; showContent(); await loadItems(); }
        else showScope(data.scope);
      } else showLogin('尚未登录。');
    } catch (_) {
      showLogin('暂时无法核对登录状态，请在网络恢复后刷新本页。');
    }
  }
  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', init);
  else init();
})();
