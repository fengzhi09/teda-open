package recall

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"
	"unicode"
)

const (
	bm25K1      = 1.2
	bm25B       = 0.75
	zhStopChars = "的了是在和有给把我将你他她它吗啊呢吧呀么很都就要也但与及或为对从到让被着过个这那一请帮"
)

type BM25Hit struct {
	EntryID      string   `json:"entry_id"`
	Score        float64  `json:"score"`
	MatchedTerms []string `json:"matched_terms,omitempty"`
}

type BM25Searcher func(ctx context.Context, snap Snapshot, queryText string, limit int) ([]BM25Hit, error)

// SearchBM25 使用标准库在已获准快照上执行 Okapi BM25，支持中文双字与中英混合词项。
func SearchBM25(ctx context.Context, snap Snapshot, queryText string, limit int) ([]BM25Hit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	qP, qU := tokenizeText(queryText, true)
	if len(snap.Entries) == 0 || (len(qP) == 0 && len(qU) == 0) {
		return nil, nil
	}

	type docStat struct {
		id   string
		dl   float64
		p, u map[string]int
	}
	docs, pDF, uDF, totalDL := make([]docStat, 0, len(snap.Entries)), map[string]int{}, map[string]int{}, 0.0
	for _, e := range snap.Entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		kw := strings.Join(e.Keywords, " ")
		p, u := tokenizeText(strings.Join([]string{e.Title, e.Title, kw, kw, e.Text}, " "), false)
		pTF, uTF := countTerms(p), countTerms(u)
		dl := float64(max(len(p), 1))
		if len(p) == 0 {
			dl = float64(max(len(u), 1))
		}
		docs, totalDL = append(docs, docStat{id: e.ID, dl: dl, p: pTF, u: uTF}), totalDL+dl
		for t := range pTF {
			pDF[t]++
		}
		for t := range uTF {
			uDF[t]++
		}
	}

	nDocs, avgDL := float64(len(docs)), max(totalDL/float64(len(docs)), 1.0)
	var hits []BM25Hit
	for _, d := range docs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		score, mp, mu := 0.0, []string{}, []string{}
		for _, t := range qP {
			if tf := float64(d.p[t]); tf > 0 {
				score += bm25TermScore(nDocs, float64(pDF[t]), tf, d.dl, avgDL)
				mp = append(mp, t)
			}
		}
		uw := 0.25
		if len(qP) == 0 {
			uw = 1.0
		}
		for _, u := range qU {
			if tf := float64(d.u[u]); tf > 0 {
				score += uw * bm25TermScore(nDocs, float64(uDF[u]), tf, d.dl, avgDL)
				mu = append(mu, u)
			}
		}
		if (len(qP) > 0 && len(mp) == 0 && (len(mu) < 2 || len(mu)*2 < len(qU))) || score <= 0 || math.IsNaN(score) || math.IsInf(score, 0) {
			continue
		}
		terms := mp
		if len(terms) == 0 {
			terms = mu
		}
		slices.Sort(terms)
		hits = append(hits, BM25Hit{EntryID: d.id, Score: score, MatchedTerms: terms})
	}
	slices.SortStableFunc(hits, func(a, b BM25Hit) int {
		return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.EntryID, b.EntryID))
	})
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func bm25TermScore(nDocs, df, tf, dl, avgDL float64) float64 {
	return math.Log(1.0+(nDocs-df+0.5)/(df+0.5)) * (tf * (bm25K1 + 1)) / (tf + bm25K1*(1-bm25B+bm25B*(dl/avgDL)))
}

func countTerms(terms []string) map[string]int {
	m := make(map[string]int, len(terms))
	for _, t := range terms {
		m[t]++
	}
	return m
}

func tokenizeText(text string, dedup bool) ([]string, []string) {
	var primary, unigrams []string
	runes := []rune(strings.ToLower(text))
	for i := 0; i < len(runes); {
		r := runes[i]
		if isASCIIWord(r) {
			j := i
			for j < len(runes) && (isASCIIWord(runes[j]) || (strings.ContainsRune("._-", runes[j]) && j > 0 && j+1 < len(runes) && isASCIIWord(runes[j-1]) && isASCIIWord(runes[j+1]))) {
				j++
			}
			full := string(runes[i:j])
			primary = append(primary, full)
			for _, part := range strings.FieldsFunc(full, func(c rune) bool { return strings.ContainsRune("._-", c) }) {
				if part != "" && part != full {
					primary = append(primary, part)
				}
			}
			i = j
		} else if unicode.Is(unicode.Han, r) {
			j := i
			for j < len(runes) && unicode.Is(unicode.Han, runes[j]) {
				j++
			}
			seg := runes[i:j]
			if len(seg) == 1 && !strings.ContainsRune(zhStopChars, seg[0]) {
				u := string(seg)
				primary, unigrams = append(primary, u), append(unigrams, u)
			} else if len(seg) > 1 {
				for k := range seg {
					if !strings.ContainsRune(zhStopChars, seg[k]) {
						unigrams = append(unigrams, string(seg[k]))
					}
					if k+1 < len(seg) && !(strings.ContainsRune(zhStopChars, seg[k]) && strings.ContainsRune(zhStopChars, seg[k+1])) {
						primary = append(primary, string(seg[k:k+2]))
					}
				}
			}
			i = j
		} else {
			i++
		}
	}
	if !dedup {
		return primary, unigrams
	}
	return dedupStrings(primary), dedupStrings(unigrams)
}

func isASCIIWord(r rune) bool { return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') }

func dedupStrings(in []string) []string {
	seen, out := make(map[string]struct{}, len(in)), make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; !ok {
			seen[s], out = struct{}{}, append(out, s)
		}
	}
	return out
}
