package webui_test

import (
	"testing"
)

// TestLiveMessageReplyShownInDetail covers requirement 4 of SPEC §2.7
// (`teuet say`): once the running adapter answers a live message, the Detail pane shows
// the reply as its own line directly beside the message it answers, not merged into it
// and not requiring a separate lookup.
func TestLiveMessageReplyShownInDetail(t *testing.T) {
	t.Parallel()
	f := newDetailFixture()
	p := openDetailPage(t, f, "#/work", 900)
	p.fetchOverride(t, `j.live_messages = [
	  { id: "msg-1", live: true, payload: { note: "Focus on the edge case the ticket missed" } },
	  { id: "msg-2", live: true, payload: { note: "Also check the retry path" }, reply: "Done: added a case for the retry path too." },
	];`)
	p.open("O4.KR2.W8", "")

	p.eq("message count", `document.querySelectorAll('[data-item-panel] .ip-message').length.toString()`, "2")
	p.eq("first message text", `document.querySelector('[data-item-panel] [data-message="msg-1"] .ip-message-text').textContent`,
		"Focus on the edge case the ticket missed")
	p.eq("first message has no reply yet", `String(!!document.querySelector('[data-item-panel] [data-message="msg-1"] .ip-message-reply'))`, "false")

	p.eq("second message text", `document.querySelector('[data-item-panel] [data-message="msg-2"] .ip-message-text').textContent`,
		"Also check the retry path")
	p.eq("second message's reply sits beside it", `document.querySelector('[data-item-panel] [data-reply="msg-2"]').textContent`,
		"Done: added a case for the retry path too.")
}
