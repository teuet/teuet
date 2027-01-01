package api

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

// waitDefaultTimeout and waitMaxTimeout bound GET /api/v1/l3/wait's long poll (SPEC §7.4): a
// caller's ?timeout= is honored up to the ceiling, never past it, so one slow client cannot
// hold a handler goroutine open indefinitely.
const (
	waitDefaultTimeout = 30 * time.Second
	waitMaxTimeout     = 10 * time.Minute
)

// member is whose status a caller reads.
func member(auth domain.AuthenticatedPrincipal) domain.ID {
	return cmp.Or(auth.Owner, auth.Principal.ID)
}

func (rt router) reads() {
	svc := rt.cfg.Service
	query(rt, "GET /api/v1/views/now", viewerReads, func(r *http.Request, auth domain.AuthenticatedPrincipal) (domain.NowView, error) {
		if r.URL.Query().Get("all") == "true" {
			return svc.NowAll(r.Context(), member(auth))
		}
		return svc.Now(r.Context(), member(auth))
	})
	readView(rt, "GET /api/v1/views/goals", svc.GoalsView)
	query(rt, "GET /api/v1/views/board", viewerReads, func(r *http.Request, auth domain.AuthenticatedPrincipal) (domain.BoardView, error) {
		return svc.BoardView(r.Context(), member(auth))
	})
	query(rt, "GET /api/v1/asks/{id}", planners, func(r *http.Request, _ domain.AuthenticatedPrincipal) (domain.Ask, error) {
		return svc.Ask(r.Context(), domain.ID(r.PathValue("id")))
	})
	readView(rt, "GET /api/v1/views/evolution", svc.EvolutionView)
	query(rt, "GET /api/v1/rules", planners, func(r *http.Request, _ domain.AuthenticatedPrincipal) ([]domain.RuleSummary, error) {
		return svc.Rules(r.Context())
	})
	query(rt, "GET /api/v1/views/dossiers/{id}", viewerReads, func(r *http.Request, auth domain.AuthenticatedPrincipal) (kernel.ItemView, error) {
		view, err := svc.ItemView(r.Context(), auth.Principal, domain.ID(r.PathValue("id")))
		if err != nil {
			return kernel.ItemView{}, err
		}
		if view.Change != nil {
			if auth.Principal.Kind == domain.PrincipalViewer {
				view.Change.PatchRef = ""
				view.Change.PatchURL = ""
			} else if view.Change.PatchRef != "" && cas.IsLocal(rt.cfg.CAS) {
				if signed, err := rt.cfg.CAS.PresignDownload(r.Context(), view.Change.PatchRef, cas.DefaultPresignTTL); err == nil {
					view.Change.PatchURL = signed.URL
				}
			}
		}
		return view, nil
	})
	query(rt, "GET /api/v1/views/dossiers/{id}/status", viewerReads, func(r *http.Request, auth domain.AuthenticatedPrincipal) (*domain.StatusLine, error) {
		return svc.DossierStatus(r.Context(), member(auth), domain.ID(r.PathValue("id")))
	})
	query(rt, "GET /api/v1/views/attention", viewerReads, func(r *http.Request, auth domain.AuthenticatedPrincipal) (domain.AttentionView, error) {
		return svc.AttentionView(r.Context(), auth.Principal, auth.Owner)
	})
	query(rt, "GET /api/v1/views/team", viewerReads, func(r *http.Request, _ domain.AuthenticatedPrincipal) (domain.TeamView, error) {
		q := r.URL.Query()
		window, err := readWindow(q)
		if err != nil {
			return domain.TeamView{}, err
		}
		return svc.TeamView(r.Context(), kernel.TeamFilter{
			MemberID: queryID(q, "member_id"), DossierID: queryID(q, "dossier_id"), Window: window, All: q.Get("all") == "true",
			Cursors: teamCursors(q),
		})
	})
	query(rt, "GET /api/v1/views/decisions", viewerReads, func(r *http.Request, _ domain.AuthenticatedPrincipal) ([]domain.RecordedDecision, error) {
		return svc.Decisions(r.Context(), queryID(r.URL.Query(), "kr_id"))
	})
	query(rt, "GET /api/v1/views/efficiency", viewerReads, func(r *http.Request, _ domain.AuthenticatedPrincipal) (domain.EfficiencyView, error) {
		window, err := readWindow(r.URL.Query())
		if err != nil {
			return domain.EfficiencyView{}, err
		}
		return svc.EfficiencyView(r.Context(), window)
	})
	// GET /api/v1/views/evidence answers the full event/artifact ids a first-screen view's
	// summarized Evidence stands for (live-budget requirement 1): scope selects "goals",
	// "efficiency" or "efficiency:<metric name>"; from/to scope the efficiency computation the
	// same way they scope GET /api/v1/views/efficiency itself.
	query(rt, "GET /api/v1/views/evidence", viewerReads, func(r *http.Request, _ domain.AuthenticatedPrincipal) (domain.Evidence, error) {
		q := r.URL.Query()
		scope := strings.TrimSpace(q.Get("scope"))
		if scope == "" {
			return domain.Evidence{}, invalidQuery("scope")
		}
		window, err := readWindow(q)
		if err != nil {
			return domain.Evidence{}, err
		}
		return svc.ViewEvidence(r.Context(), scope, window)
	})
	query(rt, "GET /api/v1/l3/brief", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal) (domain.L3Brief, error) {
		owner := domain.ID(r.URL.Query().Get("owner"))
		if owner == "" {
			owner = auth.Owner
		}
		return svc.L3Brief(r.Context(), auth.Principal, owner)
	})
	query(rt, "GET /api/v1/l3/journal", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal) (domain.L3Journal, error) {
		owner := domain.ID(r.URL.Query().Get("owner"))
		if owner == "" {
			owner = auth.Owner
		}
		return svc.L3JournalShow(r.Context(), auth.Principal, owner)
	})
	query(rt, "GET /api/v1/known", planners, func(r *http.Request, _ domain.AuthenticatedPrincipal) (domain.KnownPage, error) {
		return svc.KnownShow(r.Context())
	})
	query(rt, "GET /api/v1/recall", planners, func(r *http.Request, _ domain.AuthenticatedPrincipal) (string, error) {
		q := r.URL.Query()
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil {
			return "", fmt.Errorf("%w: recall limit must be a number of bytes", kernel.ErrInvalid)
		}
		return svc.Recall(r.Context(), q["word"], limit)
	})
	query(rt, "GET /api/v1/known/history", planners, func(r *http.Request, _ domain.AuthenticatedPrincipal) ([]domain.KnownVersion, error) {
		return svc.KnownHistory(r.Context())
	})
	query(rt, "GET /api/v1/l3/wait", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal) (domain.WaitInboxResult, error) {
		q := r.URL.Query()
		cursor, err := eventCursor(q.Get("after"))
		if err != nil {
			return domain.WaitInboxResult{}, err
		}
		timeout := waitDefaultTimeout
		if raw := q.Get("timeout"); raw != "" {
			secs, err := strconv.Atoi(raw)
			if err != nil || secs <= 0 {
				return domain.WaitInboxResult{}, invalidQuery("timeout")
			}
			timeout = min(time.Duration(secs)*time.Second, waitMaxTimeout)
		}
		owner := domain.ID(q.Get("owner"))
		if owner == "" {
			owner = auth.Owner
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		result, err := svc.WaitInbox(ctx, auth.Principal, kernel.WaitInboxRequest{
			Owner: owner, Cursor: cursor, DossierID: domain.ID(q.Get("dossier")),
		})
		if err != nil {
			return domain.WaitInboxResult{}, err
		}
		// The token may have been revoked during the wait.
		if _, err := rt.authenticate(r); err != nil {
			return domain.WaitInboxResult{}, err
		}
		return result, nil
	})
	query(rt, "GET /api/v1/actions/{token}", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal) (kernel.ActionResult, error) {
		return svc.ActionResult(r.Context(), auth.Principal, r.PathValue("token"))
	})
	query(rt, "GET /api/v1/events", planners, rt.outbox)
	rt.handle("GET /api/v1/events/stream", viewerReads, rt.stream)
	query(rt, "GET /api/v1/audit", planners, rt.audit)
	rt.handle("GET /api/v1/artifacts/{sha256}", planners, rt.artifact)
	rt.handle("GET /api/v1/dossiers/{id}/commits/{sha256}", planners, rt.commit)
	query(rt, "GET /api/v1/tokens", human, func(r *http.Request, auth domain.AuthenticatedPrincipal) ([]domain.PrincipalToken, error) {
		rows, err := svc.TokensAs(r.Context(), auth.Principal, queryID(r.URL.Query(), "owner"))
		return list(rows), err
	})
	query(rt, "GET /api/v1/invites", planners, func(r *http.Request, auth domain.AuthenticatedPrincipal) ([]domain.PrincipalToken, error) {
		return svc.Invites(r.Context(), auth.Principal)
	})
	query(rt, "GET /api/v1/members", human, func(r *http.Request, _ domain.AuthenticatedPrincipal) ([]domain.TeamMember, error) {
		rows, err := svc.Members(r.Context())
		return list(rows), err
	})
	query(rt, "GET /api/v1/grants", human, func(r *http.Request, _ domain.AuthenticatedPrincipal) ([]domain.AuthorizationGrant, error) {
		rows, err := svc.Grants(r.Context(), queryID(r.URL.Query(), "grantee_id"))
		return list(rows), err
	})
}

