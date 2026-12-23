package domain

// GoalFields patches optional planning fields. Nil leaves a field alone and an empty value clears it.
type GoalFields struct {
	Owner        *ID     `json:"owner,omitempty"`
	DueOn        *string `json:"due_on,omitempty"`
	TargetValue  *string `json:"target_value,omitempty"`
	CurrentValue *string `json:"current_value,omitempty"`
	Reason       string  `json:"reason,omitempty"`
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
