package cli

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/Stonelinks/harness"
	acp "github.com/coder/acp-go-sdk"
)

// ProbeForms uses only synthetic choices. The prompt lists the options but
// never says which two the callback will pick. No tool permissions are granted.
func ProbeForms(ctx context.Context, res harness.Resolution) ProbeResult {
	start := time.Now()
	finish := func(status, detail string) ProbeResult {
		return ProbeResult{Status: status, Duration: time.Since(start), Detail: detail}
	}
	work, err := os.MkdirTemp("", "harness-forms-")
	if err != nil {
		return finish(Fail, err.Error())
	}
	defer func() { _ = os.RemoveAll(work) }()
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	tool := map[string]string{harness.Claude: "AskUserQuestion", harness.Kimi: "AskUserQuestion", harness.Antigravity: "ask_question", harness.Codex: "request_user_input_async"}[res.Harness]
	if tool == "" {
		return finish(Fail, "no native question tool known for provider")
	}
	prompt := "Use your native " + tool + " tool now, exactly once. Ask a single form with these two questions: Which fruit? options Peach, Mango, Lime, Plum. Which pet? options Hare, Finch, Cat, Dog. Use exactly the given single-word labels, single choice per question. This is a form test. No other tools or actions. When you receive my answers reply with the word PICKS followed by exactly the two selected labels, fruit then pet."
	if res.Harness != harness.Codex {
		prompt += " If you must finish before receiving the answer, reply PENDING and wait for my answers."
	}
	var seed [2]byte
	_, _ = rand.Read(seed[:])
	fruit := []string{"Peach", "Mango", "Lime", "Plum"}[seed[0]%4]
	pet := []string{"Hare", "Finch", "Cat", "Dog"}[seed[1]%4]
	var asked, accepted atomic.Bool
	reply, err := harness.ACPPrompt(ctx, harness.ACPRequest{Harness: res.Harness, Model: res.Model, Effort: res.Effort, Dir: work, Prompt: prompt, RequestElicitation: func(_ context.Context, p acp.CreateElicitationRequest) acp.CreateElicitationResponse {
		if !asked.Swap(true) {
			if response, ok := formAnswer(p.Form.RequestedSchema, fruit, pet); ok {
				accepted.Store(true)
				return response
			}
		}
		return acp.CreateElicitationResponse{Decline: &acp.CreateElicitationDecline{Action: "decline"}}
	}})
	if err != nil {
		return finish(Fail, fmt.Sprintf("%s failed: %v", tool, err))
	}
	if !asked.Load() {
		return finish(Fail, tool+" did not send a form")
	}
	if !accepted.Load() {
		return finish(Fail, tool+" did not offer the expected two choices")
	}
	words := strings.FieldsFunc(strings.ToLower(reply.Text), func(r rune) bool { return !unicode.IsLetter(r) })
	if len(words) < 2 || !slices.Equal(words[len(words)-2:], []string{strings.ToLower(fruit), strings.ToLower(pet)}) {
		return finish(Fail, tool+" reply did not end with the selected labels")
	}
	return finish(Pass, tool+" returned both choices")
}

func formAnswer(schema acp.ElicitationSchema, fruit, pet string) (acp.CreateElicitationResponse, bool) {
	content := make(map[string]acp.ElicitationContentValue)
	var foundFruit, foundPet bool
	for name, property := range schema.Properties {
		if property.String == nil {
			continue
		}
		for _, option := range property.String.OneOf {
			switch option.Title {
			case fruit:
				foundFruit = true
			case pet:
				foundPet = true
			default:
				continue
			}
			content[name] = acp.NewElicitationContentValueString(option.Const)
		}
	}
	if len(content) != 2 || !foundFruit || !foundPet {
		return acp.CreateElicitationResponse{}, false
	}
	return acp.CreateElicitationResponse{Accept: &acp.CreateElicitationAccept{Action: "accept", Content: content}}, true
}
