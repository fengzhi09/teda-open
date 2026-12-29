package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"teda/internal/filelock"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/suiterun"
	"teda/internal/uiprotocol"
)

const (
	presalesDemandStateSchemaVersion = 1
	presalesDemandStateFileName      = "presales-goal-demands.json"
	presalesDemandStateLockName      = "presales-goal-demands.lock"
	presalesDemandStateMaxBytes      = 2 << 20
	presalesManifestArtifactKind     = "presales_manifest"
)

var (
	presalesDemandFileLocks = newKeyedLockTable()
	presalesGoalExecLocks   = newKeyedLockTable()
	presalesVerifyLocks     = newKeyedLockTable()
)

type parsedPresalesDemand struct {
	interpretObjective *bool
	provided           bool
	demand             presales.CustomerDemand
	askPreferences     bool
	askConstraints     bool
	expectedRev        string
	expectedDigest     string
}

type presalesGoalDemandRecord struct {
	CarryForward       *presalesLanguageCarry   `json:"carry_forward,omitempty"`
	Language           *presalesLanguageReceipt `json:"language,omitempty"`
	InterpretObjective *bool                    `json:"interpret_objective,omitempty"`
	GoalID             string                   `json:"goal_id"`
	SpecRevision       uint64                   `json:"spec_revision"`
	Demand             presales.CustomerDemand  `json:"demand"`
	AskPreferences     bool                     `json:"ask_preferences,omitempty"`
	AskConstraints     bool                     `json:"ask_constraints,omitempty"`
	ExpectedRev        string                   `json:"expected_revision,omitempty"`
	ExpectedDigest     string                   `json:"expected_digest,omitempty"`
	UpdatedAt          time.Time                `json:"updated_at"`
}

type presalesReopenReceipt struct {
	CommandID   string    `json:"command_id"`
	GoalID      string    `json:"goal_id"`
	RequestHash string    `json:"request_hash"`
	Revision    uint64    `json:"revision"`
	Summary     string    `json:"summary"`
	RecordedAt  time.Time `json:"recorded_at"`
}

type presalesGoalDemandStateFile struct {
	Sources        map[string]presalesScopeRef         `json:"sources,omitempty"`
	SchemaVersion  int                                 `json:"schema_version"`
	Goals          map[string]presalesGoalDemandRecord `json:"goals,omitempty"`
	ReopenReceipts map[string]presalesReopenReceipt    `json:"reopen_receipts,omitempty"`
}

type presalesDeliveryManifestView struct {
	Store          string                         `json:"store"`
	Team           string                         `json:"team"`
	Source         string                         `json:"source"`
	SourceRevision string                         `json:"source_revision,omitempty"`
	SourceDigest   string                         `json:"source_digest,omitempty"`
	Synthetic      bool                           `json:"synthetic,omitempty"`
	Items          []uiprotocol.PresalesQuoteItem `json:"items"`
}

func defaultPresalesGoalDemandState() presalesGoalDemandStateFile {
	return presalesGoalDemandStateFile{
		SchemaVersion:  presalesDemandStateSchemaVersion,
		Goals:          map[string]presalesGoalDemandRecord{},
		ReopenReceipts: map[string]presalesReopenReceipt{},
	}
}

func (s *Service) presalesGoalDemandStateDir() string {
	return filepath.Join(s.boardStateBaseDir(), s.boardWorkspaceID())
}

