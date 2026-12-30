// Package cli records agent runs and implements the CLI's local and remote commands.
package cli

import (
	"cmp"
	"encoding/json"
	"strings"

	pb "github.com/Stonelinks/harness/harness/v1"
)

// Sequence numbers belong to logical messages. A provider can append to an
// older message or revise a tool after other messages have arrived.
type acpEvents struct {
	session      string
	systemPrompt string
	next, rawSeq int64
	messages     map[string]int64
	tools        map[string]*acpTool
}
type acpTool struct {
	callSeq, resultSeq                       int64
	title, input, content, rawOutput, status string
	private                                  bool
}

func (h *acpEvents) sequence() int64 { seq := h.next; h.next++; return seq }

func (h *acpEvents) event(seq int64, role, body string) *pb.Event {
	return &pb.Event{Session: h.session, Seq: seq, Role: role, Body: body}
}

func (h *acpEvents) update(params json.RawMessage) *pb.Update {
	var p struct {
		Update object `json:"update"`
	}
	if json.Unmarshal(params, &p) != nil {
		return nil
	}
	u := p.Update
	out := &pb.Update{Trace: &pb.TraceEvent{Session: h.session, Source: "acp", Seq: h.rawSeq, Payload: params}}
	h.rawSeq++
	switch u["sessionUpdate"] {
	case "agent_message_chunk":
		content := obj(u["content"])
		if text := str(content["text"]); content["type"] == "text" && text != "" {
			id := str(u["messageId"])
			seq, ok := h.messages[id]
			if !ok || (id == "" && seq != h.next-1) {
				seq = h.sequence()
				if h.messages == nil {
					h.messages = make(map[string]int64)
				}
				h.messages[id] = seq
			}
			out.Append = h.event(seq, "assistant", text)
		}
	case "tool_call", "tool_call_update":
		h.tool(u, out)
	case "session_info_update":
		title := clipTitle(str(u["title"]))
		// An adapter without system-prompt support can repeat its preamble
		// at the start of a title derived from the first prompt.
		if p := clipTitle(h.systemPrompt); p == "" || (!strings.HasPrefix(title, p) && !strings.HasPrefix(p, strings.TrimSuffix(title, "…"))) {
			out.Title = title
		}
	}
	return out
}

func (h *acpEvents) tool(u object, out *pb.Update) {
	id := str(u["toolCallId"])
	if id == "" {
		return
	}
	if h.tools == nil {
		h.tools = make(map[string]*acpTool)
	}
	tool := h.tools[id]
	if tool == nil {
		tool = &acpTool{callSeq: h.sequence(), resultSeq: -1, title: id}
		h.tools[id] = tool
	}
	if tool.private {
		return
	}
	if u["kind"] == "think" {
		tool.private = true
		out.Replace = append(out.Replace, h.event(tool.callSeq, "tool call", ""))
		if tool.resultSeq >= 0 {
			out.Replace = append(out.Replace, h.event(tool.resultSeq, "tool result", ""))
		}
		return
	}
	if title := str(u["title"]); title != "" {
		tool.title = title
	}
	if u["sessionUpdate"] == "tool_call" {
		title := tool.title
		out.ToolTitle = &title
	}
	if u["rawInput"] != nil {
		tool.input = jsonText(u["rawInput"])
	}
	out.Replace = append(out.Replace, h.event(tool.callSeq, "tool call", strings.TrimSpace(tool.title+" "+tool.input)))
	if content, ok := u["content"].([]any); ok {
		tool.content = toolText(content)
	}
	if u["rawOutput"] != nil {
		tool.rawOutput = jsonText(u["rawOutput"])
	}
	if status := str(u["status"]); status == "completed" || status == "failed" {
		tool.status = status
	}
	output := cmp.Or(tool.content, tool.rawOutput, tool.status)
	if tool.resultSeq < 0 && output != "" {
		tool.resultSeq = h.sequence()
	}
	if tool.resultSeq >= 0 {
		out.Replace = append(out.Replace, h.event(tool.resultSeq, "tool result", output))
	}
}

func toolText(content []any) string {
	var parts []string
	for _, item := range content {
		block := obj(item)
		switch block["type"] {
		case "content":
			if c := obj(block["content"]); c["type"] == "text" {
				parts = append(parts, str(c["text"]))
			}
		case "diff":
			parts = append(parts, str(block["path"]), str(block["oldText"]), str(block["newText"]))
		case "terminal":
			parts = append(parts, str(block["terminalId"]))
		}
	}
	return strings.Join(parts, "\n")
}
