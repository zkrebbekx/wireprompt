// Package export renders captured sessions to portable formats — JSONL for
// tooling, Markdown for sharing "look what my agent did" conversations.
package export

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/zkrebbekx/wireprompt/internal/store"
)

// ErrNoRequests is the error for a session with no captured requests.
var ErrNoRequests = errors.New("no requests in session")

// ErrBodyNotJSON is the error for a request body that is not JSON, for
// example one captured in no-bodies mode.
var ErrBodyNotJSON = errors.New("request body is not JSON (no-bodies mode?)")

// jsonlLine is one line of the JSONL export: the record, with its bodies as
// text in place of bytes.
type jsonlLine struct {
	store.Record

	RequestBodyText  string `json:"request_body_text,omitempty"`
	ResponseBodyText string `json:"response_body_text,omitempty"`
}

// message is one entry of a request's message list.
type message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	Parts   json.RawMessage `json:"parts"`
}

// choiceMessage is the message of one OpenAI choice.
type choiceMessage struct {
	Content json.RawMessage `json:"content"`
}

// choice is one OpenAI choice.
type choice struct {
	Message choiceMessage `json:"message"`
}

// finalResponse holds the content of an Anthropic or an OpenAI response.
type finalResponse struct {
	Content json.RawMessage `json:"content"`
	Choices []choice        `json:"choices"`
}

// JSONL writes every record of a session (oldest first) as one JSON object
// per line, bodies included as strings.
func JSONL(ctx context.Context, w io.Writer, st *store.Store, session string) error {
	recs, err := st.List(ctx, store.ListOptions{Session: session, Limit: 1000})
	if err != nil {
		return err
	}
	if len(recs) == 0 {
		return fmt.Errorf("%w %q", ErrNoRequests, session)
	}
	enc := json.NewEncoder(w)
	// recs is newest-first; the export is oldest-first.
	for i := range slices.Backward(recs) {
		var full *store.Record
		full, err = st.Get(ctx, recs[i].ID)
		if err != nil {
			return err
		}
		l := jsonlLine{Record: *full, RequestBodyText: string(full.RequestBody), ResponseBodyText: string(full.ResponseBody)}
		l.RequestBody, l.ResponseBody = nil, nil
		if err := enc.Encode(l); err != nil {
			return err
		}
	}
	return nil
}

// Markdown renders the session as a readable conversation document: a stats
// header, then the full conversation reconstructed from the last (most
// context-complete) request plus its response.
func Markdown(ctx context.Context, w io.Writer, st *store.Store, session string) error {
	recs, err := st.List(ctx, store.ListOptions{Session: session, Limit: 1000})
	if err != nil {
		return err
	}
	if len(recs) == 0 {
		return fmt.Errorf("%w %q", ErrNoRequests, session)
	}
	var cost, saved float64
	var in, out int64
	for i := range recs {
		r := &recs[i]
		cost += r.CostUSD
		saved += r.SavedUSD
		in += r.InputTokens + r.CacheReadTokens
		out += r.OutputTokens
	}
	last, err := st.Get(ctx, recs[0].ID) // recs is newest-first
	if err != nil {
		return err
	}

	// The document is built in memory, then written once, so that one
	// write reports a failure of w.
	var b strings.Builder
	fmt.Fprintf(&b, "# wireprompt session: %s\n\n", session)
	b.WriteString("| requests | input tok | output tok | cost | cache saved | model |\n")
	b.WriteString("|---|---|---|---|---|---|\n")
	fmt.Fprintf(&b, "| %d | %d | %d | $%.4f | $%.4f | %s |\n\n", len(recs), in, out, cost, saved, last.Model)

	var req map[string]json.RawMessage
	err = json.Unmarshal(last.RequestBody, &req)
	if err != nil {
		return fmt.Errorf("request #%d: %w", last.ID, ErrBodyNotJSON)
	}
	if sys, ok := req["system"]; ok {
		fmt.Fprintf(&b, "## system\n\n%s\n\n", blockText(sys))
	}
	msgs := rawList(req, "messages", "input", "contents")
	for _, m := range msgs {
		var msg message
		err = json.Unmarshal(m, &msg)
		if err != nil {
			continue
		}
		content := msg.Content
		if content == nil {
			content = msg.Parts
		}
		role := msg.Role
		if role == "" {
			role = "user"
		}
		fmt.Fprintf(&b, "## %s\n\n%s\n\n", role, blockText(content))
	}
	// Final response.
	var resp finalResponse
	if json.Unmarshal(last.ResponseBody, &resp) == nil {
		if resp.Content != nil {
			fmt.Fprintf(&b, "## assistant (final)\n\n%s\n", blockText(resp.Content))
		} else if len(resp.Choices) > 0 {
			fmt.Fprintf(&b, "## assistant (final)\n\n%s\n", blockText(resp.Choices[0].Message.Content))
		}
	}
	_, err = io.WriteString(w, b.String())
	return err
}

func rawList(m map[string]json.RawMessage, keys ...string) []json.RawMessage {
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			var list []json.RawMessage
			if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
				return list
			}
		}
	}
	return nil
}

// blockText flattens a string-or-block-list content value into markdown text.
func blockText(raw json.RawMessage) string {
	if raw == nil {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []map[string]json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		return string(raw)
	}
	var out []string
	for _, b := range blocks {
		switch jsonString(b["type"]) {
		case "text", "":
			var t string
			if json.Unmarshal(b["text"], &t) == nil && t != "" {
				out = append(out, t)
			}
		case "thinking":
			t := jsonString(b["thinking"])
			out = append(out, "> *(thinking)* "+strings.ReplaceAll(t, "\n", "\n> "))
		case "tool_use", "server_tool_use":
			name := jsonString(b["name"])
			out = append(out, fmt.Sprintf("**→ tool `%s`**\n\n```json\n%s\n```", name, b["input"]))
		case "tool_result":
			out = append(out, fmt.Sprintf("**← tool result**\n\n```\n%s\n```", blockText(b["content"])))
		case "image", "input_image":
			out = append(out, "*(image)*")
		default:
			out = append(out, fmt.Sprintf("```json\n%s\n```", mustJSON(b)))
		}
	}
	return strings.Join(out, "\n\n")
}

// jsonString returns the JSON string in raw, or "" when raw is absent or is
// not a string.
func jsonString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func mustJSON(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}
