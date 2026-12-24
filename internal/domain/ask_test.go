package domain

import (
	"os"
	"regexp"
	"testing"
)

// Every topic has its row, so that one L0 opens cannot be forgotten in the rules.
func TestEveryAskTopicHasRules(t *testing.T) {
	source, err := os.ReadFile("ask.go")
	if err != nil {
		t.Fatal(err)
	}
	topics := regexp.MustCompile(`AskTopic = "([a-z0-9_]+)"`).FindAllSubmatch(source, -1)
	if len(topics) == 0 {
		t.Fatal("no topics found")
	}
	for _, match := range topics {
		if _, ok := askRules[AskTopic(match[1])]; !ok {
			t.Errorf("%s has no row in askRules", match[1])
		}
	}
	if got := (Ask{RootCauseKey: "rework_cap"}).Rule(); got != (AskRule{}) {
		t.Errorf("a key without a topic has rules: %+v", got)
	}
}
