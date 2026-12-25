package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const (
	commentLimit                  = 3
	commentEvent domain.EventKind = "publication.comments"
)

type commentReport struct {
	Versions  map[domain.ID]string
	Quiet     int
	Truncated bool
}

type commentEntry struct {
	domain.JudgedComment
	Op   domain.Hash
	Hash [32]byte
}

type commentLedger struct {
	Entries map[domain.ID]commentEntry
	Order   []domain.ID
	Report  commentReport
	Answers map[domain.ID]domain.CommentAnswer
}

func readComments(rows []domain.AuditRow, op domain.Hash) commentLedger {
	h := commentLedger{Entries: map[domain.ID]commentEntry{}, Answers: map[domain.ID]domain.CommentAnswer{}}
	for _, row := range rows {
		if row.Kind != commentEvent {
			continue
		}
		for _, field := range row.Detail.Changes {
			switch field.Field {
			case "comment":
				var entry commentEntry
				_ = json.Unmarshal(field.After, &entry)
				if op == "" || entry.Op == op {
					h.Entries[row.EventID] = entry
					h.Order = append(h.Order, row.EventID)
				}
			case "report":
				if row.EntityID == domain.ID(op) {
					h.Report = commentReport{}
					_ = json.Unmarshal(field.After, &h.Report)
				}
			case "judgment":
				var answer domain.CommentAnswer
				_ = json.Unmarshal(field.After, &answer)
				id := domain.ID(answer.ID)
				if entry, ok := h.Entries[id]; ok {
					entry.Decision, entry.Reason, entry.Delivery = answer.Decision, answer.Reason, row.Detail.ArtifactHashes[0]
					h.Entries[id] = entry
					answer.ID = entry.ID
					h.Answers[id] = answer
				}
			}
		}
	}
	return h
}

func commentHistory(ctx context.Context, r store.Reader, id domain.ID, op domain.Hash) (commentLedger, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &id, Kinds: []domain.EventKind{commentEvent}})
	return readComments(rows, op), err
}

func commentField(name string, data any) domain.FieldChange {
	raw, _ := json.Marshal(data)
	return domain.FieldChange{Field: name, After: raw}
}

func (c command) recordComments(d domain.Dossier, se domain.SideEffect, comments []domain.PublicationComment) (commentLedger, error) {
	h, err := commentHistory(c.ctx, c.tx, d.ID, se.OpID)
	if err != nil {
		return h, err
	}
	report := commentReport{Versions: map[domain.ID]string{}, Quiet: min(h.Report.Quiet+1, 2), Truncated: len(comments) > 50}
	for _, comment := range comments[:min(len(comments), 50)] {
		if comment.ID == "" || (comment.Version != "current" && comment.Version != "outdated") {
			continue
		}
		comment.ID, comment.Author = redact(comment.ID), redact(comment.Author)
		// A claim that decides only how the comment is handled. The ID can be an email address.
		comment.Owner, comment.Member = comment.Member != "" && comment.Member == d.Owner, ""
		comment.Path, comment.URL = redact(comment.Path), redact(comment.URL)
		hash := sha256.Sum256([]byte(comment.Text))
		i := slices.IndexFunc(h.Order, func(id domain.ID) bool {
			entry := h.Entries[id]
			return entry.ID == comment.ID && entry.Hash == hash
		})
		if i >= 0 {
			report.Versions[h.Order[i]] = comment.Version
			continue
		}
		comment.Text, comment.Truncated = capBytes(redact(comment.Text), 4096)
		entry := commentEntry{JudgedComment: domain.JudgedComment{PublicationComment: comment}, Op: se.OpID, Hash: hash}
		ev := c.event(commentEvent, domain.EntityDossier, d.ID, &d.ID)
		ev.Detail.Changes = []domain.FieldChange{commentField("comment", entry)}
		if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
			return h, err
		}
		h.Order, h.Entries[ev.EventID] = append(h.Order, ev.EventID), entry
		report.Versions[ev.EventID], report.Quiet = comment.Version, 0
	}
	if report.Quiet != h.Report.Quiet || report.Truncated != h.Report.Truncated || !maps.Equal(report.Versions, h.Report.Versions) {
		ev := c.event(commentEvent, domain.EntitySideEffect, domain.ID(se.OpID), &d.ID)
		ev.Detail.Changes = []domain.FieldChange{commentField("report", report)}
		err = c.tx.AppendEvent(c.ctx, ev)
	}
	h.Report = report
	return h, err
}

