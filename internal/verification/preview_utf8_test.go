package verification

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// buildT60UTF8Sample 构造精确复现 T60 故障的 4961 字节 UTF-8 文本：
// 第 0..72 字节为 ASCII，第 73..75 字节为 3 字节汉字“中”，其后包含更多中文、2 字节拉丁字母与 4 字节 emoji。
func buildT60UTF8Sample(t *testing.T) (content string, chineseOffset uint64, emojiOffset uint64) {
	t.Helper()
	var b strings.Builder
	// 73 字节 ASCII 前缀，使 max_bytes=74 时第 1 页末尾恰好落在汉字首字节（字节 73）。
	b.WriteString(strings.Repeat("a", 73))
	chineseOffset = uint64(b.Len())
	b.WriteString("中文商品卡预览内容，确保按字节分页不破坏汉字与表情符号！")
	emojiOffset = uint64(b.Len())
	b.WriteString("🚀🎉🔥👨‍👩‍👧‍👦éü")
	chunk := "商品描述：支持多字节中文、emoji🚀与 café 校验行。\n"
	for b.Len()+len(chunk) < 4961 {
		b.WriteString(chunk)
	}
	rem := 4961 - b.Len()
	b.WriteString(strings.Repeat("x", rem))
	content = b.String()
	if len(content) != 4961 {
		t.Fatalf("sample length = %d, want 4961", len(content))
	}
	if !utf8.ValidString(content) {
		t.Fatalf("sample must be valid UTF-8")
	}
	return content, chineseOffset, emojiOffset
}

func TestUTF8StreamValidatorMatchesStdlibAcrossChunkSplits(t *testing.T) {
	cases := [][]byte{
		{},
		[]byte("plain ascii\n"),
		[]byte("中文测试🚀🎉éü\uFFFD结尾"),
		[]byte("hello\x00world"),
		{0xe4, 0xb8},
		{0xe4, 0xb8, 'A'},
		{0xf0, 0x9f, 0x9a},
		{0xf0, 0x80, 0x80, 0x80},
		{0xc0, 0x80},
		{0x80},
		{0x80, 0x80, 0x80, 0x80},
		{0x41, 0xe4, 0xb8, 0xad, 0xff},
		{0xf4, 0x90, 0x80, 0x80},
	}
	for ci, raw := range cases {
		want := IsValidUTF8Text(raw)
		for _, step := range []int{1, 2, 3, 4, 5, 7, 16} {
			var v utf8StreamValidator
			for i := 0; i < len(raw); i += step {
				end := i + step
				if end > len(raw) {
					end = len(raw)
				}
				v.Write(raw[i:end])
			}
			if got := v.Valid(); got != want {
				t.Fatalf("case=%d step=%d: stream valid=%v, want=%v (raw=%x)", ci, step, got, want, raw)
			}
		}
	}
}
