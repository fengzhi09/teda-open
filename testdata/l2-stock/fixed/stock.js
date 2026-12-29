// 合成夹具：库存小于 5 时提示库存紧张，否则原样输出。
function stockMessage(stock) {
  return stock < 5 ? "库存紧张: " + stock : "库存: " + stock;
}
if (require.main === module) {
  const n = parseInt(process.argv[2] || "5", 10);
  process.stdout.write(stockMessage(n) + "\n");
}
module.exports = { stockMessage };