func (h commentLedger) reported() (pending map[domain.ID]domain.PublicationComment, answers []domain.CommentAnswer) {
	pending = make(map[domain.ID]domain.PublicationComment)
	judged := map[string]domain.CommentAnswer{}
	for _, answer := range h.Answers {
		judged[answer.ID] = answer
	}
	seen := map[string]bool{}
	for _, id := range slices.Backward(h.Order) {
		entry := h.Entries[id]
		version, reported := h.Report.Versions[id]
		if !reported || seen[entry.ID] {
			continue
		}
		seen[entry.ID] = true
		if answer, ok := judged[entry.ID]; ok {
			answers = append(answers, answer)
		} else {
			entry.Version = version
			pending[id] = entry.PublicationComment
		}
	}
	return pending, answers
}

func (c command) queueCommentReview(d domain.Dossier, se domain.SideEffect, h commentLedger) error {
	pending, _ := h.reported()
	if !externalWanted(d, se) || d.State != domain.DossierDelivered ||
		d.Delivery == nil || d.WaitingOn != domain.WaitExternal || len(pending) == 0 || h.Report.Quiet < 2 {
		return nil
	}
	review, err := dispatch.DeliveryReview(c.ctx, c.tx, d)
	if err != nil || !review.Matches[se.RunID] || !review.Cleared {
		return err
	}
	runs := review.Runs
	count := 0
	for _, run := range runs {
		if run.IntentRev != d.Intent.Rev {
			continue
		}
		if run.EndedAt == nil && (run.Role == domain.RunReviewer || run.Role == domain.RunWorker || run.Role == domain.RunMerge) {
			return nil
		}
		if run.CommentReview() && run.FailoverFrom == nil {
			count++
		}
	}
	key := domain.AboutExternalComments.Key(fmt.Sprintf("%d:limit:", d.Intent.Rev))
	asks, err := c.tx.Asks(c.ctx, &d.ID)
	if err != nil {
		return err
	}
	allowed := count < commentLimit
	for _, ask := range asks {
		if !strings.HasPrefix(ask.RootCauseKey, key) {
			continue
		}
		if ask.AnswerOption != nil && *ask.AnswerOption == "ignore further comments" {
			return nil
		}
		if ask.RootCauseKey == fmt.Sprintf("%s%d:%s", key, count, se.OpID) {
			if ask.AnswerOption == nil || *ask.AnswerOption != "continue" {
				return nil
			}
			allowed = true
		}
	}
	if !allowed {
		return c.openHoldAsk(d, fmt.Sprintf("%s%d:%s", key, count, se.OpID),
			"More unresolved comments arrived. Review one more batch, ignore further comments for this goal revision, or park?",
			"continue", "ignore further comments", "park")
	}
	batch := dispatch.CommentBatch{Op: se.OpID, Delivery: d.Delivery.ArtifactSHA256, Comments: pending}
	return c.enqueueCommentReview(d, batch, nil)
}

func (c command) enqueueCommentReview(d domain.Dossier, batch dispatch.CommentBatch, retry *domain.ID) error {
	raw, _ := json.Marshal(batch)
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	_, err = c.enqueueRun(&d, dispatch.EnqueueRequest{DossierID: d.ID, Role: domain.RunReviewer, Pools: pools,
		TriggerKind: string(domain.TriggerDelivered), BriefOverride: string(raw), FailoverFrom: retry})
	return err
}

