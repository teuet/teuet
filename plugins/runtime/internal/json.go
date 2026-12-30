package runtimecli

import (
	"encoding/json"
	"math"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

// Spend holds a CLI's reported tokens and cost, either at the top level or in usage.
type Spend struct {
	TotalTokens    *int64   `json:"total_tokens"`
	Input          *int64   `json:"input_tokens"`
	Output         *int64   `json:"output_tokens"`
	CacheRead      *int64   `json:"cache_read_input_tokens"`
	CacheReadShort *int64   `json:"cache_read_tokens"`
	CacheWrite     *int64   `json:"cache_creation_input_tokens"`
	TotalCamel     *int64   `json:"totalTokens"`
	InputCamel     *int64   `json:"inputTokens"`
	OutputCamel    *int64   `json:"outputTokens"`
	ReadCamel      *int64   `json:"cacheReadTokens"`
	WriteCamel     *int64   `json:"cacheWriteTokens"`
	TotalCost      *float64 `json:"total_cost_usd"`
	CostUSD        *float64 `json:"cost_usd"`
	Cost           *float64 `json:"cost"`
}

func (s Spend) parts() domain.TokenParts {
	if s.Input != nil || s.Output != nil || s.CacheRead != nil || s.CacheReadShort != nil || s.CacheWrite != nil {
		read := s.CacheRead
		if read == nil {
			read = s.CacheReadShort
		}
		return domain.TokenParts{Input: s.Input, CacheWrite: s.CacheWrite, CacheRead: read, Output: s.Output}
	}
	return domain.TokenParts{Input: s.InputCamel, CacheWrite: s.WriteCamel, CacheRead: s.ReadCamel, Output: s.OutputCamel}
}

func (s Spend) tokens() *int64 {
	total := sumTokens(s.TotalTokens)
	if total == nil {
		total = sumTokens(s.TotalCamel)
	}
	var parts *int64
	if s.Input != nil || s.Output != nil || s.CacheRead != nil || s.CacheReadShort != nil || s.CacheWrite != nil {
		parts = sumTokens(s.Input, s.Output, s.CacheRead, s.CacheReadShort, s.CacheWrite)
	} else {
		parts = sumTokens(s.InputCamel, s.OutputCamel, s.ReadCamel, s.WriteCamel)
	}
	switch {
	case total == nil:
		return parts
	case parts == nil:
		return total
	case *parts > *total:
		return parts
	default:
		return total
	}
}

func sumTokens(counts ...*int64) *int64 {
	var sum int64
	var reported bool
	for _, count := range counts {
		if count == nil {
			continue
		}
		if *count < 0 || *count > math.MaxInt64-sum {
			return nil
		}
		sum += *count
		reported = true
	}
	if reported {
		return &sum
	}
	return nil
}

// ReportedUsage takes the first reported value for each measurement.
func ReportedUsage(spend ...Spend) plugin.Usage {
	var usage plugin.Usage
	for _, s := range spend {
		if usage.Tokens == nil {
			usage.Tokens = s.tokens()
		}
		if usage.TokenParts == (domain.TokenParts{}) {
			usage.TokenParts = s.parts()
		}
		if usage.Cost == nil {
			for _, cost := range []*float64{s.TotalCost, s.CostUSD, s.Cost} {
				if cost != nil && *cost >= 0 {
					basis := domain.BasisMeasured
					usage.Cost, usage.Basis = cost, &basis
					break
				}
			}
		}
	}
	return usage
}

// ErrorText reads a JSON string, a list of messages, or a structured error.
func ErrorText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var message string
	if json.Unmarshal(raw, &message) == nil {
		return strings.TrimSpace(message)
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return strings.TrimSpace(strings.Join(list, "; "))
	}
	var detail struct {
		Message string          `json:"message"`
		Code    json.RawMessage `json:"code"`
		Status  json.RawMessage `json:"status"`
	}
	if json.Unmarshal(raw, &detail) != nil {
		return ""
	}
	var text strings.Builder
	text.WriteString(detail.Message)
	if code := statusText(detail.Code); code != "" {
		text.WriteString(" code: " + code)
	}
	if status := statusText(detail.Status); status != "" {
		text.WriteString(" status: " + status)
	}
	return strings.TrimSpace(text.String())
}

// ErrorCodes reads classification fields from an error row and its details.
func ErrorCodes(objects ...json.RawMessage) string {
	var codes strings.Builder
	for _, object := range objects {
		var fields map[string]json.RawMessage
		if json.Unmarshal(object, &fields) != nil {
			continue
		}
		for _, key := range []string{"code", "status", "status_code", "http_status", "type", "subtype"} {
			if value := statusText(fields[key]); value != "" {
				codes.WriteString("code: " + value + "\n")
			}
		}
	}
	return codes.String()
}

func statusText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil {
		return number.String()
	}
	return ""
}

// ToolCommand reads a tool input object's string "command" field, returning ""
// when raw is empty, not an object, or "command" is not a string.
func ToolCommand(raw json.RawMessage) string {
	var input struct {
		Command string `json:"command"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &input) != nil {
		return ""
	}
	return input.Command
}
