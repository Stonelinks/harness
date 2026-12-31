package cli

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/Stonelinks/harness"
	acp "github.com/coder/acp-go-sdk"
)

func TestProviderForms(t *testing.T) {
	for id, want := range map[string]string{
		harness.Claude:      `{"question_0":"Lime","question_1":"Finch"}`,
		harness.Codex:       `{"question_0":"Lime","question_1":"Finch"}`,
		harness.Kimi:        `{"q0":"Lime","q1":"Finch"}`,
		harness.Antigravity: `{"q1":"3","q2":"2"}`,
	} {
		t.Run(id, func(t *testing.T) {
			raw, err := os.ReadFile("testdata/forms/" + id + ".json") //nolint:gosec // fixed synthetic fixtures
			if err != nil {
				t.Fatal(err)
			}
			var schema acp.ElicitationSchema
			if err := json.Unmarshal(raw, &schema); err != nil {
				t.Fatal(err)
			}
			answer, ok := formAnswer(schema, "Lime", "Finch")
			if !ok {
				t.Fatal("missing options")
			}
			got, err := json.Marshal(answer.Accept.Content)
			if err != nil || string(got) != want {
				t.Fatalf("content %s, %v", got, err)
			}
			if _, ok := formAnswer(schema, "Lime", "Turtle"); ok {
				t.Fatal("answer outside choices")
			}
		})
	}
}
