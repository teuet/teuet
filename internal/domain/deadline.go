package domain

// MessageRelay attributes a supervisor's write to a verified message from a person (SPEC §7.5).
type MessageRelay struct {
	OnBehalfOf  ID     `json:"on_behalf_of,omitempty"`
	SourceMsgID string `json:"source_msg_id,omitempty"`
	Quote       string `json:"quote,omitempty"`
}

// Any reports whether any relay field was supplied.
func (r MessageRelay) Any() bool {
	return r.OnBehalfOf != "" || r.SourceMsgID != "" || r.Quote != ""
}

// FirstRelay returns the first supplied relay or the zero value.
func FirstRelay(relays []MessageRelay) MessageRelay {
	if len(relays) == 0 {
		return MessageRelay{}
	}
	return relays[0]
}

// GoalFields patches optional planning fields. Nil leaves a field alone and an empty value clears it.
type GoalFields struct {
	MessageRelay
	Owner        *ID              `json:"owner,omitempty"`
	StartsOn     *string          `json:"starts_on,omitempty"`
	DueOn        *string          `json:"due_on,omitempty"`
	Expected     *[]ExpectedPoint `json:"expected,omitempty"` // an empty list clears it
	TargetValue  *string          `json:"target_value,omitempty"`
	CurrentValue *string          `json:"current_value,omitempty"`
	Recheck      *string          `json:"recheck,omitempty"`
	Reason       string           `json:"reason,omitempty"`
}

// Empty reports whether the patch changes no planning field.
func (f GoalFields) Empty() bool {
	return f.Owner == nil && f.StartsOn == nil && f.DueOn == nil && f.Expected == nil && f.TargetValue == nil && f.CurrentValue == nil && f.Recheck == nil
}

// Deadline is calculated by the server from the effective calendar date.
type Deadline struct {
	DueOn   string `json:"due_on"`
	Own     *bool  `json:"own,omitempty"`
	Ahead   bool   `json:"ahead,omitempty"` // the date is still to come
	DueSoon bool   `json:"due_soon,omitempty"`
	Overdue bool   `json:"overdue,omitempty"`
}

// ExpectedPoint is the value a goal should have reached by the end of a calendar date, in the
// goal's own measure; for an objective that is the number of key results met.
type ExpectedPoint struct {
	On    string  `json:"on"`
	Value float64 `json:"value"`
}

// Expected is what a person or their supervisor said a goal should reach by when, and who said it.
type Expected struct {
	Points []ExpectedPoint `json:"points"`
	Setting
}

// GoalPlan compares a goal with its dates and expected values. L0 calculates it on every read; a
// missing part has a reason.
type GoalPlan struct {
	TimeShare  Reading[float64] `json:"time_share"` // 0 to 1 between starts_on and due_on
	Reached    Reading[float64] `json:"reached"`
	Target     Reading[float64] `json:"target"`
	Expected   Reading[float64] `json:"expected"`             // today; the expected member of the goal says who set it
	Difference *float64         `json:"difference,omitempty"` // reached minus expected, when both are known
	Behind     *bool            `json:"behind,omitempty"`     // below a rising course or above a falling one; nil when expired or unknown
}

// FirstGoalFields provides the zero patch for callers that only supply a title.
func FirstGoalFields(fields []GoalFields) GoalFields {
	if len(fields) == 0 {
		return GoalFields{}
	}
	return fields[0]
}
