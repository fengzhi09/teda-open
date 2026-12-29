package suites

import "embed"

// FS 内嵌预置套件的只读原始材料，供 internal/builtins 按清单导入资源库。
//
//go:embed catalog.json coding.md coding.execute.json coding.verify.json customer-service.md customer-service/clarify.md customer-service/evidence.md customer-service/select.md customer-service/compose.md customer-service/review.md
var FS embed.FS
