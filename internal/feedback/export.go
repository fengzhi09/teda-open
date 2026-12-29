package feedback

import (
	"bytes"
	"context"
	"encoding/csv"
	"sort"
	"strconv"
	"time"
)

var pointHeader = []string{"batch", "day", "bsp_id", "bsp_revision", "industry", "profession", "issue_id", "category", "layer", "owner", "order", "outcome", "score", "evidence", "decision_type", "ask_started", "decision_point", "score_order", "known_on"}
var askHeader = []string{"batch", "issue_id", "layer", "day", "tool", "target_ref", "command_id"}
var updateHeader = []string{"batch", "issue_id", "layer", "known_on", "outcome", "evidence"}
var linkHeader = []string{"batch", "day", "bsp_id", "bsp_revision", "industry", "profession", "owner", "count", "direction"}

type observedHandling struct {
	handling    Handling
	accepted    Fact
	terminal    Fact
	order       int
	decisions   []Fact
	logicalAsks map[[3]string]struct{}
}

type linkGroup struct {
	bsp, revision, industry, profession, owner, direction string
}

type dailyLink struct {
	day string
	linkGroup
}

// Export projects one currently authorized scope into the existing offline CSV input
// formats. These raw inputs need the same private handling as the receipt database.
func (s *Store) Export(ctx context.Context, opts ExportOptions) (CSV, error) {
	if err := s.authorize(ctx, Read); err != nil {
		return CSV{}, err
	}
	if !tokens(opts.Batch) || opts.Location == nil {
		return CSV{}, ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, "SELECT seq,payload FROM receipts ORDER BY seq")
	if err != nil {
		return CSV{}, err
	}
	receipts, err := readRows(rows)
	if err != nil {
		return CSV{}, err
	}
	projected, err := project(ctx, opts, receipts)
	if err != nil {
		return CSV{}, err
	}
	if err := s.authorize(ctx, Read); err != nil {
		return CSV{}, err
	}
	return projected, nil
}

func project(ctx context.Context, opts ExportOptions, receipts []Receipt) (CSV, error) {
	points := [][]string{pointHeader}
	asks := [][]string{askHeader}
	updates := [][]string{updateHeader}
	links := [][]string{linkHeader}
	byID := make(map[string]*observedHandling)
	var handlings []*observedHandling
	register := func(h Handling, f Fact, order int) {
		item := &observedHandling{handling: h, accepted: f, order: order, logicalAsks: make(map[[3]string]struct{})}
		byID[h.ID] = item
		handlings = append(handlings, item)
	}
	var delegates []Fact
	for _, receipt := range receipts {
		if err := ctx.Err(); err != nil {
			return CSV{}, err
		}
		f := receipt.Fact
		switch {
		case f.Handling != nil:
			register(*f.Handling, f, 1)
		case f.Transfer != nil:
			from := byID[f.Transfer.FromID]
			from.terminal = f
			register(f.Transfer.Receiver, f, from.order+1)
		case f.Disposition != nil:
			byID[f.Disposition.HandlingID].terminal = f
		case f.Decision != nil:
			handling := byID[f.Decision.HandlingID]
			handling.decisions = append(handling.decisions, f)
		case f.Delegation != nil:
			delegates = append(delegates, f)
		case f.Ask != nil:
			if row := askRow(opts, byID[f.Ask.HandlingID], f); row != nil {
				asks = append(asks, row)
			}
		}
	}
	catalog := make(map[linkGroup]bool)
	var start, end string
	for _, item := range handlings {
		rows, update := handlingRows(opts, item)
		points = append(points, rows...)
		if update != nil {
			updates = append(updates, update)
		}
		day := rows[0][1]
		if start == "" || day < start {
			start = day
		}
		if day > end {
			end = day
		}
		h := item.handling
		switch h.Layer {
		case "L3":
			catalog[linkGroup{h.BSPID, h.BSPRevision, h.Industry, h.Profession, "", "incoming"}] = true
		case "L2":
			catalog[linkGroup{h.BSPID, h.BSPRevision, h.Industry, h.Profession, owner(h.ActorID, h.ActorVersion), "outgoing"}] = true
		}
	}

	unprojected := 0
	totals := make(map[dailyLink]int)
	for _, f := range delegates {
		d := f.Delegation
		group := linkGroup{d.BSPID, d.BSPRevision, d.Industry, d.Profession, "", "incoming"}
		if d.ToLayer == "L2" {
			group.direction = "outgoing"
			group.owner = owner(d.ToID, d.ActorVersion)
		}
		day := localDate(f.At, opts.Location)
		if !catalog[group] || day < start || day > end {
			unprojected++
			continue
		}
		totals[dailyLink{day, group}]++
	}
	var grouped [][]string
	for key, count := range totals {
		grouped = append(grouped, []string{opts.Batch, key.day, key.bsp, key.revision, key.industry, key.profession, key.owner, strconv.Itoa(count), key.direction})
	}
	sort.Slice(grouped, func(i, j int) bool {
		for k, v := range grouped[i] {
			if v != grouped[j][k] {
				return v < grouped[j][k]
			}
		}
		return false
	})
	links = append(links, grouped...)
	return CSV{Points: encodeCSV(points), Asks: encodeCSV(asks), Updates: encodeCSV(updates), Links: encodeCSV(links), UnprojectedDelegations: unprojected}, nil
}

