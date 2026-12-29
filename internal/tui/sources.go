package tui

import (
	"context"
	"errors"

	"teda/internal/uiprotocol"
)

func listSourcePages(ctx context.Context, client caller, args uiprotocol.SourcesListArgs) (uiprotocol.SourcesListOut, error) {
	var result uiprotocol.SourcesListOut
	seen := map[string]bool{}
	for {
		var page uiprotocol.SourcesListOut
		if err := client.Call(ctx, uiprotocol.FuncSourcesList, args, &page); err != nil {
			return result, err
		}
		if result.InstanceID == "" {
			result = page
			result.Items = nil
		}
		result.Items = append(result.Items, page.Items...)
		result.Partial = result.Partial || page.Partial
		if page.PartialReason != "" {
			result.PartialReason = page.PartialReason
		}
		if page.NextCursor == "" {
			result.NextCursor = ""
			return result, nil
		}
		if len(result.Items) >= 4000 {
			result.Items = result.Items[:4000]
			result.Partial = true
			result.PartialReason = "候选展示达到 4000 条，请缩小关键词后检索。"
			return result, nil
		}
		if seen[page.NextCursor] {
			return result, errors.New("后台返回重复分页游标")
		}
		seen[page.NextCursor] = true
		args.Cursor = page.NextCursor
	}
}
