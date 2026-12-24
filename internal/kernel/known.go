package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

// KnownMutationRequest adds (optionally replacing an existing entry) or removes an entry on the space's "what holds now" page.
type KnownMutationRequest struct {
	Action          string             `json:"action"`
	ExpectedVersion *int               `json:"expected_version"`
	EntryID         string             `json:"entry_id,omitempty"`
	ReplacesID      string             `json:"replaces_id,omitempty"`
	Text            string             `json:"text,omitempty"`
	Source          domain.KnownSource `json:"source,omitempty"`
	Whose           domain.ID          `json:"whose,omitempty"`
	DossierID       *domain.ID         `json:"dossier_id,omitempty"`
	SourceMsgID     string             `json:"source_msg_id,omitempty"`
	Quote           string             `json:"quote,omitempty"`
	Reason          string             `json:"reason,omitempty"`
}

func loadKnownPage(ctx context.Context, r store.Reader) (domain.KnownPage, error) {
	j, err := r.LatestL3Journal(ctx, domain.KnownMemberID)
	if errors.Is(err, store.ErrNotFound) {
		return domain.KnownPage{Entries: []domain.KnownEntry{}, MaxBytes: domain.KnownMaxBytes}, nil
	}
	if err != nil {
		return domain.KnownPage{}, err
	}
	return domain.KnownPageFromJournal(j)
}

func (s *service) KnownShow(ctx context.Context) (domain.KnownPage, error) {
	return read(ctx, s.cfg.ReadDB, func(r store.Reader) (domain.KnownPage, error) {
		return loadKnownPage(ctx, r)
	})
}

func (s *service) KnownHistory(ctx context.Context) ([]domain.KnownVersion, error) {
	return read(ctx, s.cfg.ReadDB, func(r store.Reader) ([]domain.KnownVersion, error) {
		rows, err := r.L3Journals(ctx, domain.KnownMemberID)
		if err != nil {
			return nil, err
		}
		out := make([]domain.KnownVersion, 0, len(rows))
		for _, j := range rows {
			snap, err := domain.DecodeKnownSnapshot(j.Content)
			if err != nil {
				return nil, err
			}
			out = append(out, domain.KnownVersion{
				Version: j.Version,
				At:      j.CreatedAt,
				Author:  j.CreatedBy,
				Action:  snap.Action,
				EntryID: snap.EntryID,
				Reason:  snap.Reason,
				Diff:    snap.Summary,
			})
		}
		return out, nil
	})
}

func (s *service) KnownMutate(ctx context.Context, actor domain.Principal, req KnownMutationRequest) (domain.KnownPage, error) {
	if !authenticated(actor) || !canPlan(actor) {
		return domain.KnownPage{}, ErrForbidden
	}
	if req.ExpectedVersion == nil || *req.ExpectedVersion < 0 {
		return domain.KnownPage{}, invalid("expected_version is required and must be non-negative")
	}
	req.Action = strings.ToLower(strings.TrimSpace(req.Action))
	req.EntryID = strings.TrimSpace(req.EntryID)
	req.ReplacesID = strings.TrimSpace(req.ReplacesID)
	req.Text = strings.TrimSpace(req.Text)
	req.SourceMsgID = strings.TrimSpace(req.SourceMsgID)
	req.Quote = strings.TrimSpace(req.Quote)
	req.Reason = strings.TrimSpace(req.Reason)

	for _, field := range []struct{ name, val string }{
		{"text", req.Text}, {"quote", req.Quote}, {"reason", req.Reason},
	} {
		if field.val != "" && len(domain.SecretHits("", []byte(field.val))) > 0 {
			return domain.KnownPage{}, invalid(fmt.Sprintf("secret detected in known %s; remove secrets before writing", field.name))
		}
	}

	// Attribution depends only on the request and actor; nothing about the present page is read before the write tx.
	var source domain.KnownSource
	var whose domain.ID
	if req.Action == "add" {
		var err error
		source, whose, err = s.verifyKnownAddAttribution(ctx, actor, req)
		if err != nil {
			return domain.KnownPage{}, err
		}
	}

	return plannerWrite(ctx, s, actor, func(c command) (domain.KnownPage, error) {
		return c.mutateKnown(req, source, whose)
	})
}

