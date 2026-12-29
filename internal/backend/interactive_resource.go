package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"unicode"

	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

type interactivePage struct {
	Version int    `json:"version"`
	Title   string `json:"title"`
	Read    string `json:"read"`
}

func decodeInteractivePage(data []byte) (interactivePage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var page interactivePage
	err := decoder.Decode(&page)
	title := strings.TrimSpace(page.Title)
	return page, err == nil && decoder.Decode(new(json.RawMessage)) == io.EOF &&
		page.Version == 1 && page.Read == "presales.quote" && title == page.Title &&
		len(title) > 0 && len(title) <= 160 && strings.IndexFunc(title, unicode.IsControl) < 0
}

func interactiveQuoteRef(binding resource.InteractivePageBinding, items []uiprotocol.PresalesQuoteItem) *uiprotocol.InteractiveResourceRef {
	if len(items) == 0 || binding.PageSHA256 == "" {
		return nil
	}
	return (*uiprotocol.InteractiveResourceRef)(&binding)
}

func (s *Service) interactiveResource(ctx context.Context, args uiprotocol.InteractiveResourceArgs) (uiprotocol.InteractiveResourceOut, *uiprotocol.Problem) {
	var out uiprotocol.InteractiveResourceOut
	quote, prob := s.presalesQuote(ctx, args.PresalesQuoteArgs)
	if prob != nil {
		return out, prob
	}
	res, err := resource.OpenReadOnly(ctx, s.boardBuiltinsResourceDir())
	if err != nil {
		return out, presalesQuoteUnavailable()
	}
	defer res.Close()
	ref := args.Resource
	caller := resource.Caller{Role: resource.RoleReader, WorkspaceID: quote.WorkspaceID, StoreID: quote.Store, TeamID: quote.Team, BrandID: quote.Brand}
	pageFile, err := res.FetchInteractivePage(ctx, caller, resource.Ref{
		Source: ref.Source, PackageID: ref.PackageID, Revision: ref.Revision, SHA256: ref.SHA256,
	})
	if err != nil {
		return out, suiteTargetProblem(err)
	}
	if ref.PageSHA256 != "" && ref.PageSHA256 != pageFile.SHA256 {
		return out, problem(uiprotocol.CodeConflict, "交互资源修订已变化，报价待核实。", false)
	}
	page, ok := decodeInteractivePage(pageFile.Content)
	if !ok {
		return out, problem(uiprotocol.CodeInvalidArgument, "交互资源声明或只读业务绑定无效。", false)
	}
	return uiprotocol.InteractiveResourceOut{Resource: ref, PageSHA256: pageFile.SHA256, Title: page.Title, Quote: quote}, nil
}
