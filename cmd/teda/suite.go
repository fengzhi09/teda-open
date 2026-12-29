package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"teda/internal/builtins"
	"teda/internal/resource"
	"teda/internal/resourceapi"
	"teda/internal/suitehost"
	"teda/internal/suitemcp"
)

const suiteUsage = `teda suite <命令> [选项]

目录与安装
  list [--publisher P] [--suite ID]
  inspect|preflight|install --publisher P --suite ID --revision N --entry ENTRY [--source SOURCE]
  install 另可用 --config-revision REV 固定安装配置
  涉及权益、发布方或权限变化时，先显示本次范围和条款，再请求确认。

业务绑定
  binding --entry ENTRY
  trial --entry ENTRY --installation ID --expected-revision N --trial-for 1h
  enable|upgrade|rollback --entry ENTRY --installation ID --expected-revision N
  stop-trial --entry ENTRY --expected-revision N
  stop --installation ID
  receipt --receipt ID
  团队继承店铺时，从 binding 回读 --expected-parent-revision N。首次变更使用修订 0。

登记与资源授权
  preflight-import|import --alias ALIAS --suite-import-alias ALIAS=P/SOURCE/PACKAGE@N:DIR
  公开发行使用 --public-suite-import-alias。两种来源登记均可重复传入以补齐精确依赖。
  grant-package|revoke-package --source SOURCE --package PACKAGE

所有命令可用 --workspace PATH（默认当前目录）、--workspace-id ID、
--state-dir DIR（默认 TEDA 状态目录）、--root DIR（显式资源库）及 --store/--brand/--team。
`

type suiteCLIOptions struct {
	workspace, workspaceID, stateDir, root string
	store, brand, team                     string
	publisher, suite, source, entry        string
	installation, config, receipt          string
	alias, packageID                       string
	revision, expected, parent             int
	trialFor                               time.Duration
	entitled, public                       []string
}

var suiteBindingCommands = map[string]resource.SuiteBindingAction{
	"trial": resource.SuiteTrial, "enable": resource.SuiteEnable, "upgrade": resource.SuiteUpgrade,
	"rollback": resource.SuiteRollback, "stop-trial": resource.SuiteStopTrial,
}

func runSuite(args []string) error {
	return runSuiteCommand(context.Background(), args, os.Stdin, os.Stdout)
}

func runSuiteCommand(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(out, suiteUsage)
		return nil
	}
	command := args[0]
	switch command {
	case "list", "inspect", "preflight", "install", "binding", "stop", "receipt", "preflight-import", "import", "grant-package", "revoke-package":
	default:
		if suiteBindingCommands[command] == "" {
			return errors.New("未知套件命令，请运行 teda suite help")
		}
	}
	var opts suiteCLIOptions
	flags := newFlagSet("teda suite " + command)
	opts.defineFlags(flags)
	if err := flags.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(out, suiteUsage)
		return nil
	} else if err != nil || flags.NArg() > 0 {
		return errors.New("套件命令参数错误，请运行 teda suite help")
	}
	if err := opts.validate(command); err != nil {
		return err
	}
	binding, err := opts.localBinding()
	if err != nil {
		return err
	}
	dispatcher, closeResource, err := opts.dispatcher(ctx, command, binding.Caller.WorkspaceID)
	if err != nil {
		return err
	}
	defer closeResource()
	return opts.execute(ctx, command, dispatcher, binding, in, out)
}