func askRow(opts ExportOptions, item *observedHandling, f Fact) []string {
	a := f.Ask
	tool := a.Tool
	switch a.Phase {
	case "entry":
		if tool != "teda_ask_user" {
			item.logicalAsks[[3]string{tool, a.TargetRef, a.CommandID}] = struct{}{}
		}
	case "sent":
		if tool == "teda_ask_user" {
			return nil
		}
		tool = "side-talk"
	case "intervention":
		tool = "intervention"
	default:
		return nil
	}
	return []string{opts.Batch, item.handling.IssueID, item.handling.Layer, localDate(f.At, opts.Location), tool, a.TargetRef, a.CommandID}
}

func handlingRows(opts ExportOptions, item *observedHandling) ([][]string, []string) {
	h := item.handling
	accepted := item.accepted
	terminal := item.terminal
	day := localDate(accepted.At, opts.Location)
	outcome, evidence := "open", accepted.EvidenceID
	var update []string
	switch {
	case h.UserDecision:
		outcome = "user_decision"
	case terminal.Transfer != nil:
		outcome, evidence = "transfer", terminal.EvidenceID
	case terminal.Disposition != nil:
		known := localDate(terminal.At, opts.Location)
		if known == day {
			outcome, evidence = terminal.Disposition.Outcome, terminal.EvidenceID
		} else {
			update = []string{opts.Batch, h.IssueID, h.Layer, known, terminal.Disposition.Outcome, terminal.EvidenceID}
		}
	}
	base := []string{opts.Batch, day, h.BSPID, h.BSPRevision, h.Industry, h.Profession, h.IssueID, h.Category, h.Layer,
		owner(h.ActorID, h.ActorVersion), strconv.Itoa(item.order), outcome}
	askCount := strconv.Itoa(len(item.logicalAsks))
	if len(item.decisions) == 0 {
		score := ""
		if !scored(h.Layer) || h.UserDecision {
			score = "NA"
		}
		return [][]string{append(base, score, evidence, "", askCount, "", "", "")}, update
	}
	rows := make([][]string, 0, len(item.decisions))
	for _, f := range item.decisions {
		score := ""
		d := f.Decision
		if d.Score != nil {
			score = strconv.FormatFloat(*d.Score, 'g', -1, 64)
		}
		row := append([]string(nil), base...)
		rows = append(rows, append(row, score, evidence, d.Type, askCount, d.PointID, strconv.Itoa(d.Order), localDate(f.At, opts.Location)))
	}
	return rows, update
}

func owner(id, version string) string {
	return strconv.Itoa(len(id)) + ":" + id + "@" + version
}

func localDate(t time.Time, location *time.Location) string {
	return t.In(location).Format(time.DateOnly)
}

func encodeCSV(rows [][]string) []byte {
	var buffer bytes.Buffer
	// bytes.Buffer always accepts writes.
	_ = csv.NewWriter(&buffer).WriteAll(rows)
	return buffer.Bytes()
}
