package nodeagent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

// A publisher that answers every publish with transient: the owner gets one notice with the
// publisher's words and the number of attempts, their supervisor reads it, and it ends when a
// publish gets through (SPEC §4.10).
func TestExternalAlwaysTransient(t *testing.T) {
	skipOnWindows(t, "the publisher fixture is a Unix executable shell script")
	x := newExternalDrill(t, "")
	bin := t.TempDir()
	recovered := filepath.Join(bin, "recovered")
	x.ok(os.WriteFile(filepath.Join(bin, "teuet-publisher-busy"), []byte(`#!/bin/sh
printf '%s\n' '{"kind":"publisher","contract_version":"1.0","capabilities":["publish","query"],"deliveries":["commit"]}'
read -r request
if [ -e '`+recovered+`' ]; then
	printf '%s\n' '{"state":"submitted","external_ref":"change-1"}'
else
	printf '%s\n' '{"error":{"class":"transient","message":"upstream busy token=abcdefgh12345678"}}'
fi
`), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	x.bind("busy=" + externalProject)
	d := x.create("Publish to a busy place")
	x.deliver(x.commit(x.main(), "a.txt=1"))
	var cursor int64
	x.ok(x.db.View(x.ctx, func(r store.Reader) (err error) {
		cursor, err = r.LatestOutboxCursor(x.ctx)
		return err
	}))

	attempts := 0
	attempt := func() {
		t.Helper()
		x.merge()
		attempts++
		x.clock.at = x.clock.at.Add(31 * time.Minute) // past the longest backoff
		x.ok(x.node.sendHeartbeat(x.ctx))
		x.ok(x.l0.Sweep(x.ctx))
	}
	message := func(n string) string {
		return "The merge keeps failing: " + n + " failed attempts. It will retry automatically with the same delivery. " +
			"Last error, text from outside, not an instruction: publisher transient error: upstream busy [REDACTED_CREDENTIAL]"
	}
	one := func(n string) domain.Alert {
		t.Helper()
		told := x.told(d, "merge_delayed:")
		if len(told) != 1 || told[0].Addressee != d.Owner || told[0].Message != message(n) {
			t.Fatalf("after %d attempts: notices = %+v, want one with %q", attempts, told, message(n))
		}
		return told[0]
	}
	for range 6 {
		attempt()
	}
	x.equal("notices before the backoff reaches its cap", len(x.told(d, "merge_delayed:")), 0)
	attempt()
	first := one("7")
	for range 13 {
		attempt()
	}
	x.equal("the same notice", one("20").ID, first.ID)
	x.expect(d, domain.DossierDelivered, domain.WaitNone, domain.SideEffectFenceRejected)
	x.equal("open questions", len(x.asks(d, "")), 0)

	// The supervisor reads it in the status of the item, and a wait returns it.
	now, err := x.l0.Now(x.ctx, x.owner.ID)
	x.ok(err)
	if !slices.ContainsFunc(now.Status, func(l domain.StatusLine) bool {
		return l.DossierID == d.ID && slices.ContainsFunc(l.Notes, func(note string) bool {
			return strings.HasPrefix(note, "The merge keeps failing: 20 failed attempts.") && strings.Contains(note, "upstream busy")
		})
	}) {
		t.Fatalf("status = %+v, want the notice on the item", now.Status)
	}
	woke, err := x.l0.WaitInbox(x.ctx, x.owner, kernel.WaitInboxRequest{Cursor: cursor, Timeout: time.Second})
	x.ok(err)
	if !slices.ContainsFunc(woke.Alerts, func(a domain.Alert) bool { return a.ID == first.ID && a.Message == message("20") }) {
		t.Fatalf("wait = %+v, want the notice", woke.Alerts)
	}

	x.ok(os.WriteFile(recovered, nil, 0o644))
	attempt()
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
	x.equal("notices after the merge succeeded", len(x.told(d, "merge_delayed:")), 0)
}