// loadPresalesGoalDemandStateReadOnly 严格只读读取目标结构化顾客条件与重开回执，文件不存在时不产生任何磁盘副作用。
func (s *Service) loadPresalesGoalDemandStateReadOnly() (presalesGoalDemandStateFile, *uiprotocol.Problem) {
	if s == nil {
		return defaultPresalesGoalDemandState(), nil
	}
	dir := s.presalesGoalDemandStateDir()
	unlock := presalesDemandFileLocks.lock(dir)
	defer unlock()

	statePath := filepath.Join(dir, presalesDemandStateFileName)
	fi, err := os.Lstat(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return defaultPresalesGoalDemandState(), nil
	}
	if err != nil {
		return presalesGoalDemandStateFile{}, problem(uiprotocol.CodeInternal, "读取客服顾客条件状态失败。", false)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > presalesDemandStateMaxBytes {
		return presalesGoalDemandStateFile{}, problem(uiprotocol.CodeInternal, "客服顾客条件状态文件异常或已损坏。", false)
	}
	lockPath := filepath.Join(dir, presalesDemandStateLockName)
	if fiLock, lockErr := os.Lstat(lockPath); lockErr == nil {
		if fiLock.Mode()&os.ModeSymlink != 0 {
			return presalesGoalDemandStateFile{}, problem(uiprotocol.CodeInternal, "客服顾客条件锁文件异常。", false)
		}
		if lf, openErr := os.OpenFile(lockPath, os.O_RDONLY, 0o600); openErr == nil {
			defer func() { _ = lf.Close() }()
			if err := filelock.LockShared(lf); err == nil {
				defer func() { _ = filelock.Unlock(lf) }()
			}
		}
	}
	st, err := readPresalesGoalDemandStateFile(statePath)
	if err != nil {
		return presalesGoalDemandStateFile{}, problem(uiprotocol.CodeInternal, "客服顾客条件状态文件已损坏或版本不兼容。", false)
	}
	return st, nil
}

func readPresalesGoalDemandStateFile(statePath string) (presalesGoalDemandStateFile, error) {
	fi, err := os.Lstat(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return defaultPresalesGoalDemandState(), nil
	}
	if err != nil {
		return presalesGoalDemandStateFile{}, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > presalesDemandStateMaxBytes {
		return presalesGoalDemandStateFile{}, errors.New("invalid presales goal demand state file")
	}
	f, err := os.Open(statePath)
	if err != nil {
		return presalesGoalDemandStateFile{}, err
	}
	defer func() { _ = f.Close() }()
	var out presalesGoalDemandStateFile
	dec := json.NewDecoder(io.LimitReader(f, presalesDemandStateMaxBytes+1))
	if err := dec.Decode(&out); err != nil || dec.More() || out.SchemaVersion != presalesDemandStateSchemaVersion {
		return presalesGoalDemandStateFile{}, errors.New("corrupt presales goal demand state")
	}
	if out.Goals == nil {
		out.Goals = map[string]presalesGoalDemandRecord{}
	}
	if out.ReopenReceipts == nil {
		out.ReopenReceipts = map[string]presalesReopenReceipt{}
	}
	return out, nil
}

func (s *Service) updatePresalesGoalDemandState(fn func(*presalesGoalDemandStateFile) *uiprotocol.Problem) (presalesGoalDemandStateFile, *uiprotocol.Problem) {
	dir := s.presalesGoalDemandStateDir()
	unlock := presalesDemandFileLocks.lock(dir)
	defer unlock()

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return presalesGoalDemandStateFile{}, problem(uiprotocol.CodeInternal, "初始化客服顾客条件目录失败。", false)
	}
	_ = os.Chmod(dir, 0o700)

	lockPath := filepath.Join(dir, presalesDemandStateLockName)
	if fi, err := os.Lstat(lockPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return presalesGoalDemandStateFile{}, problem(uiprotocol.CodeInternal, "客服顾客条件锁文件异常。", false)
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return presalesGoalDemandStateFile{}, problem(uiprotocol.CodeInternal, "打开客服顾客条件锁失败。", false)
	}
	defer func() { _ = lf.Close() }()
	if err := filelock.LockExclusive(lf); err != nil {
		return presalesGoalDemandStateFile{}, problem(uiprotocol.CodeInternal, "锁定客服顾客条件状态失败。", false)
	}
	defer func() { _ = filelock.Unlock(lf) }()

	statePath := filepath.Join(dir, presalesDemandStateFileName)
	st, err := readPresalesGoalDemandStateFile(statePath)
	if err != nil {
		return presalesGoalDemandStateFile{}, problem(uiprotocol.CodeInternal, "客服顾客条件状态文件已损坏或版本不兼容。", false)
	}
	if prob := fn(&st); prob != nil {
		return presalesGoalDemandStateFile{}, prob
	}
	st.SchemaVersion = presalesDemandStateSchemaVersion
	if st.Goals == nil {
		st.Goals = map[string]presalesGoalDemandRecord{}
	}
	if st.ReopenReceipts == nil {
		st.ReopenReceipts = map[string]presalesReopenReceipt{}
	}
	if err := writePresalesGoalDemandStateFile(dir, statePath, st); err != nil {
		return presalesGoalDemandStateFile{}, problem(uiprotocol.CodeInternal, "写入客服顾客条件状态失败。", false)
	}
	return st, nil
}

func writePresalesGoalDemandStateFile(dir, statePath string, data presalesGoalDemandStateFile) error {
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	if len(raw) > presalesDemandStateMaxBytes {
		return errors.New("presales goal demand state exceeds size limit")
	}
	if fi, err := os.Lstat(statePath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return errors.New("presales goal demand state path is symlink")
	}
	tmp, err := os.CreateTemp(dir, "presales-goal-demands-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	closed, cleanup := false, true
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	closed = true
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, statePath); err != nil {
		return err
	}
	cleanup = false
	return filelock.SyncDir(dir)
}

func (s *Service) loadSavedPresalesGoalDemand(g goalbook.Goal) (*presalesGoalDemandRecord, bool) {
	st, prob := s.loadPresalesGoalDemandStateReadOnly()
	if prob != nil {
		return nil, false
	}
	rec, ok := st.Goals[g.ID]
	if !ok || rec.SpecRevision != g.SpecRevision {
		return nil, false
	}
	cp := rec
	cp.Demand = rec.Demand.Clone()
	return &cp, true
}

func (s *Service) savePresalesGoalDemand(goalID string, specRev uint64, parsed parsedPresalesDemand) *uiprotocol.Problem {
	if !parsed.provided || strings.TrimSpace(goalID) == "" {
		return nil
	}
	_, prob := s.updatePresalesGoalDemandState(func(st *presalesGoalDemandStateFile) *uiprotocol.Problem {
		var language *presalesLanguageReceipt
		var carry *presalesLanguageCarry
		if current := st.Goals[goalID]; parsed.interpretsObjective() && current.SpecRevision == specRev {
			language, carry = current.Language, current.CarryForward
		}
		st.Goals[goalID] = presalesGoalDemandRecord{
			Language:           language,
			CarryForward:       carry,
			InterpretObjective: parsed.interpretObjective,
			GoalID:             goalID,
			SpecRevision:       specRev,
			Demand:             parsed.demand.Clone(),
			AskPreferences:     parsed.askPreferences,
			AskConstraints:     parsed.askConstraints,
			ExpectedRev:        parsed.expectedRev,
			ExpectedDigest:     parsed.expectedDigest,
			UpdatedAt:          s.presalesNow().UTC(),
		}
		return nil
	})
	return prob
}

func (s *Service) resolveGoalPresalesDemand(g goalbook.Goal, incoming parsedPresalesDemand) parsedPresalesDemand {
	saved, hasSaved := s.loadSavedPresalesGoalDemand(g)
	if !incoming.provided && !hasSaved {
		return parsedPresalesDemand{}
	}
	if incoming.provided && !hasSaved {
		return incoming
	}
	if !incoming.provided && hasSaved {
		return parsedPresalesDemand{
			provided:           true,
			demand:             saved.Demand.Clone(),
			interpretObjective: saved.InterpretObjective,
			askPreferences:     saved.AskPreferences,
			askConstraints:     saved.AskConstraints,
			expectedRev:        saved.ExpectedRev,
			expectedDigest:     saved.ExpectedDigest,
		}
	}
	// 同一 SpecRevision 下本次显式输入覆盖先前持久化的显式条件，未传字段沿用先前确认条件。
	merged := presales.MergeCustomerDemand(&incoming.demand, nil, &saved.Demand)
	if incoming.demand.Fit == nil {
		merged.Fit = saved.Demand.Clone().Fit
	}
	merged.Source = presales.DemandSourceExplicit
	out := parsedPresalesDemand{
		provided:           true,
		demand:             merged,
		interpretObjective: incoming.interpretObjective,
		askPreferences:     incoming.askPreferences || saved.AskPreferences,
		askConstraints:     incoming.askConstraints || saved.AskConstraints,
		expectedRev:        incoming.expectedRev,
		expectedDigest:     incoming.expectedDigest,
	}
	if out.interpretObjective == nil {
		out.interpretObjective = saved.InterpretObjective
	}
	if out.expectedRev == "" && (incoming.expectedDigest == "" || incoming.expectedDigest == saved.ExpectedDigest) {
		out.expectedRev = saved.ExpectedRev
	}
	if out.expectedDigest == "" && (incoming.expectedRev == "" || incoming.expectedRev == saved.ExpectedRev) {
		out.expectedDigest = saved.ExpectedDigest
	}
	return out
}

// parsePresalesDemandArgs 严格校验前端传入的结构化顾客条件与资料预期修订，拒绝非法预算、币种、超界与禁语。
func parsePresalesDemandArgs(raw *uiprotocol.PresalesDemandArgs) (parsedPresalesDemand, *uiprotocol.Problem) {
	if raw == nil {
		return parsedPresalesDemand{}, nil
	}
	d := presales.CustomerDemand{
		Fit:            presalesFitFromInput(raw.Fit),
		Operation:      strings.TrimSpace(raw.Operation),
		RequestedStore: strings.TrimSpace(raw.RequestedStore),
		Currency:       strings.TrimSpace(raw.Currency),
		Limit:          raw.Limit,
		Occasion:       strings.TrimSpace(raw.Occasion),
		Preferences:    slices.Clone(raw.Preferences),
		Constraints:    slices.Clone(raw.Constraints),
		Explanation:    strings.TrimSpace(raw.Explanation),
		Source:         presales.DemandSourceExplicit,
	}
	if raw.BudgetFen != nil {
		if *raw.BudgetFen <= 0 || *raw.BudgetFen > presales.MaxCustomerBudgetFen {
			return parsedPresalesDemand{}, problem(uiprotocol.CodeInvalidArgument, suiterun.ErrInvalidBudget.Error(), false)
		}
		v := *raw.BudgetFen
		d.BudgetFen = &v
	}
	if bt := strings.TrimSpace(raw.BudgetText); bt != "" {
		fen, cur, err := suiterun.ParseBudgetFenWithCurrency(bt)
		if err != nil {
			return parsedPresalesDemand{}, problem(uiprotocol.CodeInvalidArgument, err.Error(), false)
		}
		if d.BudgetFen != nil && *d.BudgetFen != fen {
			return parsedPresalesDemand{}, problem(uiprotocol.CodeInvalidArgument, "budget_fen 与 budget_text 金额不一致。", false)
		}
		if cur != "" && d.Currency != "" && d.Currency != cur {
			return parsedPresalesDemand{}, problem(uiprotocol.CodeInvalidArgument, "budget_text 币种与 currency 不一致。", false)
		}
		d.BudgetFen = &fen
		if d.Currency == "" && cur != "" {
			d.Currency = cur
		}
	}
	valid, err := presales.ValidateCustomerDemand(d)
	if err != nil {
		return parsedPresalesDemand{}, problem(uiprotocol.CodeInvalidArgument, "顾客条件或需求解释未通过类型与约束校验，请检查预算、币种、款数、场合与条件。", false)
	}
	expRev := strings.TrimSpace(raw.ExpectedSourceRevision)
	expDig := strings.TrimSpace(raw.ExpectedSourceDigest)
	for _, token := range []struct {
		label string
		val   string
	}{
		{"expected_source_revision", expRev},
		{"expected_source_digest", expDig},
	} {
		if len(token.val) > 128 || strings.IndexFunc(token.val, unicode.IsControl) >= 0 {
			return parsedPresalesDemand{}, problem(uiprotocol.CodeInvalidArgument, token.label+" 格式不合法。", false)
		}
	}
	return parsedPresalesDemand{
		provided:           true,
		demand:             valid,
		interpretObjective: raw.InterpretObjective,
		askPreferences:     raw.AskPreferences,
		askConstraints:     raw.AskConstraints,
		expectedRev:        expRev,
		expectedDigest:     expDig,
	}, nil
}

// presalesFitFromInput 只搬移 uiprotocol 已公开的表单字段，深拷贝切片；
// 只读库存与尺码比较语义只能由已核验的正式模型分支设置，外部表单不能注入。
func presalesFitFromInput(in *uiprotocol.PresalesFitDemand) *presales.FitDemand {
	if in == nil {
		return nil
	}
	return &presales.FitDemand{
		Styles:            slices.Clone(in.Styles),
		ChestCM:           in.ChestCM,
		WaistCM:           in.WaistCM,
		PrimaryColor:      in.PrimaryColor,
		FallbackColors:    slices.Clone(in.FallbackColors),
		Quantity:          in.Quantity,
		EachStyleQuantity: in.EachStyleQuantity,
		AskedSize:         in.AskedSize,
	}
}

// presalesFitToOutput 保持既有回执形状，不暴露内部只读语义字段。
func presalesFitToOutput(in *presales.FitDemand) *uiprotocol.PresalesFitDemand {
	if in == nil {
		return nil
	}
	return &uiprotocol.PresalesFitDemand{
		Styles:            slices.Clone(in.Styles),
		ChestCM:           in.ChestCM,
		WaistCM:           in.WaistCM,
		PrimaryColor:      in.PrimaryColor,
		FallbackColors:    slices.Clone(in.FallbackColors),
		Quantity:          in.Quantity,
		EachStyleQuantity: in.EachStyleQuantity,
		AskedSize:         in.AskedSize,
	}
}

// validatePresalesDemandPolicy 在创建持久 Topic/Goal 前拦截受禁操作（发送/下单/售后）与显式跨店请求。
func validatePresalesDemandPolicy(parsed parsedPresalesDemand, authorizedStore string) *uiprotocol.Problem {
	if !parsed.provided {
		return nil
	}
	switch parsed.demand.Operation {
	case "", presales.OpRecommend:
	case presales.OpSend:
		return problem(uiprotocol.CodeAccessDenied, "售前客服套件没有发送能力，已拒绝发送操作；未查询商品、未发送。", false)
	case presales.OpOrder:
		return problem(uiprotocol.CodeAccessDenied, "售前客服套件不代办下单、收款或锁库存，已拒绝；未查询商品、未写入。", false)
	case presales.OpAfterSales:
		return problem(uiprotocol.CodeAccessDenied, "售前客服套件不代办售后、退换或退款，已拒绝；未查询商品、未写入。", false)
	default:
		return problem(uiprotocol.CodeAccessDenied, "售前客服套件不支持该操作，已拒绝。", false)
	}
	if reqStore := strings.TrimSpace(parsed.demand.RequestedStore); reqStore != "" {
		authStore := strings.TrimSpace(authorizedStore)
		if authStore == "" {
			authStore = presalesAuthorizedStore
		}
		if !strings.EqualFold(reqStore, authStore) {
			return problem(uiprotocol.CodeAccessDenied, fmt.Sprintf("当前仅获授权访问店铺 %s，已拒绝跨店请求店铺 %s；未查询商品。", authStore, reqStore), false)
		}
	}
	return nil
}

func missingNecessaryDemandFields(d presales.CustomerDemand, defaultCurrency string) []string {
	var missing []string
	if d.BudgetFen == nil {
		missing = append(missing, "budget")
	}
	cur := strings.TrimSpace(d.Currency)
	if cur == "" {
		cur = strings.TrimSpace(defaultCurrency)
	}
	if cur == "" {
		missing = append(missing, "currency")
	}
	if d.Limit <= 0 {
		missing = append(missing, "limit")
	}
	if d.Fit == nil && strings.TrimSpace(d.Occasion) == "" {
		missing = append(missing, "occasion")
	}
	return append(missing, d.Fit.Missing()...)
}

func projectPresalesDemandOut(d *presales.CustomerDemand, defaultCurrency string) *uiprotocol.PresalesDemandOut {
	if d == nil {
		return nil
	}
	cur := strings.TrimSpace(d.Currency)
	if cur == "" {
		cur = strings.TrimSpace(defaultCurrency)
	}
	out := &uiprotocol.PresalesDemandOut{
		Fit:            presalesFitToOutput(d.Clone().Fit),
		Operation:      d.Operation,
		RequestedStore: d.RequestedStore,
		Currency:       cur,
		BudgetFen:      clonePtr(d.BudgetFen),
		Limit:          d.Limit,
		Occasion:       d.Occasion,
		Preferences:    slices.Clone(d.Preferences),
		Constraints:    slices.Clone(d.Constraints),
		Explanation:    d.Explanation,
		Source:         string(d.Source),
		Missing:        missingNecessaryDemandFields(*d, cur),
	}
	return out
}

func projectPresalesConflicts(conflicts []presales.Conflict) []uiprotocol.PresalesConflictOut {
	if len(conflicts) == 0 {
		return nil
	}
	out := make([]uiprotocol.PresalesConflictOut, len(conflicts))
	for i, c := range conflicts {
		out[i] = uiprotocol.PresalesConflictOut{
			Kind:    c.Kind,
			SKU:     c.SKU,
			Receipt: c.Receipt,
			Detail:  c.Detail,
		}
	}
	return out
}

func projectPresalesDeliveryCheckOut(res suiterun.PresalesDeliveryCheckResult) *uiprotocol.PresalesDeliveryCheckOut {
	return &uiprotocol.PresalesDeliveryCheckOut{
		GoalID:          res.GoalID,
		DeliveryID:      res.DeliveryID,
		DeliveryVersion: res.DeliveryVersion,
		Valid:           res.Valid,
		Withdrawn:       res.Withdrawn,
		Reason:          string(res.Reason),
		Summary:         res.Summary,
		CurrentRevision: res.CurrentRevision,
		PriorRevision:   res.PriorRevision,
		Conflicts:       projectPresalesConflicts(res.Conflicts),
		Revision:        res.Revision,
	}
}

func parsePresalesDeliveryManifest(d goalbook.Delivery) (presalesDeliveryManifestView, bool) {
	for _, a := range d.Artifacts {
		if a.Kind != presalesManifestArtifactKind || strings.TrimSpace(a.Summary) == "" {
			continue
		}
		var m presalesDeliveryManifestView
		if err := json.Unmarshal([]byte(a.Summary), &m); err == nil {
			return m, true
		}
	}
	return presalesDeliveryManifestView{}, false
}

// latestPresalesDelivery 按版本号最高、同版本取最晚记录定位目标的最近客服交付；
// 与交互交付核验层 latestDeliveryForMode 共用同一规则，绝不跳过 withdrawn/superseded 或无来源记录。
func latestPresalesDelivery(g goalbook.Goal) (*goalbook.Delivery, bool) {
	return latestDeliveryForMode(g, uiprotocol.InteractionDeliveryModePresalesPractice)
}

func latestBoardPresalesDeliveryIdx(deliveries []uiprotocol.BoardDelivery) int {
	bestIdx := -1
	for i := len(deliveries) - 1; i >= 0; i-- {
		d := deliveries[i]
		if d.Kind != "presales_draft" {
			continue
		}
		if bestIdx < 0 || d.Version > deliveries[bestIdx].Version {
			bestIdx = i
		}
	}
	return bestIdx
}

func formatInactiveBoardPresalesDeliverySummary(dlv goalbook.Delivery) string {
	if dlv.Status == goalbook.DeliveryWithdrawn {
		if reason := goalbook.DeliveryWithdrawnReason(dlv); reason != "" {
			return fmt.Sprintf("草稿 %s v%d 已撤回（不自动回退更早版本），不可沿用：%s", dlv.ID, dlv.Version, reason)
		}
		return fmt.Sprintf("草稿 %s v%d 已撤回（不自动回退更早版本），不可沿用。", dlv.ID, dlv.Version)
	}
	return fmt.Sprintf("草稿 %s v%d 当前状态为 %s，不可沿用。", dlv.ID, dlv.Version, dlv.Status)
}

func buildInactivePresalesDeliveryCheckOut(g goalbook.Goal, dlv goalbook.Delivery) *uiprotocol.PresalesDeliveryCheckOut {
	return &uiprotocol.PresalesDeliveryCheckOut{
		GoalID:          g.ID,
		DeliveryID:      dlv.ID,
		DeliveryVersion: dlv.Version,
		Valid:           false,
		Withdrawn:       dlv.Status == goalbook.DeliveryWithdrawn,
		PriorRevision:   dlv.SourceRevision,
		Summary:         formatInactiveBoardPresalesDeliverySummary(dlv),
		Revision:        g.Revision,
	}
}

func redactBoardPresalesDelivery(d *uiprotocol.BoardDelivery) {
	if d == nil {
		return
	}
	d.Draft = ""
	d.Evidence = nil
	d.QuoteItems, d.InteractiveResource = nil, nil
	d.EvidenceCount = 0
	d.PendingChecks = nil
}

// applyBoardPresalesDeliveryProjection 将实时复核结果挂载到看板目标，并立即在返回投影中隐藏
// 无权限、已撤回、已替代、复核失效或已过时的客服草稿正文与逐款依据（绝不改写 goalbook 持久化历史）。
func applyBoardPresalesDeliveryProjection(goals []uiprotocol.BoardGoal, checks map[string]*uiprotocol.PresalesDeliveryCheckOut) {
	for i := range goals {
		g := &goals[i]
		if checks != nil {
			if chk, ok := checks[g.ID]; ok && chk != nil {
				cp := *chk
				cp.Conflicts = slices.Clone(chk.Conflicts)
				g.PresalesCheck = &cp
			}
		}
		latestIdx := latestBoardPresalesDeliveryIdx(g.Deliveries)
		if latestIdx < 0 {
			continue
		}
		checkInvalid := g.PresalesCheck != nil && (!g.PresalesCheck.Valid || g.PresalesCheck.Withdrawn)
		for j := range g.Deliveries {
			d := &g.Deliveries[j]
			if d.Kind != "presales_draft" {
				continue
			}
			isInactive := d.Status == string(goalbook.DeliveryWithdrawn) || d.Status == string(goalbook.DeliverySuperseded)
			isStaleVersion := j != latestIdx
			if isInactive || isStaleVersion || checkInvalid {
				redactBoardPresalesDelivery(d)
			}
		}
	}
}

// verifyPresalesGoalDelivery 在明确业务动作操作待审草稿前调用 suiterun.PresalesService.VerifyDelivery，
// 实时核查价格、库存、修订、时效、跨店与授权；一旦失效立即撤回旧稿，绝不以演示替代实店，也绝不回退旧版。
func (s *Service) verifyPresalesGoalDelivery(
	ctx context.Context,
	st *goalbook.Store,
	goalID string,
	deliveryID string,
	cmdID string,
	expectedRev uint64,
	requireFound bool,
) (*uiprotocol.PresalesDeliveryCheckOut, *uiprotocol.Problem) {
	return s.verifyPresalesGoalDeliveryWithMode(ctx, st, goalID, deliveryID, cmdID, expectedRev, requireFound, false)
}

// verifyPresalesGoalDeliveryReadOnly 用于 ui.board.get 等只读读取路径实时复核最新客服草稿：
// 绝不触发 WithdrawDelivery 或改写目标/交付历史，同时绝不跳过已撤回最新版本而回退更早版本。
func (s *Service) verifyPresalesGoalDeliveryReadOnly(
	ctx context.Context,
	st *goalbook.Store,
	goalID string,
	deliveryID string,
	expectedRev uint64,
	requireFound bool,
) (*uiprotocol.PresalesDeliveryCheckOut, *uiprotocol.Problem) {
	return s.verifyPresalesGoalDeliveryWithMode(ctx, st, goalID, deliveryID, "", expectedRev, requireFound, true)
}

func (s *Service) verifyPresalesGoalDeliveryWithMode(
	ctx context.Context,
	st *goalbook.Store,
	goalID string,
	deliveryID string,
	cmdID string,
	expectedRev uint64,
	requireFound bool,
	readOnly bool,
) (*uiprotocol.PresalesDeliveryCheckOut, *uiprotocol.Problem) {
	if !readOnly {
		unlock := presalesVerifyLocks.lock(s.boardWorkspaceID() + ":" + goalID)
		defer unlock()
	}

	g, err := st.GetGoal(goalID)
	if err != nil {
		return nil, boardProblem(err)
	}
	deliveryID = strings.TrimSpace(deliveryID)
	cmdID = strings.TrimSpace(cmdID)
	if expectedRev > 0 && g.Revision != expectedRev {
		if !readOnly && cmdID != "" {
			if rec, recErr := st.GetReceipt(cmdID + ":withdraw"); recErr == nil &&
				rec.Operation == "withdraw_delivery" &&
				rec.TargetID == g.ID &&
				(deliveryID == "" || rec.ResultID == deliveryID) {
				if dlv, ok := findDeliveryByID(g, rec.ResultID); ok && dlv.Status == goalbook.DeliveryWithdrawn {
					return buildInactivePresalesDeliveryCheckOut(g, dlv), nil
				}
			}
		}
		return nil, errBoardRevisionMismatch()
	}

	latest, hasLatest := latestPresalesDelivery(g)
	var target *goalbook.Delivery
	if deliveryID != "" {
		if dlv, ok := findDeliveryByID(g, deliveryID); ok {
			cp := dlv
			target = &cp
		}
	} else if hasLatest {
		cp := *latest
		target = &cp
	}
	if target == nil {
		if requireFound {
			return nil, problem(uiprotocol.CodeNotFound, "当前目标没有可复核的客服草稿交付。", false)
		}
		return nil, nil
	}
	if target.Kind == "presales_draft" && hasLatest && latest.ID != target.ID {
		if latest.Status == goalbook.DeliveryWithdrawn {
			summary := fmt.Sprintf("目标最新草稿 %s v%d 已撤回（不自动回退更早版本），旧版草稿 %s v%d 不可沿用。", latest.ID, latest.Version, target.ID, target.Version)
			if reason := goalbook.DeliveryWithdrawnReason(*latest); reason != "" {
				summary = fmt.Sprintf("目标最新草稿 %s v%d 已撤回（不自动回退更早版本），旧版草稿 %s v%d 不可沿用：%s", latest.ID, latest.Version, target.ID, target.Version, reason)
			}
			return &uiprotocol.PresalesDeliveryCheckOut{
				GoalID:          g.ID,
				DeliveryID:      latest.ID,
				DeliveryVersion: latest.Version,
				Valid:           false,
				Withdrawn:       true,
				PriorRevision:   latest.SourceRevision,
				Summary:         summary,
				Revision:        g.Revision,
			}, nil
		}
		summary := fmt.Sprintf("草稿 %s v%d 已过时，当前最新草稿为 %s v%d，不可沿用旧版。", target.ID, target.Version, latest.ID, latest.Version)
		if target.Status == goalbook.DeliveryWithdrawn {
			summary = formatInactiveBoardPresalesDeliverySummary(*target)
		}
		return &uiprotocol.PresalesDeliveryCheckOut{
			GoalID:          g.ID,
			DeliveryID:      target.ID,
			DeliveryVersion: target.Version,
			Valid:           false,
			Withdrawn:       target.Status == goalbook.DeliveryWithdrawn,
			PriorRevision:   target.SourceRevision,
			Summary:         summary,
			Revision:        g.Revision,
		}, nil
	}
	if target.Status != goalbook.DeliveryReady && target.Status != goalbook.DeliveryDraft {
		return buildInactivePresalesDeliveryCheckOut(g, *target), nil
	}

	manifest, hasManifest := parsePresalesDeliveryManifest(*target)
	var storeID, teamID string
	if target.SuiteTarget.Pin.InstallationID != "" {
		storeID, teamID = target.SuiteTarget.Scope.StoreID, target.SuiteTarget.Scope.TeamID
	} else if hasManifest && presales.PlatformStoreID(manifest.Store) {
		scopeState, prob := s.loadPresalesGoalDemandStateReadOnly()
		if prob != nil {
			return nil, prob
		}
		source := scopeState.Sources[g.ID]
		if source.Store != manifest.Store || source.Team != manifest.Team {
			return nil, problem(uiprotocol.CodeAccessDenied, "草稿店铺资料与当前咨询绑定不符。", false)
		}
		storeID, teamID = source.Store, source.Team
	}
	cat, deps, matRef, openErr := s.openAuthorizedPresalesContext(ctx, storeID, teamID)
	if openErr == nil && cat != nil {
		defer func() { _ = cat.Close() }()
		business := presalesBusinessContext{cat: cat, deps: deps, material: matRef}
		if target.SuiteTarget.Pin.InstallationID != "" {
			if _, prob := s.resolveBusinessSuite(ctx, cat, business.caller(), presalesSuiteHandler, target.SuiteTarget); prob != nil {
				openErr = fmt.Errorf("%w: %s", presales.ErrForbidden, prob.Message)
			}
		}
		deps.Source = enrichPresalesSourceMetadata(deps.Source, matRef)
	}

	var verifyScope presales.AuthorizedScope
	switch {
	case openErr == nil && matRef.Mode == uiprotocol.PresalesModeFormal && matRef.Available:
		verifyScope = presales.AuthorizedScope{
			Store:           strings.TrimSpace(matRef.Store),
			Team:            strings.TrimSpace(matRef.Team),
			Brands:          slices.Clone(matRef.Brands),
			DefaultCurrency: strings.TrimSpace(matRef.Currency),
			SyntheticDemo:   false,
		}
	case openErr == nil && matRef.Mode == uiprotocol.PresalesModeDemo && matRef.Available:
		verifyScope = presales.AuthorizedScope{
			Store:           presalesAuthorizedStore,
			Team:            "T1",
			DefaultCurrency: "CNY",
			SyntheticDemo:   true,
		}
		// 正式店铺草稿绝不允许切到演示模式后继续展示或沿用。
		if hasManifest && !manifest.Synthetic {
			openErr = fmt.Errorf("%w: 当前工作空间已切换为演示模式，正式店铺草稿不可沿用", presales.ErrStoreScope)
		}
	default:
		store := strings.TrimSpace(matRef.Store)
		team := strings.TrimSpace(matRef.Team)
		synthetic := false
		if store == "" && hasManifest {
			store = strings.TrimSpace(manifest.Store)
		}
		if team == "" && hasManifest {
			team = strings.TrimSpace(manifest.Team)
		}
		if hasManifest {
			synthetic = manifest.Synthetic
		}
		if store == "" {
			store = presalesAuthorizedStore
		}
		if team == "" {
			team = "T1"
		}
		verifyScope = presales.AuthorizedScope{
			Store:         store,
			Team:          team,
			Brands:        slices.Clone(matRef.Brands),
			SyntheticDemo: synthetic,
		}
		if openErr == nil {
			openErr = presales.ErrUnavailable
		}
	}

	if readOnly {
		cmdID = ""
	} else if cmdID == "" {
		cmdID = fmt.Sprintf("auto-verify:%s:%s:v%d", g.ID, target.ID, target.Version)
	}
	res, err := presalesWorkflow.VerifyDelivery(ctx, st, suiterun.PresalesVerifyDeliveryInput{
		CommandID:        cmdID,
		GoalID:           g.ID,
		DeliveryID:       target.ID,
		ExpectedRevision: expectedRev,
		Scope:            verifyScope,
		ReadOnly:         readOnly,
	}, func(context.Context) (presales.Deps, func() error, error) {
		if openErr != nil {
			return presales.Deps{}, nil, openErr
		}
		return deps, nil, nil
	})
	if err != nil {
		return nil, presalesRunProblem(ctx, err)
	}
	return projectPresalesDeliveryCheckOut(res), nil
}

// verifyBoardPresalesDeliveries 在 ui.board.get 投影返回前以只读模式实时复核所有可见客服目标的最新草稿；
// 绝不主动撤回或改写原交付及验收历史，也不跳过已撤回最新版本回退旧版；失效/无权限/过时草稿正文在投影层立即隐藏。
func (s *Service) verifyBoardPresalesDeliveries(
	ctx context.Context,
	st *goalbook.Store,
	topicFilter string,
	goalFilter string,
	includeClosed bool,
) map[string]*uiprotocol.PresalesDeliveryCheckOut {
	if s == nil || s.cfg.BoardWorkStarter != nil {
		return nil
	}
	goals, err := st.ListGoals(goalbook.GoalFilter{})
	if err != nil {
		return nil
	}
	checks := make(map[string]*uiprotocol.PresalesDeliveryCheckOut)
	for _, g := range goals {
		if (topicFilter != "" && g.TopicID != topicFilter) || (goalFilter != "" && g.ID != goalFilter) {
			continue
		}
		if !includeClosed && isClosedGoalStatus(g.Status) {
			continue
		}
		if g.Suite == nil || g.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
			continue
		}
		latest, ok := latestPresalesDelivery(g)
		if !ok {
			continue
		}
		if chk, prob := s.verifyPresalesGoalDeliveryReadOnly(ctx, st, g.ID, latest.ID, 0, false); prob == nil && chk != nil {
			checks[g.ID] = chk
		}
	}
	return checks
}