func (c command) judgeComments(d domain.Dossier, run domain.Run, r ReviewDisposition) (bool, error) {
	batch, err := dispatch.ReviewComments(c.ctx, c.tx, run)
	if err != nil || batch.Delivery != r.ArtifactSHA256 || !hasText(r.Assessment) || len(r.CommentAnswers) != len(batch.Comments) {
		return false, err
	}
	probes, err := c.tx.ProbeResults(c.ctx, d.ID)
	if err != nil {
		return false, err
	}
	seen := map[domain.ID]bool{}
	adopt, ask, askOwner := false, false, false
	var forAuthor []string // what may reach the author, so it must not quote a comment
	ev := c.event(commentEvent, domain.EntityRun, run.ID, &d.ID)
	ev.Detail.ArtifactHashes = []domain.Hash{batch.Delivery}
	for _, answer := range r.CommentAnswers {
		id := domain.ID(answer.ID)
		comment, ok := batch.Comments[id]
		if !ok || seen[id] || !hasText(answer.Reason) {
			return false, nil
		}
		seen[id] = true
		switch answer.Decision {
		case "adopt":
			adopt = true
		case "ask":
			ask = true
			askOwner = askOwner || comment.Owner
		case "decline", "resolved":
			if answer.Decision == "decline" && comment.Owner || !commentReference(d, batch.Delivery, probes, answer.Reason) {
				return false, nil
			}
		default:
			return false, nil
		}
		answer.Reason, _ = capBytes(redact(answer.Reason), 4096)
		if answer.Decision == "ask" {
			forAuthor = append(forAuthor, answer.Reason)
		}
		ev.Detail.Changes = append(ev.Detail.Changes, commentField("judgment", answer))
	}
	if adopt != (r.Decision == domain.DecisionReject) || adopt && !hasText(r.Correction) {
		return false, nil
	}
	correction, _ := capBytes(redact(r.Correction), 4096)
	if adopt {
		forAuthor = append(forAuthor, correction)
	}
	for _, comment := range batch.Comments {
		if hasText(comment.Text) && slices.ContainsFunc(forAuthor, func(text string) bool { return strings.Contains(text, comment.Text) }) {
			return false, nil
		}
	}
	if adopt {
		ev.Detail.Changes = append(ev.Detail.Changes, commentField("correction", correction))
	}
	if err := c.tx.AppendEvent(c.ctx, ev); err != nil {
		return false, err
	}
	if ask {
		raw, _ := json.Marshal(batch.Comments)
		question := redact(r.Assessment) + "\n" + string(raw)
		addressee, options := "review", []string{"continue", "keep current delivery", "ask owner", "park"}
		if askOwner {
			addressee, options = "owner", []string{"continue", "keep current delivery", "park"}
		}
		return true, c.openHoldAsk(d, domain.AboutExternalComments.Key(fmt.Sprintf("%d:%s:%s:%s", d.Intent.Rev, addressee, run.ID, batch.Op)), question, options...)
	}
	return true, nil
}

func commentReference(d domain.Dossier, delivery domain.Hash, probes []domain.ProbeResult, reason string) bool {
	if _, quote, ok := strings.Cut(reason, "goal:"); ok && hasText(quote) && strings.Contains(d.Intent.Goal, strings.TrimSpace(quote)) {
		return true
	}
	for _, probe := range probes {
		if probe.IntentRev == d.Intent.Rev && probe.DeliverySHA256 == delivery && slices.Contains(strings.Fields(reason), "check:"+string(probe.CheckID)) {
			return true
		}
	}
	return commentFileReference.MatchString(reason)
}

var commentFileReference = regexp.MustCompile(`\b[\w./-]+:[1-9][0-9]*\b`)

// requireCommentTarget refuses an answer that can no longer be carried out, and says why.
func (c command) requireCommentTarget(ask domain.Ask) error {
	d, err := c.tx.Dossier(c.ctx, ask.DossierIDs[0])
	if err != nil {
		return err
	}
	parts := strings.Split(ask.RootCauseKey, ":")
	se, err := c.tx.SideEffect(c.ctx, domain.Hash(parts[4]))
	if err != nil {
		return err
	}
	var why string
	switch {
	case se.State == domain.SideEffectCommitted:
		why = "the external change was merged"
	case se.State == domain.SideEffectFenceRejected:
		why = "the external change was closed"
	case parts[1] != fmt.Sprint(d.Intent.Rev):
		why = "the goal changed after the question was asked"
	case !externalWanted(d, se):
		why = "the item is " + string(d.State)
	case se.State != domain.SideEffectSubmitted:
		why = "the external change is " + string(se.State)
	default:
		return nil
	}
	return fmt.Errorf("%w: the answer can no longer be carried out: %s", store.ErrConflict, why)
}

func (c command) answerCommentAsk(d domain.Dossier, ask domain.Ask, option, reason string) (err error) {
	parts := strings.Split(ask.RootCauseKey, ":")
	switch {
	case option == "park":
		_, err = c.park(d, domain.ParkReason{Kind: domain.ParkSteer, Text: "Parked after external comments"}, domain.EventDetail{ReasonCode: "ask_answered:park"})
	case parts[2] == "limit" && option == "continue":
		se, er := c.tx.SideEffect(c.ctx, domain.Hash(parts[4]))
		if er != nil {
			return er
		}
		history, er := commentHistory(c.ctx, c.tx, d.ID, se.OpID)
		if er != nil {
			return er
		}
		pending, _ := history.reported()
		if err := refuseQuote(reason, pending); err != nil {
			return err
		}
		history.Report.Quiet = 2
		err = c.queueCommentReview(d, se, history)
	case option == "ask owner":
		err = c.openHoldAsk(d, strings.Replace(ask.RootCauseKey, ":review:", ":owner:", 1), ask.Question, "continue", "keep current delivery", "park")
	case option == "continue":
		return c.continueComments(d, domain.ID(parts[3]), reason)
	}
	return err
}

