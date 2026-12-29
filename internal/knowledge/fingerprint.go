package knowledge

import (
	"encoding/json"
	"sort"
)

// canonicalSearch 是影响匹配集合的规范化查询，map 键与集合字段一律排序，等价请求得到同一摘要。
type canonicalSearch struct {
	Query      string      `json:"q"`
	Dimensions []dimPair   `json:"d"`
	Scope      []scopePair `json:"s"`
	ExcludeIDs []string    `json:"x"`
	AsOf       string      `json:"a"`
	Limit      int         `json:"l"`
}

type dimPair struct {
	Key    string   `json:"k"`
	Values []string `json:"v"`
}

type scopePair struct {
	Key   string `json:"k"`
	Value string `json:"v"`
}

// searchFingerprint 返回完整规范化查询的摘要。签名载荷只保存摘要，合法长查询不会撑破 View.query_view 的长度上限。
// max_output_bytes 只影响返回预算而不改变匹配集合，明确允许续页时变更；limit 属于分页契约，必须绑定。
func searchFingerprint(in SearchInput, limit int) string {
	dims := make([]dimPair, 0, len(in.RequiredDimensions))
	for key, values := range in.RequiredDimensions {
		sorted := append([]string{}, values...)
		sort.Strings(sorted)
		dims = append(dims, dimPair{Key: key, Values: sorted})
	}
	sort.Slice(dims, func(i, j int) bool { return dims[i].Key < dims[j].Key })
	scopes := make([]scopePair, 0, len(in.ObjectScope))
	for key, value := range in.ObjectScope {
		scopes = append(scopes, scopePair{Key: key, Value: value})
	}
	sort.Slice(scopes, func(i, j int) bool { return scopes[i].Key < scopes[j].Key })
	excludes := append([]string{}, in.ExcludeIDs...)
	sort.Strings(excludes)
	asOf := ""
	if in.AsOf != nil {
		asOf = *in.AsOf
	}
	canonical, err := json.Marshal(canonicalSearch{
		Query: in.Query, Dimensions: dims, Scope: scopes,
		ExcludeIDs: excludes, AsOf: asOf, Limit: limit,
	})
	if err != nil {
		return Digest([]byte(in.Query))
	}
	return Digest(canonical)
}