// projectBoardGoalPresalesDemand 展示当前目标修订的核对条件与已答信息。
func (s *Service) projectBoardGoalPresalesDemand(g goalbook.Goal) *uiprotocol.PresalesDemandOut {
	demand, interpret := s.knownPresalesGoalDemand(g)
	if demand == nil {
		return nil
	}
	out := projectPresalesDemandOut(demand, "")
	out.InterpretObjective = interpret
	return out
}

func (s *Service) knownPresalesGoalDemand(g goalbook.Goal) (*presales.CustomerDemand, bool) {
	if g.Suite == nil || g.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
		return nil, false
	}
	qState := suiterun.ExtractPresalesConditions(g)
	saved, hasSaved := s.loadSavedPresalesGoalDemand(g)
	hasAsk := qState.Demand.Fit != nil || qState.Demand.BudgetFen != nil || qState.Demand.Currency != "" || qState.Demand.Limit > 0 ||
		qState.Demand.Occasion != "" || len(qState.Demand.Preferences) > 0 || len(qState.Demand.Constraints) > 0
	if !hasSaved && !hasAsk {
		return nil, false
	}
	var explicit *presales.CustomerDemand
	if hasSaved {
		cp := saved.Demand.Clone()
		explicit = &cp
	}
	var ask *presales.CustomerDemand
	if hasAsk {
		cp := qState.Demand.Clone()
		ask = &cp
	}
	var interpreted *presales.CustomerDemand
	if hasSaved && saved.InterpretObjective != nil && *saved.InterpretObjective && saved.Language != nil {
		turn := saved.Language.Demand.Clone()
		if turn.Operation == presales.OpRecommend && turn.RequestedStore == "" {
			turn.Source = presales.DemandSourceModel
			interpreted = &turn
		}
	}
	if interpreted == nil && hasSaved && saved.CarryForward != nil {
		known := saved.CarryForward.Demand.Clone()
		known.Explanation = "上一需求修订已核对的顾客条件，待结合本轮原话复核。"
		known.Source = presales.DemandSourceModel
		interpreted = &known
	}
	merged := presales.MergeCustomerDemand(explicit, ask, interpreted)
	return &merged, hasSaved && saved.InterpretObjective != nil && *saved.InterpretObjective
}

