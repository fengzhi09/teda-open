package suitemcp

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"teda/internal/feedback"
	"teda/internal/interactionbridge"
	"teda/internal/resourceapi"
)

type handoffRecipient struct {
	ActorID           string `json:"actor_id"`
	ActorVersion      string `json:"actor_version"`
	TokenSHA256       string `json:"token_sha256"`
	MaxRemainingSteps int    `json:"max_remaining_steps"`
	tokenDigest       [32]byte
}

type handoffOffer struct {
	CommandID       string    `json:"command_id"`
	HandlingID      string    `json:"handling_id"`
	EvidenceID      string    `json:"evidence_id"`
	PermissionScope string    `json:"permission_scope"`
	RemainingSteps  *int      `json:"remaining_steps"`
	ExpiresAt       time.Time `json:"expires_at"`
	Gap             string    `json:"gap"`
	Decision        string    `json:"decision"`
}

type handoffResult struct {
	Outcome    string `json:"outcome"`
	EvidenceID string `json:"evidence_id"`
}

type handoffCall struct {
	CommandID string             `json:"command_id"`
	Action    string             `json:"action"`
	Reply     *consultationReply `json:"reply,omitempty"`
}

type consultationReply struct {
	Status string `json:"status"`
	Answer string `json:"answer,omitempty"`
}

type handoffContext struct {
	offer     handoffOffer
	queue     sideTalkRequest
	source    feedback.Handling
	delivery  feedback.Fact
	inherited *feedback.LocalHandoffOffer
	receiver  feedback.Handling
	prefix    string
}