func (s *service) verifyKnownAddAttribution(ctx context.Context, actor domain.Principal, req KnownMutationRequest) (domain.KnownSource, domain.ID, error) {
	source := req.Source
	if source != "" && source != domain.KnownSourcePerson && source != domain.KnownSourceSupervisor {
		return "", "", invalid("source must be person or supervisor")
	}
	hasPersonHint := req.Whose != "" || req.SourceMsgID != "" || req.Quote != ""
	if source == "" {
		if actor.Kind == domain.PrincipalHuman || hasPersonHint {
			source = domain.KnownSourcePerson
		} else {
			source = domain.KnownSourceSupervisor
		}
	}
	if source == domain.KnownSourceSupervisor {
		if hasPersonHint {
			return "", "", invalid("supervisor conclusion cannot carry person attribution (--by, --source-msg-id, --quote)")
		}
		if req.DossierID == nil || *req.DossierID == "" {
			return "", "", invalid("supervisor conclusion requires --item naming an existing item")
		}
		return source, "", nil
	}
	whose := req.Whose
	if whose == "" && actor.Kind == domain.PrincipalHuman {
		whose = actor.ID
	}
	if !memberID(whose) {
		return "", "", invalid("person entry requires a valid member id")
	}
	if actor.Kind == domain.PrincipalHuman && actor.ID == whose {
		return source, whose, nil
	}
	if !hasText(req.SourceMsgID) || !hasText(req.Quote) {
		return "", "", invalid(fmt.Sprintf("person entry in the name of %s requires source_msg_id and quote (or write it as a supervisor conclusion)", whose))
	}
	if s.cfg.VerifyMessage == nil {
		return "", "", invalid(fmt.Sprintf("person entry in the name of %s cannot be verified (no message verifier configured; write it as a supervisor conclusion instead)", whose))
	}
	verified, err := s.cfg.VerifyMessage(ctx, whose, req.SourceMsgID, req.Quote, utc(s.clock.Now()))
	if err != nil {
		return "", "", invalid(fmt.Sprintf("person entry in the name of %s failed verification (%v); write it as a supervisor conclusion instead", whose, err))
	}
	if !verified {
		return "", "", invalid(fmt.Sprintf("person entry in the name of %s was not verified; write it as a supervisor conclusion instead", whose))
	}
	return source, whose, nil
}

