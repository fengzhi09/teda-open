package uiclient

import (
	"context"

	"teda/internal/uiprotocol"
)

// KnowledgeSearch 通过后台只读代理执行受控知识检索；任务、用途与凭据均由后台启动配置固定。
func (c *Client) KnowledgeSearch(ctx context.Context, query string) (uiprotocol.KnowledgeSearchOut, error) {
	var out uiprotocol.KnowledgeSearchOut
	if err := c.Call(ctx, uiprotocol.FuncKnowledgeSearch, uiprotocol.KnowledgeSearchArgs{Query: query}, &out); err != nil {
		return uiprotocol.KnowledgeSearchOut{}, err
	}
	return out, nil
}

// KnowledgeFetch 通过后台只读代理按检索命中与固定视图精读完整证据正文，由后台与知识服务重新核验。
func (c *Client) KnowledgeFetch(ctx context.Context, hit uiprotocol.KnowledgeHit, view uiprotocol.KnowledgeView) (uiprotocol.KnowledgeFetchOut, error) {
	var out uiprotocol.KnowledgeFetchOut
	if err := c.Call(ctx, uiprotocol.FuncKnowledgeFetch, uiprotocol.KnowledgeFetchArgs{Hit: hit, View: view}, &out); err != nil {
		return uiprotocol.KnowledgeFetchOut{}, err
	}
	return out, nil
}