// continueComments sends the item back once, with what the review run wrote about the comments
// it adopted or asked about, never with the comments themselves. The brief has the reason of the
// answer among the words said after the goal.
func (c command) continueComments(d domain.Dossier, run domain.ID, reason string) error {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{commentEvent}})
	if err != nil {
		return err
	}
	i := slices.IndexFunc(rows, func(row domain.AuditRow) bool { return row.EntityID == run })
	if i < 0 || d.State != domain.DossierDelivered || d.Delivery == nil || !slices.Contains(rows[i].Detail.ArtifactHashes, d.Delivery.ArtifactSHA256) {
		return fmt.Errorf("%w: the answer can no longer be carried out: the delivery the comments were judged on is not the current one", store.ErrConflict)
	}
	var correction string
	var parts []string
	for _, field := range rows[i].Detail.Changes {
		var answer domain.CommentAnswer
		switch field.Field {
		case "correction":
			err = json.Unmarshal(field.After, &correction)
		case "judgment":
			if err = json.Unmarshal(field.After, &answer); answer.Decision == "ask" {
				parts = append(parts, "The reviewer asked about a comment: "+answer.Reason)
			}
		}
		if err != nil {
			return err
		}
	}
	if correction != "" {
		parts = slices.Insert(parts, 0, correction)
	}
	answer := "The question about the comments was answered with continue."
	if hasText(reason) {
		review, err := c.tx.Run(c.ctx, run)
		if err != nil {
			return err
		}
		batch, err := dispatch.ReviewComments(c.ctx, c.tx, review)
		if err != nil {
			return err
		}
		if err := refuseQuote(reason, batch.Comments); err != nil {
			return err
		}
		answer += " The reason given with it is among the words said after the goal and decides where it differs from the lines above."
	}
	return c.reworkComments(d, strings.Join(append(parts, answer), "\n"))
}

// refuseQuote keeps the text of outside comments out of a reason, which has authority and reaches the author.
func refuseQuote(reason string, comments map[domain.ID]domain.PublicationComment) error {
	reason = redact(reason) // as the recorded comments are
	for _, comment := range comments {
		if quote := strings.TrimSpace(comment.Text); quote != "" && strings.Contains(reason, quote) {
			return invalid("give the reason in your own words without quoting the external comment")
		}
	}
	return nil
}

func (c command) reworkComments(d domain.Dossier, request string) error {
	rejection := domain.Verdict{Provenance: domain.VerdictAgent, Reason: request}
	d, err := c.applyAcceptance(d, acceptanceDecision{failed: true, rejection: &rejection})
	if err != nil {
		return err
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	_, err = c.tryEnqueue(d, domain.RunWorker, nil, domain.RunFromRework, pools)
	return err
}

func (c command) finishCommentReview(d domain.Dossier, run domain.Run, req RunReceipt) error {
	batch, err := dispatch.ReviewComments(c.ctx, c.tx, run)
	if err != nil {
		return err
	}
	d, err = c.tx.Dossier(c.ctx, d.ID)
	if err != nil {
		return err
	}
	d, err = c.refreshWait(d)
	if err != nil {
		return err
	}
	if req.Outcome == domain.RunFailed && req.ErrorClass == "failure" {
		if run.FailoverFrom == nil {
			return c.enqueueCommentReview(d, batch, &run.ID)
		}
		return c.openHoldAsk(d, domain.AboutExternalComments.Key(fmt.Sprintf("%d:owner:%s:%s", d.Intent.Rev, run.ID, batch.Op)),
			"The reviewer did not finish judging the external comments.", "park", "keep current delivery")
	}
	if req.Outcome == domain.RunSucceeded && req.Review != nil && req.Review.Decision == domain.DecisionReject &&
		!slices.ContainsFunc(req.Review.CommentAnswers, func(a domain.CommentAnswer) bool { return a.Decision == "ask" }) {
		correction, _ := capBytes(redact(req.Review.Correction), 4096)
		return c.reworkComments(d, correction)
	}
	return nil
}
