package backend

import (
	"context"
	"strings"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

type presalesBusinessContext struct {
	cat      *builtins.Catalog
	deps     presales.Deps
	material PresalesMaterialRef
	selected resource.SuiteTarget
	replay   bool
}

func (b presalesBusinessContext) caller() resource.Caller {
	var brandID string
	if len(b.material.Brands) == 1 {
		brandID = b.material.Brands[0]
	}
	return b.cat.CallerForScope(b.material.Store, brandID, b.material.Team)
}

// presalesFormalMaterialScope 判定实时打开的资料是否为真实、已授权且有效的正式单店资料，
// 并返回其完整店铺/团队作用域；演示、合成、未就绪或店铺/团队不完整的资料一律不返回。
func presalesFormalMaterialScope(material PresalesMaterialRef) (presalesScopeRef, bool) {
	store, team := strings.TrimSpace(material.Store), strings.TrimSpace(material.Team)
	if material.Mode != uiprotocol.PresalesModeFormal || !material.Available || material.Synthetic || store == "" || team == "" {
		return presalesScopeRef{}, false
	}
	return presalesScopeRef{Store: store, Team: team}, true
}

func presalesRunForReplay(g goalbook.Goal, receipt goalbook.CommandReceipt) (*goalbook.RunRecord, *uiprotocol.Problem) {
	if receipt.Operation != "start_run" {
		return nil, nil
	}
	run, found := findGoalRun(g, receipt.ResultID)
	if !found || receipt.TargetID != g.ID {
		return nil, errBoardCmdConflict()
	}
	return &run, nil
}

func (s *Service) openPresalesBusinessContext(ctx context.Context, goalID string, prior *goalbook.RunRecord) (presalesBusinessContext, *uiprotocol.Problem) {
	var pinned resource.SuiteTarget
	if prior != nil {
		pinned = prior.SuiteTarget
	}
	state, prob := s.loadPresalesGoalDemandStateReadOnly()
	if prob != nil {
		return presalesBusinessContext{}, prob
	}
	scope := state.Sources[goalID]
	if scope.Store == "" {
		scope = presalesScopeRef{Store: pinned.Scope.StoreID, Team: pinned.Scope.TeamID}
	}
	cat, deps, material, err := s.openAuthorizedPresalesContext(ctx, scope.Store, scope.Team)
	if err != nil {
		return presalesBusinessContext{}, presalesRunProblem(ctx, err)
	}
	// 仅真实、已授权且有效的正式单店资料登记为当前咨询的店铺来源，平台限定店与普通正式店一致；
	// 演示、合成或店铺/团队不完整的资料绝不绑定。
	if _, formal := presalesFormalMaterialScope(material); formal && state.Sources[goalID].Store == "" {
		source := presalesScopeRef{Store: material.Store, Team: material.Team}
		_, prob := s.updatePresalesGoalDemandState(func(st *presalesGoalDemandStateFile) *uiprotocol.Problem {
			if st.Sources == nil {
				st.Sources = make(map[string]presalesScopeRef)
			}
			if existing, ok := st.Sources[goalID]; ok && existing != source {
				return problem(uiprotocol.CodeAccessDenied, "当前咨询已绑定其他店铺资料。", false)
			}
			st.Sources[goalID] = source
			return nil
		})
		if prob != nil {
			_ = cat.Close()
			return presalesBusinessContext{}, prob
		}
	}
	business := presalesBusinessContext{cat: cat, deps: deps, material: material, selected: pinned, replay: prior != nil}
	if (prior != nil && pinned.Pin.InstallationID == "") || material.Mode != uiprotocol.PresalesModeFormal {
		return business, nil
	}
	selected, prob := s.resolveBusinessSuite(ctx, cat, business.caller(), presalesSuiteHandler, pinned)
	if prob != nil {
		_ = cat.Close()
		return presalesBusinessContext{}, prob
	}
	business.selected = selected
	return business, nil
}
