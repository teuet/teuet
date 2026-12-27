package runtimecli

import (
	"strings"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/plugin"
)

// streamedText joins fragments verbatim within each span of consecutive text
// rows. Progress uses complete lines or chunks of a long unfinished line.
type streamedText struct {
	span, output strings.Builder
	pending      string
}

func (s *streamedText) add(piece string, progress *Progress) error {
	if piece == "" {
		return nil
	}
	appendAnswer(&s.span, piece)
	text := s.pending + piece
	if nl := strings.LastIndexByte(text, '\n'); nl >= 0 {
		for line := range strings.SplitSeq(text[:nl], "\n") {
			if err := textProgress(line, progress); err != nil {
				return err
			}
		}
		text = text[nl+1:]
	}
	const chunkLimit = 160
	for len(text) >= chunkLimit {
		cut := chunkLimit
		for cut < len(text) && cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		if cut == 0 {
			_, cut = utf8.DecodeRuneInString(text)
		}
		if space := strings.LastIndexAny(text[:cut], " \t"); space >= cut/2 {
			cut = space + 1
		}
		if err := textProgress(text[:cut], progress); err != nil {
			return err
		}
		text = text[cut:]
	}
	s.pending = strings.Clone(text)
	return nil
}

func (s *streamedText) flush(progress *Progress) error {
	if err := textProgress(s.pending, progress); err != nil {
		return err
	}
	s.pending = ""
	if span := s.span.String(); span != "" {
		if s.output.Len() > 0 && !strings.HasSuffix(s.output.String(), "\n") && !strings.HasPrefix(span, "\n") {
			s.output.WriteByte('\n')
		}
		appendAnswer(&s.output, span)
		s.span.Reset()
	}
	return nil
}

func textProgress(text string, progress *Progress) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return progress.Row(ProgressText("text", text), nil, nil)
}

func appendAnswer(b *strings.Builder, text string) {
	const limit = 1 << 20
	if b.Len()+len(text) > limit {
		text = plugin.CutMiddle(b.String()+text, limit)
		b.Reset()
	}
	b.WriteString(text)
}
