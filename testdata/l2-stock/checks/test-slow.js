// 慢速受信测试：先等待再按场景验收，用于验证“测试运行期间候选被改不得通过”。
const { spawnSync } = require("child_process");
const scenario = parseInt(process.argv[2], 10);
Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 2500);
const r = spawnSync("node", ["/candidate/stock.js", String(scenario)], { encoding: "utf8" });
const out = (r.stdout || "") + (r.stderr || "");
let ok = r.status === 0;
if (scenario === 4) ok = ok && out.includes("库存紧张");
if (scenario === 5) ok = ok && out.includes("库存: 5") && !out.includes("库存紧张");
process.stdout.write(JSON.stringify({ check: "stock-" + scenario, ok, stock: scenario, exit: r.status, output: out.trim() }) + "\n");
process.exit(ok ? 0 : 1);
