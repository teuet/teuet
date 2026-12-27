package plugin

import (
	"bytes"
	"context"

	"github.com/teuet/teuet/internal/domain"
)

type checkOutputKey struct{}

// WithCheckOutput observes complete, cleaned lines from the check's command output.
func WithCheckOutput(ctx context.Context, line func(string)) context.Context {
	return context.WithValue(ctx, checkOutputKey{}, line)
}

// Keep incomplete lines per stream so a split credential is cleaned as a whole.
// A line too large to keep is discarded through its next newline.
type checkOutput struct {
	line       func(string)
	pending    []byte
	last       []byte
	overflow   bool
	privateKey bool
}

func (o *checkOutput) write(p []byte) {
	for len(p) > 0 {
		part, rest, complete := bytes.Cut(p, []byte{'\n'})
		p = rest
		o.overflow = o.overflow || len(o.pending)+len(part) > 4096
		if !o.overflow {
			o.pending = append(o.pending, part...)
		}
		if complete {
			o.flush()
		}
	}
	o.emit()
}

func (o *checkOutput) flush() {
	pending, overflow := o.pending, o.overflow
	o.pending, o.overflow = o.pending[:0], false
	if bytes.Contains(pending, []byte("-----BEGIN ")) && domain.PrivateKeyHeader.Match(pending) {
		o.privateKey = true
		o.last = append(o.last[:0], "[REDACTED_KEY]"...)
	}
	if o.privateKey {
		if bytes.Contains(pending, []byte("-----END ")) && bytes.Contains(pending, []byte("PRIVATE KEY-----")) {
			o.privateKey = false
		}
		return
	}
	if pending = bytes.TrimSpace(pending); !overflow && len(pending) > 0 {
		o.last = append(o.last[:0], pending...)
	}
}

func (o *checkOutput) emit() {
	if len(o.last) > 0 {
		clean, _ := scanAndRedactSecrets(o.last)
		line, _ := domain.RedactText(string(clean))
		o.line(line)
		o.last = o.last[:0]
	}
}