type auditPage struct {
	Items      []domain.AuditRow `json:"items"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

func (s *Server) audit(r *http.Request, _ domain.AuthenticatedPrincipal) (auditPage, error) {
	q := r.URL.Query()
	position, limit, err := eventPage(q)
	if err != nil {
		return auditPage{}, err
	}
	limit = min(limit, eventBatch)
	window, err := readWindow(q)
	if err != nil {
		return auditPage{}, err
	}
	after, err := queryRevision(q, "after_rev")
	if err != nil {
		return auditPage{}, err
	}
	through, err := queryRevision(q, "through_rev")
	if err != nil {
		return auditPage{}, err
	}
	filter := store.AuditFilter{
		Window: window, DossierID: queryID(q, "dossier_id"), AfterRev: after, ThroughRev: through,
		Kinds: queryList[domain.EventKind](q, "kinds"), EventIDs: queryList[domain.ID](q, "event_ids"),
		AfterPosition: position, Limit: limit + 1,
	}
	rows, err := s.cfg.Service.Audit(r.Context(), filter)
	if err != nil {
		return auditPage{}, err
	}
	page := auditPage{Items: list(rows)}
	if len(rows) > limit {
		page.Items = rows[:limit]
		page.NextCursor = strconv.FormatInt(rows[limit-1].Position, 10)
	}
	return page, nil
}

// teamCursors collects the "Show more" cursor for each TeamView history list (SPEC §14.1) from
// its own "<list>_cursor" query parameter (e.g. ?decisions_cursor=50), the list names
// kernel.TeamPage* name. A list with no such parameter starts at its most recent row.
func teamCursors(q url.Values) map[string]string {
	names := []string{kernel.TeamPageSteers, kernel.TeamPageDecisions, kernel.TeamPageRelayed}
	cursors := make(map[string]string, len(names))
	for _, name := range names {
		if cursor := q.Get(name + "_cursor"); cursor != "" {
			cursors[name] = cursor
		}
	}
	return cursors
}

func readWindow(q url.Values) (domain.TimeRange, error) {
	var window domain.TimeRange
	for _, bound := range []struct {
		key  string
		dest *time.Time
	}{{"from", &window.From}, {"to", &window.To}} {
		if raw := q.Get(bound.key); raw != "" {
			at, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil {
				return domain.TimeRange{}, invalidQuery(bound.key)
			}
			*bound.dest = at.UTC()
		}
	}
	return window, nil
}

func windowQuery(window domain.TimeRange) url.Values {
	q := make(url.Values)
	if !window.From.IsZero() {
		q.Set("from", window.From.UTC().Format(time.RFC3339Nano))
	}
	if !window.To.IsZero() {
		q.Set("to", window.To.UTC().Format(time.RFC3339Nano))
	}
	return q
}

func queryID(q url.Values, key string) *domain.ID {
	if id := domain.ID(q.Get(key)); id != "" {
		return &id
	}
	return nil
}

func setQueryID(q url.Values, key string, id *domain.ID) {
	if id != nil {
		q.Set(key, string(*id))
	}
}

func queryRevision(q url.Values, key string) (*domain.Revision, error) {
	raw := q.Get(key)
	if raw == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return nil, invalidQuery(key)
	}
	rev := domain.Revision(n)
	return &rev, nil
}

func queryList[T ~string](q url.Values, key string) []T {
	var result []T
	for _, value := range q[key] {
		for part := range strings.SplitSeq(value, ",") {
			if part != "" {
				result = append(result, T(part))
			}
		}
	}
	return result
}