func (c command) mutateKnown(req KnownMutationRequest, source domain.KnownSource, whose domain.ID) (domain.KnownPage, error) {
	prior, err := c.tx.LatestL3Journal(c.ctx, domain.KnownMemberID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return domain.KnownPage{}, err
	}
	if expected := *req.ExpectedVersion; expected != prior.Version {
		return domain.KnownPage{}, fmt.Errorf("%w: expected known version %d, current version is %d (re-read with `teuet known`)",
			store.ErrConflict, expected, prior.Version)
	}
	priorSnap, err := domain.DecodeKnownSnapshot(prior.Content)
	if err != nil {
		return domain.KnownPage{}, err
	}
	if req.DossierID != nil && *req.DossierID != "" {
		if _, err := c.tx.Dossier(c.ctx, *req.DossierID); err != nil {
			return domain.KnownPage{}, err
		}
	}

	entries := slices.Clone(priorSnap.Entries)
	nextID := priorSnap.NextID
	date := c.at.UTC().Format("2006-01-02")
	var entryID, summary string
	var notifyPerson domain.ID

	removeEntry := func(id string) (domain.KnownEntry, error) {
		if !hasText(req.Reason) {
			return domain.KnownEntry{}, invalid("replacing or removing a known entry requires --reason")
		}
		idx := slices.IndexFunc(entries, func(e domain.KnownEntry) bool { return e.ID == id })
		if idx < 0 {
			return domain.KnownEntry{}, fmt.Errorf("%w: known entry %s", store.ErrNotFound, id)
		}
		old := entries[idx]
		if c.actor.Kind == domain.PrincipalL3 && old.Source == domain.KnownSourcePerson && old.Whose != c.planner.MemberID {
			notifyPerson = old.Whose
		}
		entries = slices.Delete(entries, idx, idx+1)
		return old, nil
	}

	switch req.Action {
	case "add":
		if !hasText(req.Text) {
			return domain.KnownPage{}, invalid("known add requires text")
		}
		if req.ReplacesID != "" {
			if _, err := removeEntry(req.ReplacesID); err != nil {
				return domain.KnownPage{}, err
			}
		}
		nextID++
		entryID = fmt.Sprintf("k%d", nextID)
		if source == domain.KnownSourceSupervisor {
			whose = c.actor.ID
		}
		entry := domain.KnownEntry{
			ID:          entryID,
			Text:        req.Text,
			Source:      source,
			Whose:       whose,
			Date:        date,
			DossierID:   req.DossierID,
			SourceMsgID: req.SourceMsgID,
			Quote:       req.Quote,
		}
		entries = append(entries, entry)
		rendered := domain.RenderKnownEntry(entry)
		if req.ReplacesID != "" {
			summary = fmt.Sprintf("replaced %s with %s", req.ReplacesID, rendered)
		} else {
			summary = fmt.Sprintf("added %s", rendered)
		}

	case "remove":
		if !hasText(req.EntryID) {
			return domain.KnownPage{}, invalid("known remove requires entry id")
		}
		old, err := removeEntry(req.EntryID)
		if err != nil {
			return domain.KnownPage{}, err
		}
		entryID = old.ID
		summary = fmt.Sprintf("removed %s", domain.RenderKnownEntry(old))

	default:
		return domain.KnownPage{}, invalid(fmt.Sprintf("unknown known action %q", req.Action))
	}

	if entries == nil {
		entries = []domain.KnownEntry{}
	}
	nextVersion := prior.Version + 1
	at := c.at
	by := c.actor
	page := domain.KnownPage{
		Version:   nextVersion,
		UpdatedAt: &at,
		UpdatedBy: &by,
		Entries:   entries,
		MaxBytes:  domain.KnownMaxBytes,
	}
	page.Bytes = len(domain.RenderKnown(page))
	if page.Bytes > domain.KnownMaxBytes {
		return domain.KnownPage{}, invalid(fmt.Sprintf("known page is %d bytes (limit %d bytes): remove or shorten something first",
			page.Bytes, domain.KnownMaxBytes))
	}

	snap := domain.KnownSnapshot{
		NextID:  nextID,
		Entries: entries,
		Action:  req.Action,
		EntryID: entryID,
		Reason:  req.Reason,
		Summary: summary,
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return domain.KnownPage{}, err
	}
	h := domain.L3Journal{
		MemberID:  domain.KnownMemberID,
		Version:   nextVersion,
		Content:   string(raw),
		Ready:     true,
		CreatedAt: c.at,
		CreatedBy: c.actor,
	}
	ev := c.event(domain.EventL3JournalSet, domain.EntityL3Journal, domain.KnownMemberID, nil)
	clippedSummary := clipKnownText(summary, knownChangeFieldCap)
	clippedReason := clipKnownText(req.Reason, knownChangeFieldCap)
	ev.Detail.ReasonCode = clippedReason
	if notifyPerson != "" {
		ev.Detail.RelatedIDs = []domain.ID{notifyPerson}
	}
	encodedSummary, _ := json.Marshal(clippedSummary)
	ev.Detail.Changes = []domain.FieldChange{{Field: "known_summary", After: encodedSummary}}
	if err := c.tx.InsertL3Journal(c.ctx, h, ev); err != nil {
		return domain.KnownPage{}, err
	}

	if notifyPerson != "" {
		msg := fmt.Sprintf("Space context updated by %s: %s (reason: %s)", c.actor, clippedSummary, clippedReason)
		pushEntityID := domain.ID(fmt.Sprintf("%s:v%d:%s", domain.KnownMemberID, nextVersion, notifyPerson))
		push := c.event(domain.EventInboxPushRequested, domain.EntityL3Journal, pushEntityID, nil)
		if err := inbox.QueuePush(c.ctx, c.tx, push, domain.InboxP1, msg, notifyPerson); err != nil {
			return domain.KnownPage{}, err
		}
	}
	return page, nil
}
