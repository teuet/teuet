package nodeagent

import (
	"strings"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
)

// transcriptCap bounds the node-local tee of one run's adapter event stream (output
// text, tool-call summaries, and errors) before it is uploaded as a log artifact,
// keeping the tail so a reader sees how the run ended even when it never finished
// (SPEC §9.1, §11.3). No new retention rule is added: the log artifact gets the
// existing 30-day log retention class like any other.
const transcriptCap = 256 << 10

// transcriptTruncatedMarker prefixes a transcript whose head was dropped to stay
// within transcriptCap; its length is reserved so the marker plus the kept tail
// never exceeds transcriptCap.
const transcriptTruncatedMarker = "... [transcript truncated; showing tail]\n"

// transcriptTee accumulates a bounded node-local copy of one run's streamed adapter
// events. It is not safe for concurrent use: the node runs one adapter event stream
// at a time per run.
type transcriptTee struct {
	buf       []byte
	truncated bool
}

// writeLine appends one line of streamed text, trimming the oldest bytes once the
// buffer would grow past transcriptCap so the tail is always what survives.
func (t *transcriptTee) writeLine(s string) {
	if s == "" {
		return
	}
	if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	t.buf = append(t.buf, s...)
	limit := transcriptCap
	if t.truncated || len(t.buf) > transcriptCap {
		t.truncated = true
		limit = transcriptCap - len(transcriptTruncatedMarker)
	}
	if limit < 0 {
		limit = 0
	}
	if len(t.buf) > limit {
		t.buf = t.buf[len(t.buf)-limit:]
	}
}

// bytes renders the transcript, prefixed with the truncation marker when the head
// was dropped. The result never exceeds transcriptCap.
func (t *transcriptTee) bytes() []byte {
	if !t.truncated {
		return t.buf
	}
	out := make([]byte, 0, len(transcriptTruncatedMarker)+len(t.buf))
	out = append(out, transcriptTruncatedMarker...)
	out = append(out, t.buf...)
	return out
}

// storeTranscript stages a run's tee as a log artifact for CAS upload, following the
// same scan-then-envelope path every other receipt artifact uses (SPEC §9.5, §11.3).
// An empty tee or a missing CASRoot yields no artifact: the transcript is strictly
// best-effort evidence and must never turn a run's own outcome into a failure. A
// local scan block is treated the same as the patch path does (collectWorkerChange):
// the artifact is simply omitted rather than attached unsafe, and the existing
// CAS-verify safety net still records artifact.scan_blocked for anything that
// reaches a real CAS store unredacted.
func (a *agent) storeTranscript(tee *transcriptTee) (*domain.Artifact, error) {
	if a.cfg.CASRoot == "" || tee == nil {
		return nil, nil
	}
	body := tee.bytes()
	if len(body) == 0 {
		return nil, nil
	}
	scan := a.scanContent
	if scan == nil {
		scan = cas.ScanContent
	}
	sanitized, status := scan(domain.ArtifactLog, body)
	if status == domain.ScanBlocked {
		return nil, nil
	}
	framed, digest := cas.Envelope(domain.ArtifactLog, 1, sanitized)
	if err := stageCASBytes(a.cfg.CASRoot, digest, framed); err != nil {
		return nil, err
	}
	return &domain.Artifact{
		SHA256:         digest,
		Type:           domain.ArtifactLog,
		SchemaVer:      1,
		CASRef:         "cas:sha256:" + string(digest),
		Size:           int64(len(framed)),
		RetentionClass: "log",
		SecretScan:     status,
	}, nil
}