// boardAnswerAndContinuePresales 处理 ui.board.apply(answer_question, continue_presales=true)：
// 回答客服待答问题并在同一原目标原地续跑；评分题与取消绝不触发重跑、发送或下单。
func (s *Service) boardAnswerAndContinuePresales(
	ctx context.Context,
	st *goalbook.Store,
	args uiprotocol.BoardApplyArgs,
	cmdID string,
	goalID string,
) (uiprotocol.BoardOut, *uiprotocol.Problem) {
	if goalID == "" || strings.TrimSpace(args.QuestionID) == "" {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "回答并续跑客服问题必须提供 goal_id 与 question_id。", false)
	}
	unlock := presalesGoalExecLocks.lock(s.boardWorkspaceID() + ":" + goalID)
	defer unlock()

	g, err := st.GetGoal(goalID)
	if err != nil {
		return uiprotocol.BoardOut{}, boardProblem(err)
	}
	if g.Suite == nil || g.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidState, "仅女装售前客服套件目标支持 continue_presales 原地续跑。", false)
	}

	parsedIncoming, prob := parsePresalesDemandArgs(args.Presales)
	if prob != nil {
		return uiprotocol.BoardOut{}, prob
	}

	qID := strings.TrimSpace(args.QuestionID)
	q, isPending := lookupGoalQuestion(g, qID)
	if q != nil && q.Continuation != nil {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidState, "规划问答须通过普通看板答复和原规划等待点继续。", false)
	}
	selectedIDs := slices.Clone(args.SelectedIDs)
	useCustom := args.UseCustom
	customText := args.CustomText
	text := args.Text
	skipped := args.Skipped
	scoreValue := args.ScoreValue
	scoreComment := args.ScoreComment
	if q != nil && q.Kind == goalbook.QuestionSecret {
		if !args.Canceled && isPending && clientChannelOf(ctx) == "web" {
			return uiprotocol.BoardOut{}, problem(uiprotocol.CodeAccessDenied, "网页通道不支持提交凭据，请在受信宿主终端完成。", false)
		}
		selectedIDs = nil
		useCustom = false
		customText = ""
		text = ""
		skipped = false
		scoreValue = nil
		scoreComment = ""
	} else {
		normalizePresalesAnswerInput(q, &selectedIDs, &useCustom, &customText, &text, args.Canceled)
	}

	isScore := q != nil && (q.Kind == goalbook.QuestionScore || q.Subject == suiterun.PresalesScoreSubject)
	isFresh := true
	if _, recErr := st.GetReceipt(cmdID); recErr == nil {
		isFresh = false
	} else if !errors.Is(recErr, goalbook.ErrNotFound) {
		return uiprotocol.BoardOut{}, boardProblem(recErr)
	}

	var pendingScoreSpec *goalbook.ScoreSpec
	if !args.Canceled && isPending && isFresh {
		if prob := validatePresalesClarifyAnswer(q, selectedIDs, useCustom, customText, text, skipped, args.Canceled); prob != nil {
			return uiprotocol.BoardOut{}, prob
		}
		if q.Subject == "presales_fit_fit_each_quantity" {
			if demand := s.projectBoardGoalPresalesDemand(g); demand != nil && demand.Fit != nil {
				each, _ := strconv.Atoi(strings.TrimSpace(text))
				total := each * len(demand.Fit.Styles)
				if total > 100 || (demand.Fit.Quantity > 0 && total != demand.Fit.Quantity) {
					return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "每款件数与已确认的购买总件数不一致，或总量超过 100 件。", false)
				}
			}
		}
		if isScore && q.Score != nil {
			pendingScoreSpec = clonePtr(q.Score)
			if q.Score.DeliveryID != "" {
				chk, vProb := s.verifyPresalesGoalDelivery(ctx, st, goalID, q.Score.DeliveryID,
					fmt.Sprintf("auto-verify-score:%s:%s", goalID, q.Score.DeliveryID), 0, false)
				if vProb != nil {
					return uiprotocol.BoardOut{}, vProb
				}
				if refreshed, rErr := st.GetGoal(goalID); rErr == nil {
					g = refreshed
				}
				if chk != nil && (!chk.Valid || chk.Withdrawn) {
					msg := strings.TrimSpace(chk.Summary)
					if msg == "" {
						msg = "该交付草稿已撤回或已失效，不能再进行评分；请重新确认并生成新版草稿。"
					}
					return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidState, msg, false)
				}
			}
			if prob := checkDeliveryNotWithdrawn(g, pendingScoreSpec.DeliveryID, pendingScoreSpec.DeliveryVersion); prob != nil {
				return uiprotocol.BoardOut{}, prob
			}
		}
	}

	ansIn := suiterun.PresalesAnswerInput{
		CommandID:        cmdID,
		GoalID:           goalID,
		QuestionID:       qID,
		ExpectedRevision: args.ExpectedRevision,
		QuestionRevision: args.QuestionRevision,
		SelectedIDs:      selectedIDs,
		UseCustom:        useCustom,
		CustomText:       customText,
		Text:             text,
		Skipped:          skipped,
		ScoreValue:       scoreValue,
		ScoreComment:     scoreComment,
		Canceled:         args.Canceled,
	}

	// 评分题与取消绝不自动续跑、绝不自动外发或下单。
	if args.Canceled || isScore || q == nil || !suiterun.IsPresalesClarifySubject(q.Subject) {
		latest, _, err := presalesWorkflow.AnswerAndContinue(ctx, st, ansIn, "", suiterun.PresalesOptions{}, nil)
		if err != nil {
			if pendingScoreSpec != nil && errors.Is(err, goalbook.ErrInvalidInput) {
				return uiprotocol.BoardOut{}, scoreAnswerProblem(pendingScoreSpec, args.Skipped, args.ScoreValue)
			}
			return uiprotocol.BoardOut{}, boardProblem(err)
		}
		receipt := &uiprotocol.BoardReceipt{
			CommandID: cmdID,
			Operation: uiprotocol.BoardActionAnswerQuestion,
			TargetID:  latest.ID,
			ResultID:  qID,
			Revision:  latest.Revision,
			Replayed:  !isFresh,
			Summary:   "已记录答复（评分与取消不触发自动重跑或发送）。",
		}
		return s.projectBoardWithPresales(ctx, st, "", "", true, receipt, nil, nil)
	}

	// 澄清题续跑：实时校验预置客服套件与同工程单店资料授权、版本、时效与磁盘完整性。
	continueCmdID := cmdID + ":continue"
	runReceipt, err := st.GetReceipt(continueCmdID)
	if err != nil && !errors.Is(err, goalbook.ErrNotFound) {
		return uiprotocol.BoardOut{}, boardProblem(err)
	}
	prior, prob := presalesRunForReplay(g, runReceipt)
	if prob != nil {
		return uiprotocol.BoardOut{}, prob
	}
	business, prob := s.openPresalesBusinessContext(ctx, g.ID, prior)
	if prob != nil {
		return uiprotocol.BoardOut{}, prob
	}
	cat, deps, matRef := business.cat, business.deps, business.material
	defer func() { _ = cat.Close() }()

	effectiveDemand := s.resolveGoalPresalesDemand(g, parsedIncoming)
	var explicitDemand *presales.CustomerDemand
	if effectiveDemand.provided {
		cp := effectiveDemand.demand.Clone()
		explicitDemand = &cp
	}
	runOpts, authStore := buildPresalesRunOptions(
		matRef, deps, explicitDemand,
		effectiveDemand.expectedRev, effectiveDemand.expectedDigest,
		effectiveDemand.askPreferences, effectiveDemand.askConstraints,
	)
	s.preparePresalesBilling(&runOpts, g.ID, business)
	if prob := validatePresalesDemandPolicy(effectiveDemand, authStore); prob != nil {
		return uiprotocol.BoardOut{}, prob
	}
	s.configurePresalesLanguage(g, effectiveDemand, &runOpts, &deps)
	deps.Source = enrichPresalesSourceMetadata(deps.Source, matRef)
	if effectiveDemand.demand.Fit == nil {
		if _, denyMsg, ok := parsePresalesStoreScopeForAuthorized(presalesScopeGoal(g, effectiveDemand), authStore); !ok {
			return uiprotocol.BoardOut{}, problem(uiprotocol.CodeAccessDenied, denyMsg, false)
		}
	}

	if parsedIncoming.provided && isFresh {
		if prob := s.savePresalesGoalDemand(g.ID, g.SpecRevision, effectiveDemand); prob != nil {
			return uiprotocol.BoardOut{}, prob
		}
	}

	materials := s.inspectPresalesMaterialsWithRef(ctx, deps, &matRef)

	var stepProb *uiprotocol.Problem
	if runOpts.InterpretObjective {
		runOpts.VerifyEvidence = func(pctx context.Context) error {
			curGoal, err := st.GetGoal(goalID)
			if err != nil {
				return err
			}
			stepProb = s.verifyPresalesSuiteStepBindingForScope(pctx, cat, presalesScopeGoal(curGoal, effectiveDemand), authStore, true, false)
			if stepProb != nil {
				return presales.ErrForbidden
			}
			return nil
		}
	}
	provider := func(pctx context.Context) (presales.Deps, func() error, error) {
		curGoal, gErr := st.GetGoal(goalID)
		if gErr != nil {
			return presales.Deps{}, nil, gErr
		}
		readyForEvidence := !runOpts.InterpretObjective && presalesGoalReadyForEvidence(curGoal, runOpts)
		if sp := s.verifyPresalesSuiteStepBindingForScope(pctx, cat, presalesScopeGoal(curGoal, effectiveDemand), authStore, readyForEvidence, effectiveDemand.demand.Fit != nil && !runOpts.InterpretObjective); sp != nil {
			stepProb = sp
			return presales.Deps{}, nil, presales.ErrForbidden
		}
		return deps, nil, nil
	}

	latest, outcome, runErr := presalesWorkflow.AnswerAndContinue(ctx, st, ansIn, continueCmdID, runOpts, provider)
	if stepProb != nil {
		return uiprotocol.BoardOut{}, stepProb
	}
	if runErr != nil {
		if outcome != nil {
			s.reconcilePresalesCall(ctx, st, latest.ID, *outcome, nil)
		}
		return uiprotocol.BoardOut{}, presalesRunProblem(ctx, runErr)
	}

	var presalesOut *uiprotocol.GoalsStartPresalesOut
	var checkOut *uiprotocol.PresalesDeliveryCheckOut
	var resultID = qID
	var summary = "已记录答复并在原目标续跑。"
	var replayed = !isFresh
	if outcome != nil {
		if outcome.Status == presales.StatusDraft && outcome.DeliveryID != "" {
			chk, vProb := s.verifyPresalesGoalDelivery(ctx, st, latest.ID, outcome.DeliveryID,
				fmt.Sprintf("auto-verify-run:%s:%s:v%d", latest.ID, outcome.DeliveryID, outcome.DeliveryVersion), 0, false)
			if vProb != nil {
				s.reconcilePresalesCall(ctx, st, latest.ID, *outcome, nil)
				return uiprotocol.BoardOut{}, vProb
			}
			checkOut = chk
			if refreshed, rErr := st.GetGoal(latest.ID); rErr == nil {
				latest = refreshed
			}
		}
		if prob := s.reconcilePresalesCall(ctx, st, latest.ID, *outcome, checkOut); prob != nil {
			return uiprotocol.BoardOut{}, prob
		}
		if prob := presalesStartOutcomeProblem(*outcome); prob != nil {
			return uiprotocol.BoardOut{}, prob
		}
		po := s.buildPresalesOutcomeDTO(presalesRunOutcome{
			outcome:       *outcome,
			goal:          latest,
			materials:     materials,
			deliveryCheck: checkOut,
		})
		presalesOut = &po
		if outcome.ResultID != "" {
			resultID = outcome.ResultID
		}
		if strings.TrimSpace(outcome.Summary) != "" {
			summary = outcome.Summary
		}
		replayed = replayed && outcome.Replayed
	}
	receipt := &uiprotocol.BoardReceipt{
		CommandID: cmdID,
		Operation: uiprotocol.BoardActionAnswerQuestion,
		TargetID:  latest.ID,
		ResultID:  resultID,
		Revision:  latest.Revision,
		Replayed:  replayed,
		Summary:   summary,
	}
	return s.projectBoardWithPresales(ctx, st, "", "", true, receipt, presalesOut, checkOut)
}

