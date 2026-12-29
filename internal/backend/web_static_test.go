package backend

import (
	"net/http"
	"testing"
)

func newStaticTestService(t *testing.T, opts HandlerOptions) (*Service, http.Handler, string) {
	t.Helper()
	svc, err := New(Config{
		Workspace: t.TempDir(),
		Token:     webTestNativeToken,
	})
	if err != nil {
		t.Fatalf("backend.New 失败：%v", err)
	}
	t.Cleanup(svc.Close)
	if opts.Address == "" {
		opts.Address = "127.0.0.1:18787"
	}
	return svc, svc.Handler(opts), opts.Address
}

func TestIsHashedAssetFilename(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		// Vite 8 位 base64url 散列（含 - 与 _）
		{"index-B-7qOuTA.js", true},
		{"index-ABCD_12-.css", true},
		{"index-X6wn6Wsn.css", true},
		{"index-CPqCyARL.js", true},
		{"index--1234567.js", true},
		// 多段文件名与更长散列
		{"app-chunk-vendor-B-7qOuTA.js", true},
		{"vendor.react-ABCD_12-.js", true},
		{"index-0123456789abcdef.js", true},
		// 无散列正常文件 / 含点短名 / 特殊字符 / 非法或路径
		{"plain.js", false},
		{"app.min.js", false},
		{"a.b.js", false},
		{".js", false},
		{"index-1234567.js", false},
		{"my-app-script.js", false},
		{"foo---------.js", false},
		{"-B-7qOuTA.js", false},
		{"index-B-7qOuTA", false},
		{"index-B-7qOuTA.js?v=1", false},
		{"index-B-7qOuTA .js", false},
		{"assets/index-B-7qOuTA.js", false},
		{"../index-B-7qOuTA.js", false},
	}
	for _, tc := range cases {
		if got := isHashedAssetFilename(tc.name); got != tc.want {
			t.Errorf("isHashedAssetFilename(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