func (g *gatewayAskFeedback) handoffHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	target, recipient := g.handoffRecipient(r.Header.Get("Authorization"))
	if recipient == nil {
		w.Header().Set("WWW-Authenticate", "Bearer")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	var in handoffCall
	if err != nil || resourceapi.StrictDecodeJSON(raw, &in) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	id, err := hex.DecodeString(in.CommandID)
	if err != nil || len(id) != 32 || hex.EncodeToString(id) != in.CommandID {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if (in.Action == "reply") != (in.Reply != nil) || (in.Reply != nil && strings.Contains(in.Reply.Answer, token)) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	out, err := g.processHandoff(r.Context(), target, recipient, in)
	if err != nil {
		code := http.StatusForbidden
		if errors.Is(err, feedback.ErrConflict) {
			code = http.StatusConflict
		}
		w.WriteHeader(code)
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (g *gatewayAskFeedback) handoffRecipient(header string) (askTarget, *handoffRecipient) {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return askTarget{}, nil
	}
	digest := resourceapi.HashToken(token)
	for _, route := range g.binding.Routes {
		if route.Handoff != nil && subtle.ConstantTimeCompare(digest[:], route.Handoff.tokenDigest[:]) == 1 {
			return route.askTarget, route.Handoff
		}
	}
	return askTarget{}, nil
}

func (g *gatewayAskFeedback) processHandoff(ctx context.Context, target askTarget, recipient *handoffRecipient, in handoffCall) (any, error) {
	h, err := g.loadDelivery(ctx, target, recipient, in.CommandID)
	if err != nil {
		return nil, err
	}
	if in.Action == "reply" {
		return g.replyToConsultation(ctx, h, *in.Reply)
	}
	if err := g.loadOffer(&h, recipient, in.CommandID); err != nil {
		if in.Action == "inspect" && errors.Is(err, os.ErrNotExist) {
			return inspectConsultation(h, false), nil
		}
		return nil, err
	}
	event := "handoff-" + in.CommandID
	transfer := feedback.Fact{EventID: event, EvidenceID: h.offer.EvidenceID,
		Transfer: &feedback.Transfer{FromID: h.source.ID, Receiver: h.receiver, LocalOffer: &feedback.LocalHandoffOffer{
			CommandID: in.CommandID, TargetRef: h.delivery.Ask.TargetRef, PermissionScope: g.identity.PermissionScope,
			RemainingSteps: *h.offer.RemainingSteps, OfferDigest: h.offer.digest(),
		}},
	}
	switch in.Action {
	case "inspect":
		return inspectConsultation(h, true), nil
	case "accept":
		return g.recordHandoff(ctx, h, transfer, "accepted")
	case "decline":
		decline := *h.delivery.Ask
		decline.Phase = "denied"
		return g.recordHandoff(ctx, h, feedback.Fact{EventID: event, EvidenceID: h.offer.EvidenceID, Ask: &decline}, "declined")
	case "resolve":
		existing, found, err := feedback.LookupHostFact(ctx, g.identity, event)
		if err != nil || !found || !sameHandoffFact(existing, transfer) {
			return nil, feedback.ErrDenied
		}
		var result handoffResult
		if err := readHandoffJSON(h.prefix+".result.json", &result); err != nil ||
			(result.Outcome != "direct" && result.Outcome != "assisted") || result.EvidenceID == "" {
			return nil, feedback.ErrDenied
		}
		return g.recordHandoff(ctx, h, feedback.Fact{
			EventID: "handoff-result-" + in.CommandID, EvidenceID: result.EvidenceID,
			Disposition: &feedback.Disposition{HandlingID: h.receiver.ID, Outcome: result.Outcome},
		}, result.Outcome)
	default:
		return nil, feedback.ErrDenied
	}
}

func (g *gatewayAskFeedback) verifyCurrentTask(ctx context.Context) error {
	if err := g.verify(ctx); err != nil {
		return err
	}
	_, goal, err := g.authorizer.verifyLive(ctx)
	if err != nil || !g.binding.matchesTask(goal) {
		return feedback.ErrDenied
	}
	return nil
}

func (g *gatewayAskFeedback) loadDelivery(ctx context.Context, target askTarget, recipient *handoffRecipient, command string) (handoffContext, error) {
	if err := g.verifyCurrentTask(ctx); err != nil {
		return handoffContext{}, err
	}
	dir := filepath.Dir(g.path)
	h := handoffContext{prefix: filepath.Join(dir, "side-talk-"+command)}
	if err := readHandoffJSON(h.prefix+".request.json", &h.queue); err != nil ||
		h.queue.Target != target || h.queue.Input.CommandID != command {
		return handoffContext{}, feedback.ErrDenied
	}
	f, found, err := feedback.LookupHostFact(ctx, g.identity, "ask-sent-"+command)
	if err != nil || !found || f.Ask == nil || f.Ask.SourceProof != g.sourceProof || f.Ask.HandlingID != g.binding.HandlingID ||
		f.Ask.CommandID != command || f.Ask.Tool != "ask_"+strings.ToLower(target.Layer) || f.Ask.Phase != "sent" || !f.At.Equal(h.queue.QueuedAt) {
		return handoffContext{}, feedback.ErrDenied
	}
	accepted, found, err := feedback.LookupHostHandling(ctx, g.identity, g.binding.HandlingID)
	if err != nil || !found {
		return handoffContext{}, feedback.ErrDenied
	}
	source := accepted.Handling
	if accepted.Transfer != nil {
		source = &accepted.Transfer.Receiver
	}
	if source == nil || source.UserDecision || source.ActorID == recipient.ActorID ||
		feedback.AskSourceProof(source.ID, source.TaskID, source.ActorID, source.ActorVersion, source.GoalRevision) != g.sourceProof {
		return handoffContext{}, feedback.ErrDenied
	}
	h.delivery, h.source = f, *source
	if accepted.Transfer != nil {
		h.inherited = accepted.Transfer.LocalOffer
	}
	h.receiver = *source
	h.receiver.ID = "received-" + command
	h.receiver.RunID = "handoff-" + command
	h.receiver.Layer = target.Layer
	h.receiver.ActorID, h.receiver.ActorVersion = recipient.ActorID, recipient.ActorVersion
	return h, nil
}

func (g *gatewayAskFeedback) loadOffer(h *handoffContext, recipient *handoffRecipient, command string) error {
	path := h.prefix + ".offer.json"
	if _, err := os.Lstat(path); err != nil {
		return err
	}
	if err := readHandoffJSON(path, &h.offer); err != nil {
		return err
	}
	offer := h.offer
	if offer.CommandID != command || offer.HandlingID != h.source.ID ||
		h.source.Layer >= h.receiver.Layer || offer.PermissionScope != g.identity.PermissionScope || offer.EvidenceID == "" ||
		offer.RemainingSteps == nil || *offer.RemainingSteps < 0 || *offer.RemainingSteps > recipient.MaxRemainingSteps ||
		!offer.ExpiresAt.After(time.Now()) || strings.TrimSpace(offer.Gap) == "" || strings.TrimSpace(offer.Decision) == "" {
		return feedback.ErrDenied
	}
	if inherited := h.inherited; inherited != nil &&
		(inherited.PermissionScope != offer.PermissionScope || *offer.RemainingSteps > inherited.RemainingSteps) {
		return feedback.ErrDenied
	}
	return nil
}

func inspectConsultation(h handoffContext, includesOffer bool) map[string]any {
	out := map[string]any{
		"source": h.source, "question": h.queue.Input, "receiver": h.receiver,
		"delivery_evidence_id": h.delivery.EvidenceID,
	}
	if includesOffer {
		out["offer"] = h.offer
	}
	return out
}

func (g *gatewayAskFeedback) replyToConsultation(ctx context.Context, h handoffContext, reply consultationReply) (any, error) {
	if (reply.Status != "answered" && reply.Status != "declined") ||
		(reply.Status == "answered" && strings.TrimSpace(reply.Answer) == "") ||
		(reply.Status == "declined" && reply.Answer != "") ||
		len(reply.Answer) > 4000 || resourceapi.MatchesAnyTerm([]string{reply.Answer}, extraDisallowedAskTerms) {
		return nil, feedback.ErrDenied
	}
	if err := g.verifyCurrentTask(ctx); err != nil {
		return nil, err
	}
	answer := sideTalkReply{
		Target: h.queue.Target, CommandID: h.queue.Input.CommandID, SeenAt: time.Now().UTC(),
		Status: reply.Status, Answer: reply.Answer,
	}
	raw, err := json.Marshal(answer)
	if err != nil || len(raw) > 8192 {
		return nil, feedback.ErrDenied
	}
	path := h.prefix + ".reply.json"
	replayed := false
	if err := publishSideTalk(path, raw); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		var existing sideTalkReply
		if err := readHandoffJSON(path, &existing); err != nil {
			return nil, err
		}
		answer.SeenAt = existing.SeenAt
		if answer != existing {
			return nil, feedback.ErrConflict
		}
		replayed = true
	}
	phase := reply.Status
	if err := g.record(ctx, resourceapi.AskActivity{
		AskInitiation: resourceapi.AskInitiation{
			Tool: h.delivery.Ask.Tool, WorkspaceID: g.binding.WorkspaceID, From: g.binding.SubjectID,
			TargetRef: h.delivery.Ask.TargetRef, CommandID: answer.CommandID, OccurredAt: answer.SeenAt.UTC(),
		},
		Phase: phase,
	}); err != nil {
		return nil, err
	}
	return map[string]any{"status": reply.Status, "replayed": replayed}, nil
}

func readHandoffJSON(path string, v any) error {
	raw, err := interactionbridge.ReadPrivateRegularFile(path, 16<<10, "本机接手资料")
	if err != nil || resourceapi.StrictDecodeJSON(raw, v) != nil {
		return feedback.ErrDenied
	}
	return nil
}

func (h handoffOffer) digest() string {
	data, _ := json.Marshal(h)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (g *gatewayAskFeedback) recordHandoff(ctx context.Context, h handoffContext, fact feedback.Fact, status string) (any, error) {
	if err := g.verifyCurrentTask(ctx); err != nil {
		return nil, err
	}
	var offer handoffOffer
	if err := readHandoffJSON(h.prefix+".offer.json", &offer); err != nil ||
		offer.digest() != h.offer.digest() || !offer.ExpiresAt.After(time.Now()) {
		return nil, feedback.ErrDenied
	}
	existing, found, err := feedback.LookupHostFact(ctx, g.identity, fact.EventID)
	if err != nil {
		return nil, err
	}
	if !found {
		fact.At = time.Now().UTC()
		if err := feedback.RecordHost(ctx, g.identity, fact); err == nil {
			return map[string]any{"status": status, "replayed": false}, nil
		} else if !errors.Is(err, feedback.ErrConflict) {
			return nil, err
		}
		existing, found, err = feedback.LookupHostFact(ctx, g.identity, fact.EventID)
	}
	if err != nil || !found || !sameHandoffFact(existing, fact) {
		return nil, feedback.ErrConflict
	}
	return map[string]any{"status": status, "replayed": true}, nil
}

func sameHandoffFact(a, b feedback.Fact) bool {
	a.At, b.At = time.Time{}, time.Time{}
	return reflect.DeepEqual(a, b)
}