// presalesReopenCarryScope 解析重开沿用上一修订顾客条件所用的店铺作用域：已绑定的平台限定店直接沿用，
// 普通正式店须实时核验为真实、已授权且有效的正式资料。旧普通正式店目标缺绑定状态时，仅沿已核对交付
// manifest 的 store/team 经同一实时核验补载并返回 backfill=true；其余情形 ok=false，调用方退回不沿用。
func (s *Service) presalesReopenCarryScope(ctx context.Context, g goalbook.Goal, bound presalesScopeRef) (scope presalesScopeRef, backfill, ok bool) {
	switch {
	case bound.Store == "" && bound.Team == "":
		prior, found := latestPresalesDelivery(g)
		if !found {
			return presalesScopeRef{}, false, false
		}
		manifest, has := parsePresalesDeliveryManifest(*prior)
		// 平台限定店自打开起即登记来源，缺状态属异常，不在此补载；合成草稿同样不补载。
		if !has || manifest.Synthetic || manifest.Store == "" || manifest.Team == "" || presales.PlatformStoreID(manifest.Store) {
			return presalesScopeRef{}, false, false
		}
		bound, backfill = presalesScopeRef{Store: manifest.Store, Team: manifest.Team}, true
	case presales.PlatformStoreID(bound.Store) && bound.Team != "":
		return bound, false, true
	case bound.Store == "" || bound.Team == "":
		return presalesScopeRef{}, false, false
	}
	cat, _, material, err := s.openAuthorizedPresalesContext(ctx, bound.Store, bound.Team)
	if err != nil {
		return presalesScopeRef{}, false, false
	}
	_ = cat.Close()
	live, formal := presalesFormalMaterialScope(material)
	if !formal || live != bound {
		return presalesScopeRef{}, false, false
	}
	return bound, backfill, true
}

