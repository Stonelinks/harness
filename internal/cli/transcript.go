package cli

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/store"
	"google.golang.org/protobuf/encoding/protowire"
)

type transcript []*pb.Event

func (t *transcript) add(role, body string) {
	if body != "" {
		*t = append(*t, &pb.Event{Role: role, Body: body})
	}
}

type object = map[string]any

func obj(v any) object { m, _ := v.(map[string]any); return m }
func str(v any) string { s, _ := v.(string); return s }
func jsonText(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}
func (t *transcript) content(role string, v any) {
	if role != "user" && role != "assistant" && role != "tool result" {
		return
	}
	if s, ok := v.(string); ok {
		t.add(role, s)
		return
	}
	blocks, _ := v.([]any)
	for _, block := range blocks {
		b := obj(block)
		switch b["type"] {
		case "text", "input_text", "output_text":
			t.add(role, str(b["text"]))
		case "tool_use":
			t.add("tool call", str(b["name"])+" "+jsonText(b["input"]))
		case "tool_result":
			t.content("tool result", b["content"])
		}
	}
}

func jsonTranscript(path, provider string) (transcript, []*pb.TraceEvent, error) {
	f, err := os.Open(path) //nolint:gosec // native transcript discovered under the provider session directory
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	reader := bufio.NewReader(f)
	var t transcript
	var raw []*pb.TraceEvent
	for seq := int64(0); ; seq++ {
		line, err := reader.ReadBytes('\n')
		end := errors.Is(err, io.EOF)
		if end && len(line) == 0 {
			return t, raw, nil
		}
		if err != nil && !end {
			return nil, nil, err
		}
		var x object
		if err = json.Unmarshal(line, &x); err != nil {
			if end { // still being appended by the provider
				return t, raw, nil
			}
			return nil, nil, err
		}
		raw = append(raw, &pb.TraceEvent{Seq: seq, Payload: line})
		m := obj(x["message"])
		p := obj(x["payload"])
		switch provider {
		case harness.Claude:
			if (x["type"] == "assistant" || x["type"] == "user") && x["isMeta"] != true {
				t.content(str(m["role"]), m["content"])
			}
		case harness.Kimi:
			if x["type"] == "context.append_message" && m["role"] == "user" && obj(m["origin"])["kind"] == "user" {
				t.content("user", m["content"])
			}
			e := obj(x["event"])
			switch e["type"] {
			case "content.part":
				part := obj(e["part"])
				if part["type"] == "text" {
					t.add("assistant", str(part["text"]))
				}
			case "tool.call":
				t.add("tool call", str(e["name"])+" "+jsonText(e["args"]))
			case "tool.result":
				t.add("tool result", jsonText(obj(e["result"])["output"]))
			}
		case harness.Codex:
			if x["type"] == "response_item" {
				switch p["type"] {
				case "message":
					// Recent Codex rollouts describe workspace instructions and environment
					// as user messages before the user's first input.
					kinds, _ := obj(p["internal_chat_message_metadata_passthrough"])["content_item_kinds"].([]any)
					blocks, _ := p["content"].([]any)
					if len(t) == 0 && p["role"] == "user" && len(kinds) == len(blocks) && len(kinds) > 0 {
						for i, kind := range kinds {
							if kind != "agents_md.instructions" && kind != "environments.environment_context" {
								t.content("user", blocks[i:i+1])
							}
						}
						continue
					}
					if p["channel"] != "analysis" {
						t.content(str(p["role"]), p["content"])
					}
				case "function_call":
					t.add("tool call", str(p["name"])+" "+jsonText(p["arguments"]))
				case "custom_tool_call":
					t.add("tool call", str(p["name"])+" "+jsonText(p["input"]))
				case "function_call_output", "custom_tool_call_output":
					t.add("tool result", jsonText(p["output"]))
				}
			}
		}
	}
}

// Antigravity stores its steps as CortexStep protobufs in SQLite. Project only
// known visible fields into turns; preserve the whole payload in trace_events.
func protoFields(data []byte, want protowire.Number) [][]byte {
	var out [][]byte
	for len(data) > 0 {
		n, typ, k := protowire.ConsumeTag(data)
		if k < 0 {
			break
		}
		data = data[k:]
		size := protowire.ConsumeFieldValue(n, typ, data)
		if size < 0 {
			break
		}
		if n == want && typ == protowire.BytesType {
			v, _ := protowire.ConsumeBytes(data)
			out = append(out, v)
		}
		data = data[size:]
	}
	return out
}
func field(data []byte, n protowire.Number) string {
	for _, v := range protoFields(data, n) {
		return string(v)
	}
	return ""
}
func agyTranscript(path string) (transcript, []*pb.TraceEvent, error) {
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query("SELECT idx,step_payload FROM steps ORDER BY idx")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var t transcript
	var raw []*pb.TraceEvent
	for rows.Next() {
		var seq int64
		var b []byte
		if err = rows.Scan(&seq, &b); err != nil {
			return nil, nil, err
		}
		raw = append(raw, &pb.TraceEvent{Seq: seq, Payload: b})
		for _, v := range protoFields(b, 19) {
			t.add("user", field(v, 2))
		}
		for _, v := range protoFields(b, 20) {
			t.add("assistant", field(v, 1))
			for _, call := range protoFields(v, 7) {
				t.add("tool call", field(call, 2)+" "+field(call, 3))
			}
		}
		for _, v := range protoFields(b, 47) {
			t.add("tool result", field(v, 3))
		}
		for _, v := range protoFields(b, 28) {
			for _, out := range protoFields(v, 21) {
				t.add("tool result", field(out, 1))
			}
		}
		for _, v := range protoFields(b, 140) {
			t.add("tool result", field([]byte(field(v, 2)), 1))
		}
	}
	return t, raw, rows.Err()
}

