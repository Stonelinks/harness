package cli

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Stonelinks/harness"
	_ "modernc.org/sqlite" // Register the driver for Antigravity's conversation databases.
)

// Observation is what a CLI's own record says a run used.
type Observation struct {
	Reply  string
	Models []string
	Effort string // empty when not observed
}

// run is what an observer has to go on.
type probeRun struct {
	stdout  string
	workdir string
	started time.Time
	env     []string
	session string // the run's own session ID, when it ran over ACP
}

var observers = map[string]func(probeRun) Observation{
	harness.Claude:      observeClaude,
	harness.Codex:       observeCodex,
	harness.Antigravity: observeAntigravity,
	harness.Kimi:        observeKimi,
}

func homeDir() string {
	home, _ := os.UserHomeDir()
	return home
}

// newestFirst returns the files matching pattern, most recently modified first.
func newestFirst(pattern string) []string {
	files, _ := filepath.Glob(pattern)
	mtime := func(f string) time.Time {
		if info, err := os.Stat(f); err == nil {
			return info.ModTime()
		}
		return time.Time{}
	}
	sort.SliceStable(files, func(i, j int) bool { return mtime(files[i]).After(mtime(files[j])) })
	return files
}

func modifiedBefore(file string, t time.Time) bool {
	info, err := os.Stat(file)
	return err != nil || info.ModTime().Before(t)
}

// observeClaude reads the model from `claude -p --output-format json`.
func observeClaude(run probeRun) Observation {
	var d struct {
		Result     string                     `json:"result"`
		ModelUsage map[string]json.RawMessage `json:"modelUsage"`
	}
	if json.Unmarshal([]byte(run.stdout), &d) != nil {
		return Observation{}
	}
	models := make([]string, 0, len(d.ModelUsage))
	for m := range d.ModelUsage {
		models = append(models, m)
	}
	sort.Strings(models)
	return Observation{Reply: d.Result, Models: models}
}

// observeCodex reads the rollout file of the session that ran in workdir.
func observeCodex(run probeRun) Observation {
	obs := Observation{Reply: run.stdout}
	files := newestFirst(filepath.Join(homeDir(), ".codex", "sessions", "*", "*", "*", "*.jsonl"))
	if len(files) > 30 {
		files = files[:30]
	}
	want, _ := filepath.EvalSymlinks(run.workdir)
	for _, file := range files {
		models, effort, cwd := readRollout(file)
		if cwd == "" {
			continue
		}
		if got, err := filepath.EvalSymlinks(cwd); err == nil && got == want {
			obs.Models, obs.Effort = models, effort
			return obs
		}
	}
	return obs
}

func readRollout(file string) (models []string, effort, cwd string) {
	f, err := os.Open(file) //nolint:gosec // a session file found under the user's home
	if err != nil {
		return nil, "", ""
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		var d struct {
			Type    string `json:"type"`
			Payload struct {
				Cwd    string `json:"cwd"`
				Model  string `json:"model"`
				Effort string `json:"effort"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &d) == nil {
			switch d.Type {
			case "session_meta":
				cwd = d.Payload.Cwd
			case "turn_context":
				models = append(models, d.Payload.Model)
				if d.Payload.Effort != "" {
					effort = d.Payload.Effort
				}
			}
		}
		if err != nil {
			return models, effort, cwd
		}
	}
}

// e.g. "Gemini 3.8 Flash (Low)" or, with no version, "Gemini Neon (High)"; xhigh
// is written "Extra High", or "XHigh" by older CLIs.
var geminiGeneration = regexp.MustCompile(`Gemini ((?:[0-9.]+ )?[A-Za-z]+) \(([A-Za-z ]+)\)`)

// observeAntigravity reads the run's own conversation database. Other agy
// sessions write beside it, so the newest file is not necessarily this run's.
func observeAntigravity(run probeRun) Observation {
	obs := Observation{Reply: run.stdout}
	file := filepath.Join(homeDir(), ".gemini", "antigravity-cli", "conversations", run.session+".db")
	if run.session == "" || modifiedBefore(file, run.started) {
		return obs
	}
	if gens := geminiGeneration.FindAllStringSubmatch(generationMetadata(file), -1); len(gens) > 0 {
		last := gens[len(gens)-1]
		obs.Models = []string{"gemini-" + strings.ToLower(strings.ReplaceAll(last[1], " ", "-"))}
		obs.Effort = strings.Replace(strings.ToLower(last[2]), "extra high", "xhigh", 1)
	}
	return obs
}

func generationMetadata(file string) string {
	db, err := sql.Open("sqlite", "file:"+file+"?mode=ro")
	if err != nil {
		return ""
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query("select data from gen_metadata")
	if err != nil {
		return ""
	}
	defer func() { _ = rows.Close() }()
	var all []string
	for rows.Next() {
		var blob []byte
		if rows.Scan(&blob) == nil && blob != nil {
			all = append(all, string(blob))
		}
	}
	return strings.Join(all, " ")
}

var kimiLLMConfig = regexp.MustCompile(`llm config .*?model=(\S+).*?thinkingEffort=(\w+)`)

// observeKimi reads the session log under the run's KIMI_CODE_HOME.
func observeKimi(run probeRun) Observation {
	obs := Observation{Reply: run.stdout}
	home := filepath.Join(homeDir(), ".kimi-code")
	for _, kv := range run.env {
		if v, ok := strings.CutPrefix(kv, "KIMI_CODE_HOME="); ok && v != "" {
			home = v
		}
	}
	// Kimi files sessions under wd_<directory name>_<hash>; the sessions
	// directory is shared, so match the probe's own unique directory.
	for _, log := range newestFirst(filepath.Join(home, "sessions", "wd_"+filepath.Base(run.workdir)+"_*", "session_*", "logs", "kimi-code.log")) {
		if modifiedBefore(log, run.started) {
			break
		}
		data, err := os.ReadFile(log) //nolint:gosec // a session log found under the Kimi home
		if err != nil {
			continue
		}
		if m := kimiLLMConfig.FindAllStringSubmatch(string(data), -1); len(m) > 0 {
			last := m[len(m)-1]
			obs.Models, obs.Effort = []string{last[1]}, last[2]
			return obs
		}
	}
	return obs
}
