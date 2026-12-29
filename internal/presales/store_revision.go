package presales

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

func (s *runState) sourceMismatch(snap Snapshot) string {
	if rev := strings.TrimSpace(s.req.ExpectedSourceRevision); rev != "" && strings.TrimSpace(snap.Revision) != rev {
		return fmt.Sprintf("资料修订已漂移：预期修订 %s，当前生效修订 %s，须重新取证核实。", rev, snap.Revision)
	}
	if digest := strings.TrimSpace(s.req.ExpectedSourceDigest); digest != "" && strings.TrimSpace(snap.SourceDigest) != digest {
		return "资料源摘要已漂移或缺失，须重新取证核实。"
	}
	return ""
}

// acceptStockRevision allows the first review to replace a sold-out preferred SKU using a newer verified local publication.
func (s *runState) acceptStockRevision(next Snapshot) bool {
	initial := s.initialPublication
	if s.queries != 2 || s.draft == nil || len(s.items) != 1 ||
		!initial.published || !next.published || initial.SourceDigest == "" || next.SourceDigest == "" ||
		initial.SourceDigest == next.SourceDigest || next.Store != initial.Store || next.Team != initial.Team {
		return false
	}
	before, beforeErr := strconv.Atoi(initial.Revision)
	after, afterErr := strconv.Atoi(next.Revision)
	if beforeErr != nil || afterErr != nil || after <= before || len(s.req.Fit.Styles) != 1 || len(s.req.Fit.FallbackColors) == 0 ||
		s.items[0].Color != s.req.Fit.PrimaryColor || !onlyPreferredStockRanOut(initial, next, s.items[0].SKU) {
		return false
	}
	s.req.ExpectedSourceRevision, s.req.ExpectedSourceDigest = next.Revision, next.SourceDigest
	s.publicationRolled = true
	return true
}

func onlyPreferredStockRanOut(initial, next Snapshot, preferredSKU string) bool {
	if initial.TeamRule != next.TeamRule || !reflect.DeepEqual(initial.Guides, next.Guides) ||
		len(initial.Products) != len(next.Products) {
		return false
	}
	products := make(map[string]Product, len(next.Products))
	for _, product := range next.Products {
		products[product.SKU] = product
	}
	soldOut := false
	for _, before := range initial.Products {
		after, exists := products[before.SKU]
		if !exists {
			return false
		}
		if before.SKU == preferredSKU {
			if before.Stock == nil || *before.Stock <= 0 || after.Stock == nil || *after.Stock != 0 {
				return false
			}
			soldOut = true
			before.Stock, after.Stock = nil, nil
		}
		if !sameProductFacts(before, after) {
			return false
		}
	}
	return soldOut
}