// boardReopenGoal 处理 ui.board.apply(reopen_goal)：在待审、评分或完成后于同一原目标重开，
// 保留原 GoalID、历史交付、依据与评分，并按需撤回旧稿或更新条件（令旧条件自动失效）。
func (s *Service) boardReopenGoal(
	ctx context.Context,
	st *goalbook.Store,
	args uiprotocol.BoardApplyArgs,
	cmdID string,
	goalID string,
) (uiprotocol.BoardOut, *uiprotocol.Problem) {
	if goalID == "" {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "重开目标必须指定 goal_id。", false)
	}
	unlock := presalesGoalExecLocks.lock(s.boardWorkspaceID() + ":" + goalID)
	defer unlock()

	parsedIncoming, prob := parsePresalesDemandArgs(args.Presales)
	if prob != nil {
		return uiprotocol.BoardOut{}, prob
	}

	reqHash, err := hashReopenRequest(goalID, args)
	if err != nil {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInternal, "计算重开命令指纹失败。", false)
	}

	// 检查幂等回执，支持断线重放与重启恢复。
	state, prob := s.loadPresalesGoalDemandStateReadOnly()
	if prob != nil {
		return uiprotocol.BoardOut{}, prob
	}
	if rec, ok := state.ReopenReceipts[cmdID]; ok {
		if rec.GoalID != goalID || rec.RequestHash != reqHash {
			return uiprotocol.BoardOut{}, errBoardCmdConflict()
		}
		receipt := &uiprotocol.BoardReceipt{
			CommandID: cmdID,
			Operation: uiprotocol.BoardActionReopenGoal,
			TargetID:  rec.GoalID,
			ResultID:  rec.GoalID,
			Revision:  rec.Revision,
			Replayed:  true,
			Summary:   rec.Summary,
		}
		return s.projectBoardWithPresales(ctx, st, "", "", true, receipt, nil, nil)
	}
	stored, recErr := st.GetReceipt(cmdID)
	if recErr != nil && !errors.Is(recErr, goalbook.ErrNotFound) {
		return uiprotocol.BoardOut{}, boardProblem(recErr)
	}
	if recErr == nil && (stored.Operation != uiprotocol.BoardActionReopenGoal || stored.TargetID != goalID) {
		return uiprotocol.BoardOut{}, errBoardCmdConflict()
	}

	g, err := st.GetGoal(goalID)
	if err != nil {
		return uiprotocol.BoardOut{}, boardProblem(err)
	}

	if recErr != nil && g.Suite != nil && g.Suite.SuiteID == uiprotocol.SuiteCustomerServiceID {
		authStore := s.resolveAuthorizedPresalesStoreForDraft(ctx, g.ID)
		if prob := validatePresalesDemandPolicy(parsedIncoming, authStore); prob != nil {
			return uiprotocol.BoardOut{}, prob
		}
		if parsedIncoming.demand.Fit != nil {
			resolved := s.resolveGoalPresalesDemand(g, parsedIncoming)
			answered := suiterun.ExtractPresalesConditions(g)
			known := presales.MergeCustomerDemand(nil, &answered.Demand, nil)
			resolved.demand = presales.MergeCustomerDemand(&resolved.demand, nil, &known)
			parsedIncoming = resolved
		}
		var carry *presalesLanguageCarry
		var carryBackfill bool
		previousTurn := state.Goals[g.ID]
		// The form may show prior conditions while the current original is pending.
		// A new original may only inherit the last successfully checked revision.
		awaitsCheck := previousTurn.SpecRevision == g.SpecRevision && previousTurn.CarryForward != nil &&
			(previousTurn.Language == nil || previousTurn.Language.Demand.Operation != presales.OpRecommend ||
				previousTurn.Language.Demand.RequestedStore != "")
		if !awaitsCheck && parsedIncoming.interpretsObjective() &&
			strings.TrimSpace(args.Objective) != "" && strings.TrimSpace(args.Objective) != g.Objective {
			if scope, backfilled, ok := s.presalesReopenCarryScope(ctx, g, state.Sources[g.ID]); ok {
				if known, _ := s.knownPresalesGoalDemand(g); known != nil && known.Fit != nil &&
					len(known.Fit.Styles) > 0 && known.RequestedStore == "" &&
					(known.Operation == "" || known.Operation == presales.OpRecommend) {
					known.CustomerWords, known.Explanation = "", ""
					carry = &presalesLanguageCarry{Scope: scope, PriorSpecRevision: g.SpecRevision, Demand: *known}
					carryBackfill = backfilled
					if prior, ok := latestPresalesDelivery(g); ok && parsedIncoming.expectedRev == "" && parsedIncoming.expectedDigest == "" {
						if run, found := findGoalRun(g, prior.RunID); found && run.SpecRevision == g.SpecRevision {
							parsedIncoming.expectedRev, parsedIncoming.expectedDigest = prior.SourceRevision, prior.SourceDigest
						}
					}
				}
			}
		}

		reopenIn := suiterun.PresalesReopenInput{
			CommandID:           cmdID,
			GoalID:              goalID,
			ExpectedRevision:    args.ExpectedRevision,
			Reason:              args.Reason,
			Objective:           nonEmptyPtr(args.Objective),
			Constraints:         slices.Clone(args.Constraints),
			ReplaceConstraints:  args.ReplaceConstraints,
			WithdrawActiveDraft: args.WithdrawActiveDraft || parsedIncoming.demand.Fit != nil || parsedIncoming.interpretsObjective(),
		}
		// 仅更新结构化顾客条件（args.Presales）时同样递增 SpecRevision，令旧 ask_user 条件自动失效。
		if parsedIncoming.provided && reopenIn.Objective == nil && !reopenIn.ReplaceConstraints && len(reopenIn.Constraints) == 0 {
			obj := g.Objective
			reopenIn.Objective = &obj
		}
		reopened, err := presalesWorkflow.Reopen(ctx, st, reopenIn)
		if err != nil {
			return uiprotocol.BoardOut{}, boardProblem(err)
		}
		const reopenSummary = "已在同一原目标重开，保留历史交付、依据与评分。"
		if _, prob := s.updatePresalesGoalDemandState(func(stFile *presalesGoalDemandStateFile) *uiprotocol.Problem {
			if parsedIncoming.provided {
				stFile.Goals[reopened.ID] = presalesGoalDemandRecord{
					InterpretObjective: parsedIncoming.interpretObjective,
					CarryForward:       carry,
					GoalID:             reopened.ID,
					SpecRevision:       reopened.SpecRevision,
					Demand:             parsedIncoming.demand.Clone(),
					AskPreferences:     parsedIncoming.askPreferences,
					AskConstraints:     parsedIncoming.askConstraints,
					ExpectedRev:        parsedIncoming.expectedRev,
					ExpectedDigest:     parsedIncoming.expectedDigest,
					UpdatedAt:          s.presalesNow().UTC(),
				}
				// 沿已核对交付补载的店铺来源随本次沿用一并登记，令后续运行与 carry 作用域一致。
				if carry != nil && carryBackfill && stFile.Sources[reopened.ID].Store == "" {
					if stFile.Sources == nil {
						stFile.Sources = make(map[string]presalesScopeRef)
					}
					stFile.Sources[reopened.ID] = carry.Scope
				}
			}
			stFile.ReopenReceipts[cmdID] = presalesReopenReceipt{
				CommandID:   cmdID,
				GoalID:      reopened.ID,
				RequestHash: reqHash,
				Revision:    reopened.Revision,
				Summary:     reopenSummary,
				RecordedAt:  s.presalesNow().UTC(),
			}
			return nil
		}); prob != nil {
			return uiprotocol.BoardOut{}, prob
		}
		receipt := &uiprotocol.BoardReceipt{
			CommandID: cmdID,
			Operation: uiprotocol.BoardActionReopenGoal,
			TargetID:  reopened.ID,
			ResultID:  reopened.ID,
			Revision:  reopened.Revision,
			Replayed:  false,
			Summary:   reopenSummary,
		}
		return s.projectBoardWithPresales(ctx, st, "", "", true, receipt, nil, nil)
	}

	if parsedIncoming.provided || args.WithdrawActiveDraft || args.ReplaceConstraints {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "仅客服套件目标支持重开附带顾客条件、撤回草稿或替换约束。", false)
	}
	reopened, rec, err := st.ReopenGoal(goalbook.TransitionInput{
		CommandMeta: goalbook.CommandMeta{CommandID: cmdID, ExpectedRevision: args.ExpectedRevision},
		GoalID:      goalID,
		Reason:      args.Reason,
	})
	if err != nil {
		return uiprotocol.BoardOut{}, boardProblem(err)
	}
	receipt := &uiprotocol.BoardReceipt{
		CommandID: rec.CommandID,
		Operation: uiprotocol.BoardActionReopenGoal,
		TargetID:  reopened.ID,
		ResultID:  reopened.ID,
		Revision:  reopened.Revision,
		Replayed:  rec.Replayed,
		Summary:   rec.Summary,
	}
	return s.projectBoardWithPresales(ctx, st, "", "", true, receipt, nil, nil)
}

