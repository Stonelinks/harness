package harness_test

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/Stonelinks/harness"
)

// Run one turn on a machine set up with "harness remote setup". Dir is a path
// on that machine. The example has no output, so go test only compiles it.
func ExampleSSH() {
	choice, err := harness.Embedded().Resolve("codex", "easy")
	if err != nil {
		log.Fatal(err)
	}
	reply, err := harness.ACPPrompt(context.Background(), harness.ACPRequest{
		Via:     harness.SSH{Host: "my-host", Args: []string{"-p", "2222"}, Out: os.Stderr},
		Dir:     "/srv/project",
		Harness: choice.Harness,
		Model:   choice.Model,
		Effort:  choice.Effort,
		Prompt:  "Fix the tests.",
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(reply.Text)
}
