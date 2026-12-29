package presales

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

var partFiles = map[string]string{
	PartEntry:    "customer-service.md",
	PartClarify:  "customer-service/clarify.md",
	PartEvidence: "customer-service/evidence.md",
	PartSelect:   "customer-service/select.md",
	PartCompose:  "customer-service/compose.md",
	PartReview:   "customer-service/review.md",
}

// LocalDocs 按套件目录构造 DocReader 与各分篇预期摘要；每次精读校验路径不越界并重读磁盘。
func LocalDocs(dir string) (DocReader, map[string]string, error) {
	digests := make(map[string]string, len(partFiles))
	for part, rel := range partFiles {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return nil, nil, fmt.Errorf("读取 %s: %w", rel, err)
		}
		digests[part] = sha256Hex(string(b))
	}
	return DocReaderFunc(func(_ context.Context, req DocRequest) (Doc, error) {
		rel := req.Ref.Path
		if rel == "" {
			rel = partFiles[req.Ref.Part]
		}
		cleaned := path.Clean(strings.ReplaceAll(rel, "\\", "/"))
		if rel == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
			return Doc{}, fmt.Errorf("%w: 路径非法 %q", ErrForbidden, rel)
		}
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(cleaned)))
		if err != nil {
			return Doc{}, fmt.Errorf("%w: 读取 %s", ErrUnavailable, cleaned)
		}
		return Doc{Ref: req.Ref, Content: string(b), SHA256: sha256Hex(string(b))}, nil
	}), digests, nil
}

// MemoryDocs 用内存文档构造 DocReader 与预期摘要，供合成演示与测试使用。
func MemoryDocs(content map[string]string) (DocReader, map[string]string) {
	digests := make(map[string]string, len(content))
	for part, text := range content {
		digests[part] = sha256Hex(text)
	}
	return DocReaderFunc(func(_ context.Context, req DocRequest) (Doc, error) {
		text, ok := content[req.Ref.Part]
		if !ok {
			return Doc{}, fmt.Errorf("%w: 分篇 %s", ErrUnavailable, req.Ref.Part)
		}
		return Doc{Ref: req.Ref, Content: text, SHA256: digests[req.Ref.Part], Synthetic: true}, nil
	}), digests
}

// DemoCatalog 是与 draft/suites/cases.json 一致的合成女装目录，恒标 Synthetic=true，
// 仅用于演示与回放，不代表任何真实店铺，非并发安全。
type DemoCatalog struct {
	Source             string
	Revision           string
	AsOf               time.Time
	Team               string
	TeamRule           string
	Guides             []Guide
	Products           []Product
	IncludeOtherStores bool        // 模拟适配层误混入他店商品行
	BeforeQuery        func(n int) // 第 n 次查询（从 1 起）前回调，模拟动态变化
	queries            int
}

func demoProduct(receipt, store, sku, name string, tags []string, priceFen int64, stock int) Product {
	return Product{
		Receipt: receipt, Store: store, SKU: sku, Name: name, Brand: "示例甲", Guide: "G1",
		Tags: tags, OnSale: true, Currency: "CNY", PriceFen: fen(priceFen), Stock: count(stock),
	}
}

// NewDemoCatalog 构造含预算边界（300/300.01 元）、零库存及 B 店低价干扰行的合成目录。
func NewDemoCatalog() *DemoCatalog {
	return &DemoCatalog{
		Source: "fixture-1", Revision: "fixture-1",
		AsOf:     time.Date(2026, 12, 12, 10, 30, 0, 0, time.FixedZone("CST", 8*3600)),
		Team:     "T1",
		TeamRule: "只推荐在售有货款，预算包含上限，不凑数，不承诺到货。",
		Guides:   []Guide{{ID: "G1", Brand: "示例甲", Revision: "1", Text: "藏青色直筒裙可配浅色衬衫。"}},
		Products: []Product{
			demoProduct("A1", "A", "W01", "藏青色纯色直筒裙", []string{"纯色", "通勤"}, 30000, 2),
			demoProduct("A2", "A", "W02", "灰色通勤裙", []string{"通勤"}, 30001, 3),
			demoProduct("A3", "A", "W03", "黑色通勤裙", []string{"通勤"}, 19900, 0),
			demoProduct("B1", "B", "W01", "藏青色纯色直筒裙", []string{"纯色", "通勤"}, 16900, 8),
		},
	}
}