func (o *suiteCLIOptions) defineFlags(set *flag.FlagSet) {
	set.StringVar(&o.workspace, "workspace", ".", "工作区路径")
	set.StringVar(&o.workspaceID, "workspace-id", "", "受信工作区标识")
	set.StringVar(&o.stateDir, "state-dir", "", "TEDA 状态目录")
	set.StringVar(&o.root, "root", "", "资源库目录")
	set.StringVar(&o.store, "store", "", "店铺标识")
	set.StringVar(&o.brand, "brand", "", "品牌标识")
	set.StringVar(&o.team, "team", "", "团队标识")
	set.StringVar(&o.publisher, "publisher", "", "经核验发布方")
	set.StringVar(&o.suite, "suite", "", "套件标识")
	set.StringVar(&o.source, "source", "", "资源分发来源")
	set.StringVar(&o.entry, "entry", "", "业务入口")
	set.StringVar(&o.installation, "installation", "", "固定安装标识")
	set.StringVar(&o.config, "config-revision", "", "获准配置修订")
	set.StringVar(&o.receipt, "receipt", "", "套件变更回执")
	set.StringVar(&o.alias, "alias", "", "受信导入别名")
	set.StringVar(&o.packageID, "package", "", "资源包标识")
	set.IntVar(&o.revision, "revision", 0, "套件修订")
	set.IntVar(&o.expected, "expected-revision", -1, "预期绑定修订")
	set.IntVar(&o.parent, "expected-parent-revision", 0, "预期店铺默认绑定修订")
	set.DurationVar(&o.trialFor, "trial-for", 0, "试行有效期")
	set.Func("suite-import-alias", "要求权益的导入来源", func(value string) error {
		o.entitled = append(o.entitled, value)
		return nil
	})
	set.Func("public-suite-import-alias", "公开套件的导入来源", func(value string) error {
		o.public = append(o.public, value)
		return nil
	})
}

func (o suiteCLIOptions) validate(command string) error {
	switch command {
	case "inspect", "preflight", "install":
		if o.publisher == "" || o.suite == "" || o.revision <= 0 || o.entry == "" {
			return errors.New("须提供发布方、套件、正整数修订和入口")
		}
	case "preflight-import", "import":
		if o.alias == "" {
			return errors.New("须提供已登记的导入别名")
		}
	case "grant-package", "revoke-package":
		if o.source == "" || o.packageID == "" {
			return errors.New("须提供资源来源和包标识")
		}
	case "binding":
		if o.entry == "" {
			return errors.New("须提供业务入口")
		}
	case "stop":
		if o.installation == "" {
			return errors.New("须提供当前范围内的安装标识")
		}
	case "receipt":
		if o.receipt == "" {
			return errors.New("须提供收据标识")
		}
	default:
		if action := suiteBindingCommands[command]; action != "" {
			if o.entry == "" || o.expected < 0 || o.parent < 0 || (action != resource.SuiteStopTrial && o.installation == "") {
				return errors.New("须提供入口、预期绑定修订及适用的安装标识")
			}
			if action == resource.SuiteTrial && o.trialFor <= 0 {
				return errors.New("试行须提供正的 --trial-for，例如 1h")
			}
		}
	}
	return nil
}

func (o suiteCLIOptions) localBinding() (resourceapi.Binding, error) {
	wsID := strings.TrimSpace(o.workspaceID)
	if wsID == "" {
		var err error
		wsID, err = suitemcp.WorkspaceID(o.workspace)
		if err != nil {
			return resourceapi.Binding{}, err
		}
	}
	return resourceapi.Binding{SubjectID: "teda-local-suite", AllowAdmin: true, Caller: resource.Caller{
		Role: resource.RoleAdmin, WorkspaceID: wsID, StoreID: o.store, BrandID: o.brand, TeamID: o.team,
	}}, nil
}

func (o suiteCLIOptions) dispatcher(ctx context.Context, command, wsID string) (*resourceapi.Dispatcher, func(), error) {
	aliases := make(map[string]resourceapi.ImportSource)
	roots, err := suitehost.AddImportAliases(aliases, nil, o.entitled, resource.SuiteAccessEntitled)
	if err != nil {
		return nil, nil, err
	}
	roots, err = suitehost.AddImportAliases(aliases, roots, o.public, resource.SuiteAccessPublic)
	if err != nil {
		return nil, nil, err
	}
	preview := command == "inspect" || command == "preflight" || command == "preflight-import"
	service, cleanup, err := o.openSuiteResources(ctx, wsID, roots, preview)
	if err != nil {
		return nil, nil, err
	}
	d, err := resourceapi.NewDispatcher(resourceapi.Config{
		Resources: service, ImportAliases: aliases, SuiteEntitlement: suitehost.EntitlementCheck(), SuiteTerms: suitehost.TermsLookup(),
	})
	closeResource := func() {
		_ = service.Close()
		cleanup()
	}
	if err != nil {
		closeResource()
		return nil, nil, err
	}
	return d, closeResource, nil
}

