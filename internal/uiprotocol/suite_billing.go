package uiprotocol

const FuncSuiteBillingGet = "ui.suite.billing.get"

type SuiteBillingGetArgs struct {
	baseArgs
	GoalID       string `json:"goal_id"`
	InvocationID string `json:"invocation_id"`
}

type SuiteBillingLineOut struct {
	At        string `json:"at"`
	Kind      string `json:"kind"`
	Reference string `json:"reference"`
	Minor     string `json:"minor"`
	Evidence  string `json:"evidence,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type SuiteBillingBasisOut struct {
	At            string `json:"at"`
	Kind          string `json:"kind"`
	Feature       string `json:"feature"`
	PriceRevision string `json:"price_revision"`
	Currency      string `json:"currency"`
	Minor         string `json:"minor"`
}

type SuiteBillingGetOut struct {
	Base
	GoalID        string                 `json:"goal_id"`
	InvocationID  string                 `json:"invocation_id"`
	ReceiptID     string                 `json:"receipt_id"`
	Status        string                 `json:"status"`
	PublisherID   string                 `json:"publisher_id"`
	SuiteID       string                 `json:"suite_id"`
	SuiteRevision int                    `json:"suite_revision"`
	Entry         string                 `json:"entry"`
	PriceRevision string                 `json:"price_revision"`
	Currency      string                 `json:"currency"`
	OriginalMinor string                 `json:"original_minor"`
	NetMinor      string                 `json:"net_minor"`
	Revision      uint64                 `json:"revision"`
	Lines         []SuiteBillingLineOut  `json:"lines"`
	Basis         []SuiteBillingBasisOut `json:"basis,omitempty"`
}
