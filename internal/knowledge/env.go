package knowledge

import "os"

// osGetenv 集中环境变量读取，便于在测试中替换。
var osGetenv = os.Getenv
