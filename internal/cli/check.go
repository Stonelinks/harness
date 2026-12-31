package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // the probe only needs a hash a shell can compute, not a secure one
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/Stonelinks/harness"
)

// Probe statuses.
const (
	Pass       = "PASS"
	Fail       = "FAIL"
	Unverified = "UNVERIFIED" // the reply was right, but the model or effort could not be verified
)

// ProbeResult is the outcome of one Probe.
type ProbeResult struct {
	Status   string
	Duration time.Duration
	Observed Observation
	Detail   string
}

const probeTimeout = 10 * time.Minute

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// lastLine is the last non-blank-trimmed line of a CLI's stderr.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// capture runs a command to completion with no stdin and returns its stdout,
// exit code and a one-line error.
func capture(ctx context.Context, c *Cmd) (stdout string, code int, errText string) {
	stdout, code, errText = captureOutput(ctx, c)
	return stdout, code, lastLine(errText)
}

// Model warnings can precede other diagnostics on stderr.
func captureOutput(ctx context.Context, c *Cmd) (stdout string, code int, errText string) {
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...) //nolint:gosec // running the caller's command is the point
	cmd.Env, cmd.Dir, cmd.Stdout, cmd.Stderr = c.Env, c.Dir, &out, &errOut
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", -1, "timeout"
	}
	code, runErr := harness.ExitCode(err)
	errText = errOut.String()
	if runErr != nil && strings.TrimSpace(errText) == "" {
		errText = runErr.Error()
	}
	return out.String(), code, errText
}

// Probe makes the harness prove it can run a shell command at this model and
// effort: the model must hash a random nonce with shell tools, and the model
// and effort are read back from the CLI's own record of the run, never from
// what was asked for.
func Probe(ctx context.Context, res harness.Resolution) ProbeResult {
	start := time.Now()
	fail := func(err error) ProbeResult {
		return ProbeResult{Status: Fail, Duration: time.Since(start), Detail: err.Error()}
	}
	observe, ok := observers[res.Harness]
	if !ok {
		return fail(fmt.Errorf("no local runner for %s", res.Harness))
	}
	nonce := randomHex(6)
	sum := sha1.Sum([]byte(nonce)) //nolint:gosec // see the import
	want := hex.EncodeToString(sum[:])[:8]
	hasher := "shasum"
	if runtime.GOOS == "linux" { // a bare Linux has coreutils but not perl's shasum
		hasher = "sha1sum"
	}
	shell := fmt.Sprintf("printf %%s %s | %s | cut -c1-8", nonce, hasher)
	prompt := "Use your shell tool to run exactly: " + shell + "\n" +
		"Then reply with only the 8 characters it printed, nothing else."
	workdir, err := os.MkdirTemp("", "harness-check-")
	if err != nil {
		return fail(err)
	}
	defer func() { _ = os.RemoveAll(workdir) }()
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	run := probeRun{workdir: workdir, started: start.Add(-time.Second)}
	var code int
	var errText string
	if res.Harness == harness.Antigravity {
		// Org policy can make agy ask before every command, even in -p; answer
		// over ACP and allow only the probe's own command.
		reply, err := ACPPrompt(ctx, harness.ACPRequest{
			Harness: harness.Antigravity, Dir: workdir, Model: res.Model, Prompt: prompt,
			Approve: func(command string) bool { return command == shell },
		})
		run.stdout, run.session = reply.Text, reply.Session
		if err != nil {
			code, errText = 1, err.Error()
		}
	} else {
		c, err := Command(res, harness.Options{Prompt: prompt, Probe: true})
		if err != nil {
			return fail(err)
		}
		defer c.Cleanup()
		c.Dir, run.env = workdir, c.Env
		run.stdout, code, errText = captureOutput(ctx, c)
		if code != 0 {
			errText = lastLine(errText)
		}
	}
	obs := observe(run)
	status, detail := verdict(res, want, obs, code, errText)
	return ProbeResult{Status: status, Duration: time.Since(start), Observed: obs, Detail: detail}
}

var geminiVersion = regexp.MustCompile(`^gemini-[0-9.]+-`)

// verdict judges a probe from the expected hash and what was observed.
func verdict(res harness.Resolution, want string, obs Observation, code int, errText string) (status, detail string) {
	if !strings.Contains(obs.Reply, want) {
		if code == 0 {
			return Fail, "reply lacks the shell output (tool not run?)"
		}
		if errText == "" {
			errText = fmt.Sprintf("exit %d", code)
		}
		return Fail, errText[:min(len(errText), 160)]
	}
	var models []string
	for _, m := range obs.Models {
		if m != "" {
			models = append(models, m)
		}
	}
	modelOK := res.Model == ""
	for _, m := range models {
		if strings.HasPrefix(res.Model, m) {
			modelOK = true
		}
	}
	effortOK := res.Effort == "" || obs.Effort == res.Effort
	switch res.Harness {
	case harness.Kimi: // fixed model: any observed model will do
		modelOK = len(models) > 0
	case harness.Antigravity: // effort is the model-id suffix, e.g. gemini-4-neon-xhigh
		// agy records some models without the version their id has: "Gemini Neon"
		// for gemini-4-neon-xhigh.
		unversioned := geminiVersion.ReplaceAllString(res.Model, "gemini-")
		for _, m := range models {
			modelOK = modelOK || strings.HasPrefix(unversioned, m+"-")
		}
		if res.Model != "" {
			effortOK = obs.Effort != "" && strings.HasSuffix(res.Model, "-"+obs.Effort)
		}
	}
	switch {
	case len(models) > 0 && !modelOK:
		return Fail, fmt.Sprintf("ran on %s", strings.Join(models, ","))
	case obs.Effort != "" && !effortOK:
		return Fail, "ran at effort " + obs.Effort
	case res.Harness == harness.Claude && strings.Contains(errText, "[claude-code:unrecognized_model]"):
		return Unverified, "Claude Code did not recognize the model. Update Claude Code or choose a supported model."
	case len(models) == 0, res.Effort != "" && obs.Effort == "", res.Harness == harness.Antigravity && obs.Effort == "":
		return Unverified, "reply ok; model/effort not observed"
	}
	return Pass, ""
}