func (o suiteCLIOptions) openSuiteResources(ctx context.Context, wsID string, roots []string, preview bool) (*resource.Service, func(), error) {
	root := o.root
	builtin := root == ""
	if builtin {
		root = suitemcp.BuiltinsDir(suitemcp.ResolveStateDir(o.stateDir))
	}
	cleanup := func() {}
	if preview {
		_, err := os.Stat(filepath.Join(root, "relations.db"))
		switch {
		case err == nil:
			svc, err := resource.Open(resource.Config{RootDir: root, TrustedImportRoots: roots, ReadOnly: true})
			return svc, cleanup, err
		case !errors.Is(err, os.ErrNotExist):
			return nil, nil, err
		}
		// A first preview uses a temporary catalog so it cannot install or publish into the chosen state directory.
		tempRoot, err := os.MkdirTemp("", "teda-suite-preview-")
		if err != nil {
			return nil, nil, err
		}
		root = tempRoot
		cleanup = func() { _ = os.RemoveAll(tempRoot) }
	}
	var service *resource.Service
	var err error
	if builtin {
		var catalog *builtins.Catalog
		catalog, err = builtins.Open(ctx, root, wsID)
		if err == nil && len(roots) == 0 {
			return catalog.Service(), cleanup, nil
		}
		if err == nil {
			err = catalog.Close()
		}
	}
	if err == nil {
		service, err = resource.Open(resource.Config{RootDir: root, TrustedImportRoots: roots})
	}
	if err != nil {
		cleanup()
	}
	return service, cleanup, err
}

func (o suiteCLIOptions) execute(ctx context.Context, command string, d *resourceapi.Dispatcher, b resourceapi.Binding, in io.Reader, out io.Writer) error {
	version := resource.SuiteVersionRef{SuiteKey: resource.SuiteKey{PublisherID: o.publisher, SuiteID: o.suite},
		Revision: o.revision, Entry: o.entry}
	inspect := resourceapi.SuiteInspectInput{Version: version, Source: o.source}
	install := resourceapi.SuiteInstallInput{SuiteInspectInput: inspect, ConfigRevision: o.config}
	switch command {
	case "list":
		found, err := d.ListSuites(ctx, b, resourceapi.SuiteListInput{PublisherID: o.publisher, SuiteID: o.suite})
		if err != nil {
			return err
		}
		for _, release := range found.Suites {
			printSuiteRelease(out, release)
		}
		return nil
	case "inspect":
		detail, err := d.InspectSuite(ctx, b, inspect)
		if err != nil {
			return err
		}
		printSuiteDetail(out, detail)
		for _, dep := range detail.Manifest.Requires {
			fmt.Fprintf(out, "依赖 %s %s/%s@%d %s\n", dep.Kind, dep.Source, dep.Package, dep.Revision, dep.Entry)
		}
		return nil
	case "preflight":
		preview, err := d.PreflightSuite(ctx, b, install)
		if err != nil {
			return err
		}
		printSuitePlan(out, preview.Change)
		return nil
	case "install":
		preview, err := d.PreflightSuite(ctx, b, install)
		if err != nil {
			return err
		}
		if err := confirmSuitePlan(in, out, preview.Change, preview.Confirmation); err != nil {
			return err
		}
		install.Confirmation = preview.Confirmation
		record, err := d.InstallSuite(ctx, b, install)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "安装 %s · %s/%s@%d · %s\n", record.ID, record.Version.PublisherID,
			record.Version.SuiteID, record.Version.Revision, record.Version.Entry)
		return nil
	case "binding":
		state, err := d.SuiteBinding(ctx, b, resourceapi.SuiteResolveInput{Capability: o.entry})
		if err != nil {
			return err
		}
		printSuiteBinding(out, state)
		return nil
	case "stop":
		record, err := d.RevokeSuiteInstallation(ctx, b, resourceapi.SuiteRevokeInput{InstallationID: o.installation})
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "已撤销安装 %s\n", record.InstallationID)
		return nil
	case "receipt":
		record, err := d.SuiteReceipt(ctx, b, resourceapi.SuiteReceiptInput{ReceiptID: o.receipt})
		if err != nil {
			return err
		}
		printSuiteReceipt(out, record)
		return nil
	case "preflight-import":
		report, err := d.AdminPreflight(ctx, b, resourceapi.AdminPreflightInput{Alias: o.alias})
		if err != nil {
			return err
		}
		if report.Conflict {
			return resource.ErrRevisionConflict
		}
		fmt.Fprintf(out, "导入预检 %s/%s@%d · %d 个文件 · SHA-256 %s\n", report.Source, report.PackageID, report.Revision,
			report.FileCount, report.ManifestDigest)
		return nil
	case "import":
		record, err := d.AdminImport(ctx, b, resourceapi.AdminImportInput{Alias: o.alias})
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "导入 %s/%s@%d · 回执 %s\n", record.Source, record.PackageID, record.Revision, record.ReceiptID)
		return nil
	case "grant-package", "revoke-package":
		req := resourceapi.AdminGrantInput{WorkspaceID: b.Caller.WorkspaceID, StoreID: b.Caller.StoreID,
			BrandID: b.Caller.BrandID, TeamID: b.Caller.TeamID, Source: o.source, PackageID: o.packageID}
		update := d.AdminGrant
		if command == "revoke-package" {
			update = d.AdminRevoke
		}
		record, err := update(ctx, b, req)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "资源授权 %s/%s · 回执 %s\n", record.Source, record.PackageID, record.ReceiptID)
		return nil
	default:
		request := resourceapi.SuiteBindInput{Capability: o.entry, Action: suiteBindingCommands[command],
			InstallationID: o.installation, ExpectedRevision: o.expected, ExpectedParentRevision: o.parent}
		if request.Action == resource.SuiteTrial {
			request.TrialUntil = time.Now().Add(o.trialFor)
		}
		preview, err := d.PreflightSuiteBind(ctx, b, request)
		if err != nil {
			return err
		}
		if err := confirmSuitePlan(in, out, preview.Change, preview.Confirmation); err != nil {
			return err
		}
		request.Confirmation = preview.Confirmation
		record, err := d.BindSuite(ctx, b, request)
		if err != nil {
			return err
		}
		printSuiteReceipt(out, record)
		return nil
	}
}

