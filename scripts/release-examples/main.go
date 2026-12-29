package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	retailStory = "docs/biz-cases/womenswear-story.md"
	codingStory = "docs/biz-cases/games-story.md"
)

type storyRef struct {
	Path string `json:"path"`
	Case string `json:"case"`
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := generate(ctx)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "发布示例:", err)
		os.Exit(1)
	}
}

func generate(ctx context.Context) error {
	retail, err := runRetail(ctx)
	if err != nil {
		return fmt.Errorf("女装售前: %w", err)
	}
	coding, err := runCoding(ctx)
	if err != nil {
		return fmt.Errorf("太空飞车: %w", err)
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(struct {
		Retail retailExample `json:"retail"`
		Coding codingExample `json:"coding"`
	}{retail, coding})
}

func readStory(path, section string) (string, error) {
	source, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	_, sectionText, found := strings.Cut(string(source), "\n### "+section+" ")
	if !found {
		return "", fmt.Errorf("%s 缺少案例 %s", path, section)
	}
	body, _, _ := strings.Cut(sectionText, "\n### ")
	return body, nil
}