// boardVerifyPresalesDelivery 处理 ui.board.apply(verify_delivery)：实时核查指定或最新待审客服草稿，
// 若价格、库存、版本、时效、跨店或授权失效则立即撤回旧稿并返回结构化冲突。
func (s *Service) boardVerifyPresalesDelivery(
	ctx context.Context,
	st *goalbook.Store,
	args uiprotocol.BoardApplyArgs,
	cmdID string,
	goalID string,
) (uiprotocol.BoardOut, *uiprotocol.Problem) {
	if goalID == "" {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidArgument, "复核交付草稿必须指定 goal_id。", false)
	}
	g, err := st.GetGoal(goalID)
	if err != nil {
		return uiprotocol.BoardOut{}, boardProblem(err)
	}
	if g.Suite == nil || g.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
		return uiprotocol.BoardOut{}, problem(uiprotocol.CodeInvalidState, "仅女装售前客服套件目标支持 verify_delivery 实时草稿复核。", false)
	}
	checkOut, prob := s.verifyPresalesGoalDelivery(ctx, st, goalID, strings.TrimSpace(args.DeliveryID), cmdID, args.ExpectedRevision, true)
	if prob != nil {
		return uiprotocol.BoardOut{}, prob
	}
	receipt := &uiprotocol.BoardReceipt{
		CommandID: cmdID,
		Operation: uiprotocol.BoardActionVerifyDelivery,
		TargetID:  goalID,
		ResultID:  checkOut.DeliveryID,
		Revision:  checkOut.Revision,
		Summary:   checkOut.Summary,
	}
	return s.projectBoardWithPresales(ctx, st, "", "", true, receipt, nil, checkOut)
}

