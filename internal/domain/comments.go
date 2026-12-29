package domain

// PublicationCheckFailure is a lasting check failure reported by the publisher for a commit.
type PublicationCheckFailure struct {
	Name    string `json:"name"`
	Commit  string `json:"commit"`
	Summary string `json:"summary"`
	URL     string `json:"url,omitempty"`
}

// PublicationComment is unresolved input from an external publisher.
type PublicationComment struct {
	ID        string `json:"id"`
	Author    string `json:"author"`
	Member    ID     `json:"member,omitempty"` // the author, as the publisher claims; L0 never stores it
	Owner     bool   `json:"owner,omitempty"`  // set by L0: Member was the item's owner
	Text      string `json:"text"`
	Version   string `json:"version"`
	Path      string `json:"path,omitempty"`
	Line      int    `json:"line,omitempty"`
	URL       string `json:"url,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// CommentAnswer is what an agent decided about one external comment or audit finding, and why.
type CommentAnswer struct {
	ID       string `json:"id"`
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

type JudgedComment struct {
	PublicationComment
	Decision string `json:"decision,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Delivery Hash   `json:"delivery,omitempty"`
}

// Delivered triggers a comment review when it is attached to a reviewer.
func (r Run) CommentReview() bool {
	return r.Role == RunReviewer && r.TriggerKind == string(TriggerDelivered)
}
