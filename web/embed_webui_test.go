//go:build webui

package web

import (
	"io/fs"
	"path"
	"strings"
	"testing"
)

func TestEmbeddedWebUIDistOnlyContainsBuildOutput(t *testing.T) {
	fsys, ok := DistFS()
	if !ok || fsys == nil {
		t.Fatal("-tags webui 构建下 DistFS() 应返回可用的 web/dist")
	}
	indexBytes, err := fs.ReadFile(fsys, "index.html")
	if err != nil || len(indexBytes) == 0 {
		t.Fatalf("无法读取嵌入的 index.html: %v", err)
	}
	html := string(indexBytes)
	if strings.Contains(html, "/src/main.tsx") || strings.Contains(html, "/@vite/client") {
		t.Fatalf("嵌入的 index.html 不得包含开发模式源码入口：%s", html)
	}
	if !strings.Contains(html, "/web/assets/") {
		t.Fatalf("嵌入的 index.html 应引用生产路由 /web/assets/：%s", html)
	}

	assetCount := 0
	err = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(path.Ext(p))
		switch ext {
		case ".ts", ".tsx", ".jsx", ".map", ".go", ".md", ".yaml", ".yml":
			t.Errorf("嵌入构建产物不得包含源码或 sourcemap：%s", p)
		}
		if strings.HasPrefix(p, "assets/") {
			assetCount++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历嵌入目录失败：%v", err)
	}
	if assetCount == 0 {
		t.Fatal("嵌入构建产物缺少 assets/ 文件")
	}
}
