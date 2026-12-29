package boxlite

// ImagePrefix 是受保护隔离镜像引用的固定前缀；执行层与内核共用同一来源，避免字符串分叉。
const ImagePrefix = "boxlite://sha256:"
