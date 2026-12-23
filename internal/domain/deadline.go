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
	Owner        *ID     `json:"owner,omitempty"`
	DueOn        *string `json:"due_on,omitempty"`
	TargetValue  *string `json:"target_value,omitempty"`
	CurrentValue *string `json:"current_value,omitempty"`
	Recheck      *string `json:"recheck,omitempty"`
	Reason       string  `json:"reason,omitempty"`
}

// Empty reports whether the patch changes no planning field.
func (f GoalFields) Empty() bool {
	return f.Owner == nil && f.DueOn == nil && f.TargetValue == nil && f.CurrentValue == nil && f.Recheck == nil
}

// Deadline is calculated by the server from the effective calendar date.
type Deadline struct {
	DueOn   string `json:"due_on"`
	Own     *bool  `json:"own,omitempty"`
	DueSoon bool   `json:"due_soon,omitempty"`
	Overdue bool   `json:"overdue,omitempty"`
}

// FirstGoalFields provides the zero patch for callers that only supply a title.
func FirstGoalFields(fields []GoalFields) GoalFields {
	if len(fields) == 0 {
		return GoalFields{}
	}
	return fields[0]
}
