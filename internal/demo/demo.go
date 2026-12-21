// Package demo seeds the database with a realistic captured agent session so
// the UI has something to show before any real traffic arrives.
package demo

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/zkrebbekx/wireprompt/internal/pricing"
	"github.com/zkrebbekx/wireprompt/internal/store"
)

// Session is the session name demo records are created under.
const Session = "demo-agent-run"

type turn struct {
	userText   string
	assistant  string
	tools      []string
	outputTok  int64
	newInput   int64 // fresh (uncached) input this turn
	cacheRead  int64
	cacheWrite int64
	ttftMS     int64
	durMS      int64
	cacheBust  bool
}

// The tools of the demo agent.
const (
	toolRead  = "Read"
	toolWrite = "Write"
	toolEdit  = "Edit"
	toolGrep  = "Grep"
	toolBash  = "Bash"
)

// demoTool is one tool of the demo request. The JSON fields are in
// alphabetical order, as a map would encode them.
type demoTool struct {
	Description string `json:"description"`
	Name        string `json:"name"`
}

// demoMessage is one message of the demo conversation.
type demoMessage struct {
	Content string `json:"content"`
	Role    string `json:"role"`
}

// demoRequest is the body of a demo request.
type demoRequest struct {
	MaxTokens int           `json:"max_tokens"`
	Messages  []demoMessage `json:"messages"`
	Model     string        `json:"model"`
	Stream    bool          `json:"stream"`
	System    string        `json:"system"`
	Tools     []demoTool    `json:"tools"`
}

// demoInput is the input of a demo tool call.
type demoInput struct {
	Path string `json:"path"`
}

// demoBlock is one content block of a demo response: text or a tool call.
type demoBlock struct {
	Input *demoInput `json:"input,omitempty"`
	Name  string     `json:"name,omitempty"`
	Text  string     `json:"text,omitempty"`
	Type  string     `json:"type"`
}

// demoUsage is the usage of a demo response.
type demoUsage struct {
	CacheCreation int64 `json:"cache_creation_input_tokens"`
	CacheRead     int64 `json:"cache_read_input_tokens"`
	Input         int64 `json:"input_tokens"`
	Output        int64 `json:"output_tokens"`
}

// demoResponse is the body of a demo response.
type demoResponse struct {
	Content []demoBlock `json:"content"`
	Model   string      `json:"model"`
	Usage   demoUsage   `json:"usage"`
}

// demoTools returns the tools the demo agent offers.
func demoTools() []demoTool {
	return []demoTool{
		{Name: toolRead, Description: "Read a file"},
		{Name: toolWrite, Description: "Write a file"},
		{Name: toolEdit, Description: "Edit a file"},
		{Name: toolGrep, Description: "Search file contents"},
		{Name: toolBash, Description: "Run a shell command"},
	}
}

