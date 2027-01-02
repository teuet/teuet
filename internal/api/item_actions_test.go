package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/kernel"
)

func (w *world) itemActions(as, item string) []string {
	w.t.Helper()
	res := hit(w.h, http.MethodGet, "/api/v1/views/dossiers/"+string(w.ids[item]), w.callers[as].token, "")
	if res.Code != http.StatusOK {
		w.t.Fatalf("read as %s: %d %s", as, res.Code, res.Body)
	}
	var view kernel.ItemView
	if err := json.Unmarshal(res.Body.Bytes(), &view); err != nil {
		w.t.Fatal(err)
	}
	return view.AllowedActions
}

func TestAllowedItemActionsMatchKernel(t *testing.T) {
	seed := newSeed(t)
	for _, as := range []string{owner, deputy, otherMember, spaceOwner} {
		t.Run(as, func(t *testing.T) {
			for _, action := range []string{"approve", "reject", "park", "priority", "cancel", "info"} {
				w := seed.world(t, row{})
				allowed := slices.Contains(w.itemActions(as, "delivered"), action)
				var err error
				switch action {
				case "approve", "reject":
					_, body := w.verdict(as)
					body["decision"] = action
					err = w.post("POST /api/v1/verdicts", as, "", body)
				default:
					payload := map[string]fields{
						"park":     {"park": fields{"text": "hold"}},
						"priority": {"priority": 2},
						"cancel":   {},
						"info":     {"note": "context"},
					}[action]
					body := fields{"kind": "state_mutating", "scope": action, "base_rev": w.rev("delivered"), "payload": payload}
					if action == "info" {
						body["kind"] = "append_only"
						delete(body, "base_rev")
					}
					err = w.post("POST /api/v1/dossiers/{id}/steer", as, w.ids["delivered"], body)
				}
				if allowed != (err == nil) || err != nil && !errors.Is(err, kernel.ErrForbidden) {
					t.Errorf("%s offered = %v, write = %v", action, allowed, err)
				}
			}
		})
	}
	w := seed.world(t, row{})
	if got := w.itemActions(viewer, "delivered"); len(got) != 0 {
		t.Errorf("viewer actions = %v", got)
	}
	if got := w.itemActions(owner, "closed"); !slices.Equal(got, []string{"info"}) {
		t.Errorf("closed actions = %v", got)
	}
}

func TestSpaceOwnerSeesItemActions(t *testing.T) {
	w := newSeed(t).world(t, row{})
	check := func(item string, want ...string) {
		t.Helper()
		if got := w.itemActions(spaceOwner, item); !slices.Equal(got, want) {
			t.Fatalf("%s actions = %v, want %v", item, got, want)
		}
	}
	check("live", "info")
	check("open", "info", "park", "priority", "cancel")
	id, body := steering("park", fields{"park": fields{"text": "hold"}})(w, spaceOwner)
	w.must("POST /api/v1/dossiers/{id}/steer", spaceOwner, id, body)
	check("open", "info", "reactivate", "priority", "cancel")
	id, body = steering("reactivate", fields{})(w, spaceOwner)
	w.must("POST /api/v1/dossiers/{id}/steer", spaceOwner, id, body)
	check("open", "info", "park", "priority", "cancel")
}

func TestFindingActionsMatchKernel(t *testing.T) {
	seed := newSeed(t)
	for _, as := range []string{owner, deputy, otherMember, spaceOwner} {
		for _, closed := range []bool{false, true} {
			for _, action := range []string{"acknowledge", "dismiss"} {
				w := seed.world(t, row{})
				w.finding()
				if closed {
					id, body := steering("cancel", fields{})(w, owner)
					w.must("POST /api/v1/dossiers/{id}/steer", owner, id, body)
				}
				allowed := slices.Contains(w.itemActions(as, "open"), action)
				decision := map[string]string{"acknowledge": "acknowledged", "dismiss": "dismissed"}[action]
				err := w.post("POST /api/v1/findings/{id}/decide", as, w.ids["finding"], fields{"action": decision})
				if allowed != (err == nil) || err != nil && !errors.Is(err, kernel.ErrForbidden) {
					t.Errorf("%s, closed = %v: %s offered = %v, write = %v", as, closed, action, allowed, err)
				}
			}
		}
	}
}