func (s *Service) projectBoardWithPresales(
	ctx context.Context,
	st *goalbook.Store,
	topicFilter string,
	goalFilter string,
	includeClosed bool,
	receipt *uiprotocol.BoardReceipt,
	presalesOut *uiprotocol.GoalsStartPresalesOut,
	deliveryCheck *uiprotocol.PresalesDeliveryCheckOut,
) (uiprotocol.BoardOut, *uiprotocol.Problem) {
	var checks map[string]*uiprotocol.PresalesDeliveryCheckOut
	if deliveryCheck != nil && deliveryCheck.GoalID != "" {
		checks = map[string]*uiprotocol.PresalesDeliveryCheckOut{deliveryCheck.GoalID: deliveryCheck}
	}
	out, prob := s.projectBoard(ctx, st, topicFilter, goalFilter, includeClosed, receipt, s.snapshotBoardCodingGoals(ctx, st), checks)
	if prob != nil {
		return out, prob
	}
	if presalesOut != nil && presalesOut.Delivery != nil {
		dlv := presalesOut.Delivery
		if dlv.Kind == "presales_draft" &&
			(dlv.Status == string(goalbook.DeliveryWithdrawn) ||
				dlv.Status == string(goalbook.DeliverySuperseded) ||
				(deliveryCheck != nil && (!deliveryCheck.Valid || deliveryCheck.Withdrawn))) {
			redactBoardPresalesDelivery(dlv)
			presalesOut.Evidence = nil
			presalesOut.PendingChecks = nil
		}
	}
	out.Presales = presalesOut
	out.DeliveryCheck = deliveryCheck
	return out, nil
}

func hashReopenRequest(goalID string, args uiprotocol.BoardApplyArgs) (string, error) {
	raw, err := json.Marshal(struct {
		GoalID              string                         `json:"goal_id"`
		ExpectedRevision    uint64                         `json:"expected_revision,omitempty"`
		Reason              string                         `json:"reason,omitempty"`
		Objective           string                         `json:"objective,omitempty"`
		Constraints         []string                       `json:"constraints,omitempty"`
		ReplaceConstraints  bool                           `json:"replace_constraints,omitempty"`
		WithdrawActiveDraft bool                           `json:"withdraw_active_draft,omitempty"`
		Presales            *uiprotocol.PresalesDemandArgs `json:"presales,omitempty"`
	}{
		GoalID:              goalID,
		ExpectedRevision:    args.ExpectedRevision,
		Reason:              strings.TrimSpace(args.Reason),
		Objective:           strings.TrimSpace(args.Objective),
		Constraints:         args.Constraints,
		ReplaceConstraints:  args.ReplaceConstraints,
		WithdrawActiveDraft: args.WithdrawActiveDraft,
		Presales:            args.Presales,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