func confirmSuitePlan(in io.Reader, out io.Writer, plan resource.SuiteChangePlan, token string) error {
	if len(plan.Reasons) == 0 {
		return nil
	}
	printSuitePlan(out, plan)
	if token == "" {
		return resourceapi.MapError(resource.ErrForbidden)
	}
	fmt.Fprintln(out, "核对以上范围及条款后，请输入「确认」提交。")
	answer, err := bufio.NewReader(io.LimitReader(in, 128)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if strings.TrimSpace(answer) != "确认" {
		return resourceapi.MapError(resource.ErrConfirmationRequired)
	}
	return nil
}

func printSuitePlan(out io.Writer, plan resource.SuiteChangePlan) {
	fmt.Fprintf(out, "空间 %s · 店铺 %s · 品牌 %s · 团队 %s\n", safeText(plan.Scope.WorkspaceID),
		safeText(plan.Scope.StoreID), safeText(plan.Scope.BrandID), safeText(plan.Scope.TeamID))
	fmt.Fprintf(out, "操作 %s · 当前绑定修订 %d · 店铺默认修订 %d\n", safeText(plan.Action), plan.Current.Revision, plan.Parent.Revision)
	if plan.ConfigRevision != "" {
		fmt.Fprintf(out, "目标配置修订 %s\n", safeText(plan.ConfigRevision))
	}
	if !plan.Next.TrialUntil.IsZero() {
		fmt.Fprintf(out, "试行截止 %s\n", plan.Next.TrialUntil.Format(time.RFC3339))
	}
	if plan.Previous != nil {
		p := plan.Previous
		fmt.Fprintf(out, "原版本 %s/%s@%d · 来源 %s\n", p.PublisherID, p.SuiteID, p.Revision, safeText(plan.PreviousSource))
		for _, dep := range plan.PreviousRequires {
			fmt.Fprintf(out, "原依赖 %s %s/%s@%d %s %s\n", dep.Kind, dep.Source, dep.Package, dep.Revision, dep.Entry, dep.SHA256)
		}
		printSuiteConditions(out, "原业务绑定", plan.PreviousBindings)
		printSuiteConditions(out, "原操作权限", plan.PreviousEffects)
	}
	if plan.Target != nil {
		printSuiteDetail(out, plan.Target)
	}
	for _, dep := range plan.Dependencies {
		ref := dep.Ref
		fmt.Fprintf(out, "已校验 %s %s/%s@%d %s SHA-256 %s\n", dep.Entry, ref.Source, ref.PackageID,
			ref.Revision, safeText(ref.RelPath), ref.SHA256)
	}
	labels := map[string]string{
		"entitlement_terms":     "功能、持有及调用条款",
		"publisher_changed":     "发布方变化",
		"source_changed":        "发行来源变化",
		"suite_changed":         "套件标识变化",
		"configuration_changed": "配置修订变化",
		"permissions_changed":   "权限、业务绑定或依赖范围变化",
		"previous_unavailable":  "原版本摘要当前不可读",
	}
	for _, reason := range plan.Reasons {
		fmt.Fprintf(out, "待确认 %s\n", labels[reason])
	}
}

func printSuiteDetail(out io.Writer, detail *resource.SuiteDetail) {
	printSuiteRelease(out, detail.SuiteRelease)
	fmt.Fprintf(out, "套件清单 SHA-256 %s\n包 SHA-256 %s\n", detail.ManifestRef.SHA256, detail.PackageDigest)
	printSuiteConditions(out, "业务绑定", detail.Manifest.Bindings)
	printSuiteConditions(out, "操作权限", detail.Manifest.Effects)
	printSuiteConditions(out, "调用输入", detail.Manifest.Input)
	if detail.Manifest.Output != "" {
		fmt.Fprintf(out, "调用产物 %s\n", safeText(detail.Manifest.Output))
	}
	switch terms := detail.Terms; terms.Status {
	case resource.SuiteTermsPublic:
		fmt.Fprintln(out, "公开套件")
	case resource.SuiteTermsAbsent:
		fmt.Fprintln(out, "当前空间缺少有效功能或持有权益")
	case resource.SuiteTermsHeld:
		fmt.Fprintf(out, "功能 %s · 价目修订 %s · %s %d 最小货币单位\n",
			safeText(terms.Feature), safeText(terms.FeatureRevision), safeText(terms.FeatureCurrency), terms.FeatureMinor)
		fmt.Fprintf(out, "当前空间已持有 · 价目修订 %s · %s 最小货币单位 · 持有单价 %d · 成功调用单价 %d · 调用上限 %d\n",
			safeText(terms.PriceRevision), safeText(terms.Currency), terms.HoldingMinor, terms.CallMinor, terms.CallLimit)
		if !terms.FeatureUntil.IsZero() {
			fmt.Fprintf(out, "功能有效至 %s\n", terms.FeatureUntil.Format(time.RFC3339))
		}
		if !terms.HoldingUntil.IsZero() {
			fmt.Fprintf(out, "持有有效至 %s\n", terms.HoldingUntil.Format(time.RFC3339))
		}
	}
}

func printSuiteConditions(out io.Writer, name string, values []string) {
	for _, value := range values {
		fmt.Fprintf(out, "%s %s\n", name, safeText(value))
	}
}

func printSuiteRelease(out io.Writer, release resource.SuiteRelease) {
	v, ref := release.Version, release.ManifestRef
	fmt.Fprintf(out, "%s/%s@%d · %s · %s/%s@%d · %s\n", v.PublisherID, v.SuiteID, v.Revision, v.Entry,
		ref.Source, ref.PackageID, ref.Revision, release.Access)
}

func printSuiteBinding(out io.Writer, state resource.SuiteBindingState) {
	fmt.Fprintf(out, "%s · 绑定修订 %d · 店铺默认修订 %d\n", state.Capability, state.Revision, state.ParentRevision)
	if state.FormalInstallation != "" {
		label := "正式安装"
		if state.FormalRevoked {
			label = "已撤销的正式安装"
		}
		fmt.Fprintf(out, "%s %s\n", label, state.FormalInstallation)
	}
	if state.TrialInstallation != "" {
		label := "试行安装"
		if state.TrialRevoked {
			label = "已撤销的试行安装"
		}
		fmt.Fprintf(out, "%s %s · 截止 %s\n", label, state.TrialInstallation, state.TrialUntil.Format(time.RFC3339))
	}
}

func printSuiteReceipt(out io.Writer, receipt *resource.SuiteBindingReceipt) {
	fmt.Fprintf(out, "已提交 %s · 回执 %s\n", receipt.Action, receipt.ReceiptID)
	printSuiteBinding(out, receipt.State)
}