// turns returns the turns of the demo session.
func turns() []turn {
	return []turn{
		{userText: "Add rate limiting to the /api/upload endpoint", assistant: "I'll look at the current handler first.", tools: []string{toolRead}, outputTok: 180, newInput: 9500, cacheWrite: 9200, ttftMS: 850, durMS: 4100},
		{userText: "[tool_result Read internal/api/upload.go]", assistant: "The handler has no limiter. I'll check how middleware is wired.", tools: []string{toolGrep, toolRead}, outputTok: 210, newInput: 2100, cacheRead: 9200, cacheWrite: 1900, ttftMS: 610, durMS: 3800},
		{userText: "[tool_result Grep middleware]", assistant: "Found the chain in server.go. Writing a token-bucket limiter now.", tools: []string{toolWrite}, outputTok: 940, newInput: 1700, cacheRead: 11100, cacheWrite: 1500, ttftMS: 590, durMS: 9200},
		{userText: "[tool_result Write internal/mw/ratelimit.go]", assistant: "Wiring it into the middleware chain.", tools: []string{toolEdit}, outputTok: 320, newInput: 1200, cacheRead: 12600, cacheWrite: 1100, ttftMS: 540, durMS: 4600},
		{userText: "[tool_result Edit server.go]", assistant: "Running the test suite to verify.", tools: []string{toolBash}, outputTok: 90, newInput: 800, cacheRead: 13700, cacheWrite: 700, ttftMS: 520, durMS: 2200},
		// Cache bust: the harness rewrote the system prompt (e.g. mode switch)
		{userText: "[tool_result Bash go test ./... FAIL: TestUploadLimit]", assistant: "One test expected 429 headers. Fixing the limiter response.", tools: []string{toolEdit}, outputTok: 410, newInput: 15400, cacheWrite: 15100, ttftMS: 1900, durMS: 8300, cacheBust: true},
		{userText: "[tool_result Edit internal/mw/ratelimit.go]", assistant: "Re-running tests.", tools: []string{toolBash}, outputTok: 70, newInput: 900, cacheRead: 15100, cacheWrite: 800, ttftMS: 480, durMS: 2100},
		{userText: "[tool_result Bash go test ./... ok]", assistant: "All tests pass. Rate limiting is live on /api/upload: token bucket, 10 req/s per client IP, 429 with Retry-After on excess. Files changed: internal/mw/ratelimit.go (new), server.go (wired into chain).", outputTok: 350, newInput: 700, cacheRead: 15900, cacheWrite: 600, ttftMS: 700, durMS: 5100},
	}
}

const demoModel = "claude-opus-4-8"

// Seed inserts the demo session. Returns the number of records created.
func Seed(ctx context.Context, st *store.Store) (int, error) {
	table, err := pricing.Load()
	if err != nil {
		return 0, err
	}
	base := time.Now().Add(-9 * time.Minute)
	all := turns()
	history := []demoMessage{}
	for i := range all {
		t := &all[i]
		history = append(history, demoMessage{Role: "user", Content: t.userText})
		reqBody, err := json.Marshal(demoRequest{
			Model:     demoModel,
			MaxTokens: 32000,
			Stream:    true,
			System:    "You are a coding agent working in the acme-api repository. Follow the project style guide. Run tests before declaring success.",
			Tools:     demoTools(),
			Messages:  history,
		})
		if err != nil {
			return i, err
		}
		content := []demoBlock{{Type: "text", Text: t.assistant}}
		for _, tool := range t.tools {
			content = append(content, demoBlock{Type: "tool_use", Name: tool, Input: &demoInput{Path: "internal/..."}})
		}
		respBody, err := json.Marshal(demoResponse{
			Model: demoModel, Content: content,
			Usage: demoUsage{
				Input: t.newInput, Output: t.outputTok,
				CacheRead:     t.cacheRead,
				CacheCreation: t.cacheWrite,
			},
		})
		if err != nil {
			return i, err
		}
		history = append(history, demoMessage{Role: "assistant", Content: t.assistant})

		cost, priced := table.Cost(demoModel, t.newInput, t.outputTok, t.cacheRead, t.cacheWrite, 0)
		rec := store.Record{
			StartedAt: base, DurationMS: t.durMS, TTFTMS: t.ttftMS,
			Session: Session, Provider: "anthropic", Model: demoModel,
			// Bodies are stored as plain JSON, so don't mark them streamed —
			// the Events tab would report an inconsistency.
			Method: "POST", Path: "/v1/messages", Status: 200, Streamed: false,
			InputTokens: t.newInput, OutputTokens: t.outputTok,
			CacheReadTokens: t.cacheRead, CacheWriteTokens: t.cacheWrite,
			ToolCalls: int64(len(t.tools)), ToolNames: t.tools,
			CostUSD: cost, SavedUSD: table.Saved(demoModel, t.cacheRead), Priced: priced,
			RequestBody: reqBody, ResponseBody: respBody,
		}
		if err := st.Insert(ctx, &rec); err != nil {
			return i, fmt.Errorf("insert demo record %d: %w", i, err)
		}
		base = base.Add(time.Duration(t.durMS)*time.Millisecond + 15*time.Second)
	}
	return len(all), nil
}
