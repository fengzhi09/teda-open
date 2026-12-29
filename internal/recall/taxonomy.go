package recall

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

type TaxonomyRef struct {
	ID       string `json:"id"`
	Version  string `json:"version"`
	Revision string `json:"revision"`
}

type NodeDef struct {
	Key     string   `json:"key"`
	Parent  string   `json:"parent,omitempty"`
	Label   string   `json:"label,omitempty"`
	Aliases []string `json:"aliases,omitempty"`
}

type DimensionDef struct {
	Key         string      `json:"key"`
	Name        string      `json:"name,omitempty"`
	Perspective Perspective `json:"perspective"`
	W5H         W5H         `json:"w5h"`
	Kind        string      `json:"kind,omitempty"`
	Nodes       []NodeDef   `json:"nodes,omitempty"`
}

// Taxonomy 是校验后的只读维度词表，统一服务于需求、套件、Skill、工具和资料。
type Taxonomy struct {
	ref  TaxonomyRef
	dims map[string]*dimIndex
}

type dimIndex struct {
	def       DimensionDef
	nodes     map[string]NodeDef
	aliases   map[string]string
	ancestors map[string][]string
}

var validW5HSet = map[W5H]bool{W5HWho: true, W5HWhat: true, W5HWhy: true, W5HWhen: true, W5HWhere: true, W5HHow: true, W5HHowMuch: true, W5HHowToMeasure: true}

// NewTaxonomy 校验并编译词表，拒绝环、跨维度父子边、冲突别名与非法视角或切面。
func NewTaxonomy(ref TaxonomyRef, dims []DimensionDef) (*Taxonomy, error) {
	if strings.TrimSpace(ref.ID) == "" || strings.TrimSpace(ref.Version) == "" || strings.TrimSpace(ref.Revision) == "" || len(dims) == 0 {
		return nil, fmt.Errorf("%w: 词表标识、版本、修订与维度不能为空", ErrTaxonomyInvalid)
	}
	t, owners := &Taxonomy{ref: ref, dims: make(map[string]*dimIndex, len(dims))}, map[string][]string{}
	for _, d := range dims {
		dk := strings.TrimSpace(d.Key)
		if d.Kind == "" {
			d.Kind = DimensionTree
		}
		if dk == "" || t.dims[dk] != nil || (d.Perspective != PerspectiveUser && d.Perspective != PerspectiveScene) || !validW5HSet[d.W5H] || (d.Kind != DimensionTree && d.Kind != DimensionScalar) {
			return nil, fmt.Errorf("%w: 维度 %q 定义无效或重复", ErrTaxonomyInvalid, dk)
		}
		idx := &dimIndex{def: DimensionDef{Key: dk, Name: d.Name, Perspective: d.Perspective, W5H: d.W5H, Kind: d.Kind}, nodes: map[string]NodeDef{}, aliases: map[string]string{}, ancestors: map[string][]string{}}
		for _, rn := range d.Nodes {
			k := strings.TrimSpace(rn.Key)
			if k == "" || idx.nodes[k].Key != "" {
				return nil, fmt.Errorf("%w: 维度 %q 节点 %q 为空或重复", ErrTaxonomyInvalid, dk, k)
			}
			n := NodeDef{Key: k, Parent: strings.TrimSpace(rn.Parent), Label: strings.TrimSpace(rn.Label), Aliases: slices.Clone(rn.Aliases)}
			idx.nodes[k], owners[k] = n, append(owners[k], dk)
			for i, raw := range append([]string{k, n.Label}, n.Aliases...) {
				norm := strings.ToLower(strings.TrimSpace(raw))
				if i >= 2 && norm == "" {
					return nil, fmt.Errorf("%w: 维度 %q 节点 %q 含空别名", ErrTaxonomyInvalid, dk, k)
				}
				if norm != "" {
					if prev, ok := idx.aliases[norm]; ok && prev != k {
						return nil, fmt.Errorf("%w: 维度 %q 别名 %q 冲突", ErrTaxonomyInvalid, dk, raw)
					}
					idx.aliases[norm] = k
				}
			}
		}
		t.dims[dk] = idx
	}
	for _, dk := range slices.Sorted(maps.Keys(t.dims)) {
		idx := t.dims[dk]
		for k, n := range idx.nodes {
			if n.Parent == "" {
				continue
			}
			if n.Parent == k {
				return nil, fmt.Errorf("%w: 维度 %q 节点 %q 自环", ErrTaxonomyCycle, dk, k)
			}
			if strings.Contains(n.Parent, ":") || (idx.nodes[n.Parent].Key == "" && len(owners[n.Parent]) > 0) {
				return nil, fmt.Errorf("%w: 维度 %q 节点 %q 父节点 %q 跨维度", ErrTaxonomyCrossDimension, dk, k, n.Parent)
			}
			if idx.nodes[n.Parent].Key == "" {
				return nil, fmt.Errorf("%w: 维度 %q 节点 %q 父节点 %q 不存在", ErrUnknownTagValue, dk, k, n.Parent)
			}
		}
		for k := range idx.nodes {
			seen, chain := map[string]bool{}, []string{}
			for c := k; c != ""; c = idx.nodes[c].Parent {
				if seen[c] {
					return nil, fmt.Errorf("%w: 维度 %q 从 %q 检测到父子环", ErrTaxonomyCycle, dk, k)
				}
				seen[c], chain = true, append(chain, c)
			}
			idx.ancestors[k] = chain
		}
	}
	return t, nil
}

func (t *Taxonomy) Ref() TaxonomyRef {
	if t == nil {
		return TaxonomyRef{}
	}
	return t.ref
}

func (t *Taxonomy) Dimension(dim string) (DimensionDef, bool) {
	if t == nil || t.dims[dim] == nil {
		return DimensionDef{}, false
	}
	return t.dims[dim].def, true
}

func (t *Taxonomy) Resolve(dim, raw string) (string, error) {
	if t == nil || t.dims[dim] == nil {
		return "", fmt.Errorf("%w: %q", ErrUnknownDimension, dim)
	}
	idx, v := t.dims[dim], strings.TrimSpace(raw)
	if v == "" {
		return "", fmt.Errorf("%w: 维度 %q 存在空值", ErrUnknownTagValue, dim)
	}
	if idx.def.Kind == DimensionScalar || idx.nodes[v].Key != "" {
		return v, nil
	}
	if c, ok := idx.aliases[strings.ToLower(v)]; ok {
		return c, nil
	}
	return "", fmt.Errorf("%w: 维度 %q 不存在值 %q", ErrUnknownTagValue, dim, raw)
}

func (t *Taxonomy) Ancestors(dim, nodeKey string) ([]string, error) {
	c, err := t.Resolve(dim, nodeKey)
	if err != nil {
		return nil, err
	}
	if t.dims[dim].def.Kind == DimensionScalar {
		return []string{c}, nil
	}
	return slices.Clone(t.dims[dim].ancestors[c]), nil
}

func (t *Taxonomy) AncestorDepth(dim, child, ancestor string) (int, []string, error) {
	chain, err := t.Ancestors(dim, child)
	if err != nil {
		return -1, nil, err
	}
	target, err := t.Resolve(dim, ancestor)
	if err != nil {
		return -1, nil, err
	}
	if d := slices.Index(chain, target); d >= 0 {
		return d, slices.Clone(chain[:d+1]), nil
	}
	return -1, nil, nil
}
