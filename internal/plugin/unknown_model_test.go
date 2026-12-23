package plugin

import (
	"testing"
	"time"
)

func TestClassifyUnknownModelThreeVendors(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		code int
		msg  string
		want ErrorClass
	}{
		{
			name: "codex / openai model_not_found",
			code: 1,
			msg:  `{"type":"error","error":{"type":"invalid_request_error","code":"model_not_found","message":"The model 'gpt-99' does not exist or you do not have access to it."}}`,
			want: ErrorUnknownModel,
		},
		{
			name: "claude / anthropic selected model issue",
			code: 1,
			msg:  `There's an issue with the selected model (claude-99). It may not exist or you may not have access to it.`,
			want: ErrorUnknownModel,
		},
		{
			name: "claude / anthropic not_found_error",
			code: 1,
			msg:  `{"type":"error","error":{"type":"not_found_error","message":"model: claude-99"}}`,
			want: ErrorUnknownModel,
		},
		{
			name: "agy / gemini models path not found",
			code: 1,
			msg:  `models/gemini-99 is not found for API version v1beta, or is not supported for generateContent.`,
			want: ErrorUnknownModel,
		},
		{
			name: "non-model failure stays failure",
			code: 1,
			msg:  `file not found: main.go`,
			want: ErrorFailure,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyRuntimeError(tc.code, tc.msg, now)
			if got == nil || got.Class != tc.want {
				t.Fatalf("ClassifyRuntimeError(%q) = %+v, want %q", tc.msg, got, tc.want)
			}
		})
	}
}
