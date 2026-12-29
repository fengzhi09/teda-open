package l2config

import (
	"teda/internal/goalbook"
)

const (
	goalBoxLiteToken       = "t143-synthetic-token"
	goalBoxLiteModel       = "goal-conversation-fixture"
	goalBoxLiteWorkspaceID = "ws-goal-boxlite-fixture"
)

type goalBoxLiteInput struct {
	Sequence int    `json:"sequence"`
	Amount   int    `json:"amount"`
	Sample   string `json:"sample"`
	Lookup   []int  `json:"lookup,omitempty"`
}

type goalBoxLiteReply struct {
	Sequence  int            `json:"sequence"`
	Amount    int            `json:"amount"`
	Receipt   string         `json:"receipt"`
	AllCount  int            `json:"all_count"`
	AllTotal  int            `json:"all_total"`
	EvenCount int            `json:"even_count"`
	EvenTotal int            `json:"even_total"`
	Count     int            `json:"count"`
	Total     int            `json:"total"`
	Proofs    map[int]string `json:"proofs,omitempty"`
}

type goalBoxLiteContextExpectation struct {
	Goal     goalbook.Goal
	Receipts map[int]goalBoxLiteModelRecord
}

type goalBoxLiteModelRecord struct {
	Input goalBoxLiteInput `json:"input"`
	Reply goalBoxLiteReply `json:"reply"`
}