func readTranscript(path, provider string) (transcript, []*pb.TraceEvent, error) {
	if provider == harness.Antigravity {
		return agyTranscript(path)
	}
	return jsonTranscript(path, provider)
}

func (r *sessionLaunch) capture(db *sql.DB, root string) error {
	path := r.Path
	if path == "" {
		var err error
		path, err = nativePath(root, r.Provider, r.Native)
		if err != nil || path == "" {
			return err
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	modified := info.ModTime()
	if r.Provider == harness.Antigravity {
		if wal, err := os.Stat(path + "-wal"); err == nil && wal.ModTime().After(modified) {
			modified = wal.ModTime()
		}
	}
	if r.Provider == harness.Kimi && r.TitleSource != titleExplicit {
		if title := kimiTitle(path, r.Native); title != "" && title != r.sidecarTitle {
			r.sidecarTitle, r.readAt = title, time.Time{}
		}
	}
	if modified.Equal(r.readAt) {
		return nil
	}
	events, raw, err := readTranscript(path, r.Provider)
	if err != nil {
		return err
	}
	if r.resumed && r.firstSeq == 0 && r.skipNative == 0 {
		// Versions before passive capture began the indexed slice at this marker.
		marker := "[Harness session " + r.Id + "]\nHarness saves this conversation to its dedicated Hindsight bank automatically."
		for i, e := range events {
			if e.Role == "user" && strings.HasPrefix(e.Body, marker) {
				if _, task, ok := strings.Cut(e.Body, "\n--- User task ---\n"); ok {
					events = events[i:]
					events[0].Body = task
					break
				}
			}
		}
	}
	if int64(len(events)) < r.skipNative {
		return errors.New("native transcript shorter than at resume")
	}
	local := events[r.skipNative:]
	next, start, offset := r.saved.changes(local, raw, r.sidecarTitle)
	if next == r.saved && r.callback == nil && path == r.Path {
		r.readAt = modified
		return nil
	}
	if err := r.save(db, path, local, raw, start, offset); err != nil {
		return err
	}
	r.saved = next
	if r.callback != nil {
		if err := r.sendChanges(path, events, raw); err != nil {
			return err
		}
	}
	r.Path, r.readAt = path, modified
	return nil
}

func (r *sessionLaunch) save(db *sql.DB, path string, events transcript, raw []*pb.TraceEvent, start, offset int) error {
	// A failed callback can require a full replay even when local history is current.
	source := path
	if source == "" {
		source = "acp"
	}
	for _, e := range raw {
		e.Session, e.Source = r.Id, source
	}
	for seq, e := range events {
		e.Session, e.Seq = r.Id, r.firstSeq+int64(seq)
	}
	ctx := context.Background()
	tx, err := beginHistoryTx(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	queries := store.New(tx)
	if r.callback != nil {
		// A provider can truncate a file while rewriting it. Retry the next
		// read without changing either copy of the last complete transcript.
		last := int64(-1)
		if len(raw) != 0 {
			last = raw[len(raw)-1].Seq
		}
		short, err := queries.NativeTruncated(ctx, store.NativeTruncatedParams{
			Session: r.Id, EventCount: int64(len(events)), Source: path, LastTrace: last,
		})
		if err != nil {
			return err
		}
		if short != 0 {
			return errors.New("native transcript shorter than the last recorded snapshot")
		}
	}
	changed := path != r.Path
	if changed {
		if err := queries.SetSessionTranscript(ctx, &pb.Session{Id: r.Id, Native: r.Native, Path: path}); err != nil {
			return err
		}
	}
	for _, e := range raw[offset:] {
		if err := queries.SaveTraceEvent(ctx, e); err != nil {
			return err
		}
	}
	for _, e := range events[start:] {
		if e.Body == "" {
			continue
		}
		n, err := queries.SaveEvent(ctx, e)
		if err != nil {
			return err
		}
		changed = changed || n > 0
	}
	if changed {
		if r.TitleSource != titleExplicit {
			title, err := queries.FirstUserMessage(ctx, r.Id)
			if err != nil {
				return err
			}
			if title != "" {
				if err := queries.SetFallbackTitle(ctx, &pb.Session{Id: r.Id, Title: shortTitle(title)}); err != nil {
					return err
				}
			}
		}
		if err = queries.TouchSession(ctx, &pb.Session{Id: r.Id, Updated: time.Now().UnixMilli()}); err != nil {
			return err
		}
	}
	if r.Provider == harness.Kimi && r.TitleSource != titleExplicit {
		if err := saveProviderTitle(ctx, queries, r.Id, r.sidecarTitle); err != nil {
			return err
		}
	}
	if r.Provider == harness.Claude && r.TitleSource != titleExplicit {
		if err := saveClaudeTitles(ctx, queries, r.Session, raw[offset:]); err != nil {
			return err
		}
	}
	return tx.Commit()
}