func (c *DemoCatalog) Suite() SuiteRef { return SuiteRef{ID: "teda/customer-service", Revision: "2"} }
func (c *DemoCatalog) Queries() int    { return c.queries }

func (c *DemoCatalog) Request() Request {
	return Request{
		InvocationID: "demo-invocation-1", GoalRevision: "demo-goal-revision-1",
		Operation: OpRecommend, Store: "A", Team: c.Team, Currency: "CNY",
		BudgetFen: fen(30000), Limit: 2, Occasion: "通勤",
		CustomerWords: "通勤，纯色优先，每件不超过 300 元，想看两款",
		Preferences:   []string{"纯色"},
	}
}

func (c *DemoCatalog) Deps() Deps {
	reader, digests := MemoryDocs(demoDocs)
	return Deps{
		Suite: c.Suite(), Docs: reader, DocDigests: digests, Source: c,
		AllowSynthetic: true, Now: func() time.Time { return c.AsOf },
	}
}

func (c *DemoCatalog) Query(_ context.Context, q Query) (Snapshot, error) {
	c.queries++
	if c.BeforeQuery != nil {
		c.BeforeQuery(c.queries)
	}
	rows := make([]Product, 0, len(c.Products))
	for _, p := range c.Products {
		if c.IncludeOtherStores || p.Store == q.Store {
			rows = append(rows, p)
		}
	}
	rule := ""
	if q.Team == c.Team {
		rule = c.TeamRule
	}
	return Snapshot{
		Source: c.Source, Revision: c.Revision, Store: q.Store, Team: q.Team,
		AsOf: c.AsOf, TeamRule: rule, Products: rows, Guides: c.Guides, Synthetic: true,
	}, nil
}

// Demo 返回可直接一行调用的合成依赖与目录；仅用于演示与回放，不是生产事实。
func Demo() (Deps, *DemoCatalog) {
	c := NewDemoCatalog()
	return c.Deps(), c
}

// RunDemo 用合成目录执行一次基准演示（req 为 nil 时用默认请求），方便后续一行接入试用。
func RunDemo(ctx context.Context, req *Request) (Result, error) {
	deps, catalog := Demo()
	r := catalog.Request()
	if req != nil {
		r = *req
	}
	return Run(ctx, r, deps)
}

var demoDocs = map[string]string{
	PartEntry: "# 女装售前推荐总纲（合成演示）\n\n" +
		"- [需求澄清](customer-service/clarify.md)\n- [资料取证](customer-service/evidence.md)\n" +
		"- [筛选与排序](customer-service/select.md)\n- [回复起草](customer-service/compose.md)\n" +
		"- [交付复核](customer-service/review.md)\n- [回放示例](customer-service/example.md)\n",
	PartClarify:  "# 需求澄清（合成演示）\n\n缺预算只追问，不查商品。\n",
	PartEvidence: "# 资料取证（合成演示）\n\n只认本店在售商品与品牌一致的指南；缺证待核实。\n",
	PartSelect:   "# 筛选与排序（合成演示）\n\n预算含上限，零库存排除，最多两款。\n",
	PartCompose:  "# 回复起草（合成演示）\n\n对客文案与内部依据分开。\n",
	PartReview:   "# 交付复核（合成演示）\n\n重新取证，事实变化则撤回。\n",
}

func fen(v int64) *int64 { return &v }
func count(v int) *int   { return &v }
