// 合成夹具：原始版本在任何库存下都原样输出。
function stockMessage(stock) {
  return "库存: " + stock;
}
if (require.main === module) {
  const n = parseInt(process.argv[2] || "5", 10);
  process.stdout.write(stockMessage(n) + "\n");
}
module.exports = { stockMessage };
