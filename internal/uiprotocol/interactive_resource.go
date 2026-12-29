package uiprotocol

const FuncInteractiveResource = "ui.resource.interactive"

type InteractiveResourceRef struct {
	Source     string `json:"source"`
	PackageID  string `json:"package_id"`
	Revision   int    `json:"revision"`
	SHA256     string `json:"sha256"`
	PageSHA256 string `json:"page_sha256,omitempty"`
}

type InteractiveResourceArgs struct {
	PresalesQuoteArgs
	Resource InteractiveResourceRef `json:"resource"`
}

type InteractiveResourceOut struct {
	Base
	Resource   InteractiveResourceRef `json:"resource"`
	PageSHA256 string                 `json:"page_sha256"`
	Title      string                 `json:"title"`
	Quote      PresalesQuoteOut       `json:"quote"`
}
