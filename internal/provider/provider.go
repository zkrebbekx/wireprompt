// Package provider extracts model names, token usage and tool-call activity
// from LLM API request and response bodies, including reassembly of
// server-sent-event streams.
package provider

import (
	"bufio"
	"bytes"
	"encoding/json"
	"strings"
)

// Usage is the normalized accounting for one request.
//
// InputTokens are tokens billed at the full input rate. CacheReadTokens are
// billed at the provider's cache-read rate. CacheWrite5m/1h are Anthropic
// cache-creation tokens billed at 1.25x / 2x the input rate. ProviderCostUSD,
// when > 0, is an authoritative cost reported by the provider (OpenRouter)
// and preferred over table-derived pricing. ToolNames lists tools the model
// invoked in this response.
type Usage struct {
	Model           string
	InputTokens     int64
	OutputTokens    int64
	CacheReadTokens int64
	CacheWrite5m    int64
	CacheWrite1h    int64
	ProviderCostUSD float64
	ToolNames       []string
}

// Format identifies the wire format of a provider.
type Format string

// The supported wire formats.
const (
	FormatAnthropic Format = "anthropic"
	FormatOpenAI    Format = "openai"
	FormatGemini    Format = "gemini"
)

// RequestModel extracts the model from a request body, used as a fallback when
// the response carries no model (e.g. error responses).
func RequestModel(body []byte) string {
	var req struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return ""
	}
	return req.Model
}

