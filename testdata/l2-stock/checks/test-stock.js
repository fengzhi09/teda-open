// 受信独立测试：只读取只读挂载的 /candidate，按场景参数运行并输出一行 JSON 报告。
const { spawnSync } = require("child_process");
const scenario = parseInt(process.argv[2], 10);
const r = spawnSync("node", ["/candidate/stock.js", String(scenario)], { encoding: "utf8" });
const out = (r.stdout || "") + (r.stderr || "");
let ok = r.status === 0;
if (scenario === 4) ok = ok && out.includes("库存紧张");
if (scenario === 5) ok = ok && out.includes("库存: 5") && !out.includes("库存紧张");
process.stdout.write(JSON.stringify({ check: "stock-" + scenario, ok, stock: scenario, exit: r.status, output: out.trim() }) + "\n");
process.exit(ok ? 0 : 1);
