package bspimport

import (
	"context"
	"path/filepath"
)

// MCPSourceID 用宿主登记文件的绝对路径标识来源，不接收网页提供的路径。
func MCPSourceID(path, name string) string {
	return digest("host:" + filepath.Clean(path) + "\x00mcp\x00" + name)
}

// LocalEndpoint 仅在已匹配宿主策略后重读相同来源。地址只供受信调用端内部使用，
// 不进入目录或 Web。当前自动使用的本机服务不能要求环境变量、认证材料或自由参数。
func LocalEndpoint(ctx context.Context, workspace, id, sha, name string) (transport, address string, options []string) {
	s := scanner{ctx: ctx, seen: map[string]bool{}}
	s.inspect = func(i Item, m map[string]any) {
		if i.ID != id || i.SHA256 != sha || i.Name != name {
			return
		}
		var args []string
		for key, v := range m {
			switch key {
			case "command", "url", "type", "transport", "enabled", "disabled", "description", "profession", "role", "profession_id", "suite_id", "suite", "bsp", "metadata":
			case "args":
				values, ok := v.([]any)
				if !ok || len(values) > 4 || i.Transport != "stdio" && len(values) > 0 {
					return
				}
				for _, entry := range values {
					// 来源摘要之外，主机仍需在策略中逐项确认相同的固定开关。
					switch entry {
					case "--stdio", "--transport=stdio", "--read-only", "--readonly", "--offline", "serve", "stdio":
						args = append(args, entry.(string))
					default:
						return
					}
				}
			case "env", "headers":
				if data, ok := v.(map[string]any); !ok || len(data) != 0 {
					return
				}
			default:
				return
			}
		}
		switch i.Transport {
		case "stdio":
			transport, address, options = i.Transport, value(m, "command"), args
		case "http":
			transport, address = i.Transport, value(m, "url")
		}
	}
	s.local(workspace, true)
	if ctx.Err() != nil {
		return "", "", nil
	}
	return transport, address, options
}
