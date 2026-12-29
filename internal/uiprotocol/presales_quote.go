package uiprotocol

import "time"

const FuncPresalesQuote = "ui.presales.quote"

type PresalesQuoteItem struct {
	SKU  string `json:"sku"`
	Name string `json:"name"`
}

type PresalesQuoteArgs struct {
	baseArgs
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	GoalID                    string `json:"goal_id"`
	GoalRevision              uint64 `json:"goal_revision"`
	DeliveryID                string `json:"delivery_id"`
	SKU                       string `json:"sku"`
}

type PresalesQuoteOut struct {
	Base
	WorkspaceID  string    `json:"workspace_id"`
	GoalID       string    `json:"goal_id"`
	GoalRevision uint64    `json:"goal_revision"`
	DeliveryID   string    `json:"delivery_id"`
	Store        string    `json:"store"`
	Team         string    `json:"team"`
	Brand        string    `json:"brand,omitempty"`
	SKU          string    `json:"sku"`
	Price        string    `json:"price"`
	Source       string    `json:"source"`
	Revision     int       `json:"revision"`
	CollectedAt  time.Time `json:"collected_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	CheckedAt    time.Time `json:"checked_at"`
}