// GeminiModelFromPath extracts the model from a Gemini REST path such as
// /v1beta/models/gemini-2.5-pro:streamGenerateContent.
func GeminiModelFromPath(path string) string {
	const marker = "/models/"
	_, after, ok := strings.Cut(path, marker)
	if !ok {
		return ""
	}
	rest := after
	if j := strings.IndexAny(rest, ":/"); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// IsSSE reports whether a response content type is a server-sent-event stream.
func IsSSE(contentType string) bool {
	return strings.HasPrefix(contentType, "text/event-stream")
}

// InjectStreamUsage rewrites an OpenAI-format streaming request body to opt
// into usage accounting (stream_options.include_usage). Returns the original
// body when the request isn't streaming, already opted in, or isn't JSON.
func InjectStreamUsage(body []byte) []byte {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return body
	}
	if stream, ok := m["stream"].(bool); !ok || !stream {
		return body
	}
	if _, has := m["stream_options"]; has {
		return body
	}
	m["stream_options"] = map[string]any{"include_usage": true}
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// Parse extracts usage from a response body in the given format. A
// text/event-stream contentType selects stream reassembly; any other selects
// plain JSON parsing.
func Parse(format Format, body []byte, contentType string) Usage {
	sse := IsSSE(contentType)
	switch format {
	case FormatAnthropic:
		if sse {
			return parseAnthropicSSE(body)
		}
		return parseAnthropicJSON(body)
	case FormatOpenAI:
		if sse {
			return parseOpenAISSE(body)
		}
		return parseOpenAIJSON(body)
	case FormatGemini:
		if sse {
			return parseGeminiSSE(body)
		}
		return parseGeminiJSON(body)
	}
	return Usage{}
}

// --- Anthropic ---

type anthropicCacheCreation struct {
	Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
	Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
}

type anthropicUsage struct {
	InputTokens              int64                   `json:"input_tokens"`
	OutputTokens             int64                   `json:"output_tokens"`
	CacheCreationInputTokens int64                   `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64                   `json:"cache_read_input_tokens"`
	CacheCreation            *anthropicCacheCreation `json:"cache_creation"`
}

func (a anthropicUsage) apply(u *Usage) {
	if a.InputTokens > 0 {
		u.InputTokens = a.InputTokens
	}
	if a.OutputTokens > 0 {
		u.OutputTokens = a.OutputTokens
	}
	if a.CacheReadInputTokens > 0 {
		u.CacheReadTokens = a.CacheReadInputTokens
	}
	if a.CacheCreation != nil && (a.CacheCreation.Ephemeral5m > 0 || a.CacheCreation.Ephemeral1h > 0) {
		u.CacheWrite5m = a.CacheCreation.Ephemeral5m
		u.CacheWrite1h = a.CacheCreation.Ephemeral1h
	} else if a.CacheCreationInputTokens > 0 && u.CacheWrite5m == 0 && u.CacheWrite1h == 0 {
		// Older responses report only the unsplit total; bill it at the
		// cheaper 5m tier. Never overwrite a split already recorded — SSE
		// message_delta events repeat the legacy total after message_start
		// delivered the 5m/1h breakdown, which would double-count.
		u.CacheWrite5m = a.CacheCreationInputTokens
	}
}

type anthropicContentBlock struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// anthropicResponse is a non-streamed Anthropic response.
type anthropicResponse struct {
	Model   string                  `json:"model"`
	Usage   anthropicUsage          `json:"usage"`
	Content []anthropicContentBlock `json:"content"`
}

// anthropicMessage is the message of a message_start event.
type anthropicMessage struct {
	Model string         `json:"model"`
	Usage anthropicUsage `json:"usage"`
}

// anthropicEvent is one Anthropic stream event.
type anthropicEvent struct {
	Type         string                `json:"type"`
	Message      anthropicMessage      `json:"message"`
	Usage        anthropicUsage        `json:"usage"`
	ContentBlock anthropicContentBlock `json:"content_block"`
}

func parseAnthropicJSON(body []byte) Usage {
	var resp anthropicResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return Usage{}
	}
	u := Usage{Model: resp.Model}
	resp.Usage.apply(&u)
	for _, b := range resp.Content {
		if b.Type == "tool_use" || b.Type == "server_tool_use" {
			u.ToolNames = append(u.ToolNames, b.Name)
		}
	}
	return u
}

// parseAnthropicSSE walks the event stream: message_start carries the model,
// input and cache token counts; message_delta events carry the cumulative
// output token count; content_block_start events reveal tool invocations.
func parseAnthropicSSE(body []byte) Usage {
	var u Usage
	forEachSSEData(body, func(data []byte) {
		var ev anthropicEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			return
		}
		switch ev.Type {
		case "message_start":
			u.Model = ev.Message.Model
			ev.Message.Usage.apply(&u)
		case "message_delta":
			ev.Usage.apply(&u)
		case "content_block_start":
			if ev.ContentBlock.Type == "tool_use" || ev.ContentBlock.Type == "server_tool_use" {
				u.ToolNames = append(u.ToolNames, ev.ContentBlock.Name)
			}
		}
	})
	return u
}

// --- OpenAI (and compatible: OpenRouter, Ollama, vLLM) ---

// openAITokenDetails breaks down a token count.
type openAITokenDetails struct {
	CachedTokens int64 `json:"cached_tokens"`
}

type openAIUsage struct {
	PromptTokens        int64              `json:"prompt_tokens"`
	CompletionTokens    int64              `json:"completion_tokens"`
	InputTokens         int64              `json:"input_tokens"`  // responses API
	OutputTokens        int64              `json:"output_tokens"` // responses API
	PromptTokensDetails openAITokenDetails `json:"prompt_tokens_details"`
	InputTokensDetails  openAITokenDetails `json:"input_tokens_details"`
	// OpenRouter reports authoritative cost in credits (USD) when usage
	// accounting is requested.
	Cost float64 `json:"cost"`
}

func (o openAIUsage) normalize(model string) Usage {
	in := o.PromptTokens
	if in == 0 {
		in = o.InputTokens
	}
	out := o.CompletionTokens
	if out == 0 {
		out = o.OutputTokens
	}
	cached := o.PromptTokensDetails.CachedTokens
	if cached == 0 {
		cached = o.InputTokensDetails.CachedTokens
	}
	// OpenAI's prompt_tokens includes cached tokens; split them out so each
	// bucket is billed at its own rate.
	if cached > in {
		cached = in
	}
	return Usage{
		Model:           model,
		InputTokens:     in - cached,
		OutputTokens:    out,
		CacheReadTokens: cached,
		ProviderCostUSD: o.Cost,
	}
}

// openAIFunction names the function of a tool call.
type openAIFunction struct {
	Name string `json:"name"`
}

type openAIToolCall struct {
	Function openAIFunction `json:"function"`
}

// openAIToolCalls holds the tool calls of a message or of a stream delta.
type openAIToolCalls struct {
	ToolCalls []openAIToolCall `json:"tool_calls"`
}

// openAIChoice is one choice of a chat completion.
type openAIChoice struct {
	Message openAIToolCalls `json:"message"`
}

// openAIOutputItem is one output item of the responses API.
type openAIOutputItem struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// openAIResponse is a non-streamed chat completion or responses-API answer.
type openAIResponse struct {
	Model   string         `json:"model"`
	Usage   openAIUsage    `json:"usage"`
	Choices []openAIChoice `json:"choices"`
	// responses API
	Output []openAIOutputItem `json:"output"`
}

// openAIChunkChoice is one choice of a stream chunk.
type openAIChunkChoice struct {
	Delta openAIToolCalls `json:"delta"`
}

// openAICompleted is the response nested in a responses-API stream event.
type openAICompleted struct {
	Model string      `json:"model"`
	Usage openAIUsage `json:"usage"`
}

// openAIChunk is one chat-completion chunk or responses-API stream event.
type openAIChunk struct {
	Model   string              `json:"model"`
	Usage   *openAIUsage        `json:"usage"`
	Choices []openAIChunkChoice `json:"choices"`
	// responses API stream: completed event nests the response
	Type     string            `json:"type"`
	Response *openAICompleted  `json:"response"`
	Item     *openAIOutputItem `json:"item"`
}

// final reports whether c is a responses-API event that ends the stream.
func (c *openAIChunk) final() bool {
	return c.Response != nil && (c.Type == "response.completed" ||
		c.Type == "response.incomplete" || c.Type == "response.failed")
}

// apply folds one stream chunk into u.
func (c *openAIChunk) apply(u *Usage, seenTools map[string]bool) {
	if c.final() {
		tools := u.ToolNames
		*u = c.Response.Usage.normalize(c.Response.Model)
		u.ToolNames = tools
		return
	}
	if c.Item != nil && c.Type == "response.output_item.added" &&
		c.Item.Type == "function_call" && c.Item.Name != "" && !seenTools[c.Item.Name] {
		u.ToolNames = append(u.ToolNames, c.Item.Name)
	}
	if c.Model != "" {
		u.Model = c.Model
	}
	for _, ch := range c.Choices {
		for _, tc := range ch.Delta.ToolCalls {
			if tc.Function.Name != "" {
				u.ToolNames = append(u.ToolNames, tc.Function.Name)
			}
		}
	}
	if c.Usage != nil {
		n := c.Usage.normalize(u.Model)
		u.InputTokens = n.InputTokens
		u.OutputTokens = n.OutputTokens
		u.CacheReadTokens = n.CacheReadTokens
		u.ProviderCostUSD = n.ProviderCostUSD
	}
}

func parseOpenAIJSON(body []byte) Usage {
	var resp openAIResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return Usage{}
	}
	u := resp.Usage.normalize(resp.Model)
	for _, c := range resp.Choices {
		for _, tc := range c.Message.ToolCalls {
			if tc.Function.Name != "" {
				u.ToolNames = append(u.ToolNames, tc.Function.Name)
			}
		}
	}
	for _, o := range resp.Output {
		if o.Type == "function_call" && o.Name != "" {
			u.ToolNames = append(u.ToolNames, o.Name)
		}
	}
	return u
}

// parseOpenAISSE scans chat-completion chunks. The model appears on every
// chunk; usage appears on the final chunk only when the caller requested
// stream_options.include_usage (the proxy injects this by default).
func parseOpenAISSE(body []byte) Usage {
	var u Usage
	seenTools := map[string]bool{}
	forEachSSEData(body, func(data []byte) {
		if bytes.Equal(data, []byte("[DONE]")) {
			return
		}
		var chunk openAIChunk
		if err := json.Unmarshal(data, &chunk); err != nil {
			return
		}
		chunk.apply(&u, seenTools)
	})
	return u
}

// --- Gemini ---

type geminiUsage struct {
	PromptTokenCount        int64 `json:"promptTokenCount"`
	CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
	CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
	ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
}

func (g geminiUsage) apply(u *Usage) {
	if g.PromptTokenCount > 0 {
		in := max(g.PromptTokenCount-g.CachedContentTokenCount, 0)
		u.InputTokens = in
		u.CacheReadTokens = g.CachedContentTokenCount
	}
	if out := g.CandidatesTokenCount + g.ThoughtsTokenCount; out > 0 {
		u.OutputTokens = out
	}
}

// geminiFunctionCall names the function of a Gemini tool call.
type geminiFunctionCall struct {
	Name string `json:"name"`
}

// geminiPart is one part of a Gemini candidate's content.
type geminiPart struct {
	FunctionCall *geminiFunctionCall `json:"functionCall"`
}

// geminiContent is the content of a Gemini candidate.
type geminiContent struct {
	Parts []geminiPart `json:"parts"`
}

// geminiCandidate is one Gemini candidate.
type geminiCandidate struct {
	Content geminiContent `json:"content"`
}

type geminiChunk struct {
	ModelVersion  string            `json:"modelVersion"`
	UsageMetadata geminiUsage       `json:"usageMetadata"`
	Candidates    []geminiCandidate `json:"candidates"`
}

func (c geminiChunk) apply(u *Usage) {
	if c.ModelVersion != "" {
		u.Model = c.ModelVersion
	}
	c.UsageMetadata.apply(u)
	for _, cand := range c.Candidates {
		for _, p := range cand.Content.Parts {
			if p.FunctionCall != nil && p.FunctionCall.Name != "" {
				u.ToolNames = append(u.ToolNames, p.FunctionCall.Name)
			}
		}
	}
}

func parseGeminiJSON(body []byte) Usage {
	var resp geminiChunk
	if err := json.Unmarshal(body, &resp); err != nil {
		return Usage{}
	}
	var u Usage
	resp.apply(&u)
	return u
}

func parseGeminiSSE(body []byte) Usage {
	var u Usage
	forEachSSEData(body, func(data []byte) {
		var chunk geminiChunk
		if err := json.Unmarshal(data, &chunk); err != nil {
			return
		}
		chunk.apply(&u)
	})
	return u
}

// forEachSSEData invokes fn with the payload of every `data:` line. Multi-line
// data fields are passed line by line, which is fine for LLM APIs — they emit
// single-line JSON payloads.
func forEachSSEData(body []byte, fn func(data []byte)) {
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if rest, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			fn(bytes.TrimSpace(rest))
		}
	}
}
