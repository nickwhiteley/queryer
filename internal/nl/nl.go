// Package nl converts natural-language questions into DuckDB SQL via a
// provider-agnostic, OpenAI-compatible chat completions client (Q10).
package nl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// NLToSQL is the provider-agnostic interface; swap implementations to change
// provider without touching call sites.
type NLToSQL interface {
	Generate(ctx context.Context, schemaDDL, schema, question string, overlay PromptOverlay) (string, error)
}

// PromptOverlay carries optional dataset- and schema-specific additions to
// the base system prompt, sourced from ".queryer" files under DATA_DIR (Q12).
// Either field may be "" if the corresponding file doesn't exist.
type PromptOverlay struct {
	Dataset string // <DATA_DIR>/.queryer content
	App     string // <DATA_DIR>/<app>/.queryer content
}

// Client is an OpenAI-compatible chat completions client. It works against any
// provider whose base URL points at the OpenAI-compatible API root, e.g.
// Ollama cloud (https://ollama.com/v1), OpenAI (https://api.openai.com/v1),
// OpenRouter (https://openrouter.ai/api/v1), or a local Ollama daemon
// (http://localhost:11434/v1). The version prefix belongs in the base URL.
type Client struct {
	baseURL string
	model   string
	apiKey  string
	http    *http.Client
}

// NewClient builds a client. baseURL is the OpenAI-compatible API root
// (including any version prefix, e.g. https://ollama.com/v1) and must not end
// with a slash. timeout bounds each request.
func NewClient(baseURL, model, apiKey string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		model:   model,
		apiKey:  apiKey,
		http:    &http.Client{Timeout: timeout},
	}
}

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Stream   bool          `json:"stream"`
	// Low temperature for deterministic SQL generation.
	Temperature float64 `json:"temperature"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}

// Generate sends the schema DDL + SCD2 semantics + question to the model and
// returns a single, cleaned SQL string.
func (c *Client) Generate(ctx context.Context, schemaDDL, schema, question string, overlay PromptOverlay) (string, error) {
	system := systemPrompt(schemaDDL, schema, overlay)
	body, err := json.Marshal(chatRequest{
		Model:       c.model,
		Messages:    []chatMessage{{Role: "system", Content: system}, {Role: "user", Content: question}},
		Stream:      false,
		Temperature: 0,
	})
	if err != nil {
		return "", err
	}

	url := c.baseURL + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("ai request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read ai response: %w", err)
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("ai request failed (HTTP %d): %s", resp.StatusCode, truncate(string(raw), 300))
	}

	var cr chatResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return "", fmt.Errorf("parse ai response: %w", err)
	}
	if cr.Error != nil {
		return "", fmt.Errorf("ai error: %s", cr.Error.Message)
	}
	if len(cr.Choices) == 0 {
		return "", fmt.Errorf("ai returned no choices")
	}
	return PostProcess(cr.Choices[0].Message.Content), nil
}

// PostProcess strips markdown fences and trailing junk, returning the first
// statement (Q10).
func PostProcess(s string) string {
	s = strings.TrimSpace(s)
	// Strip a single surrounding ```sql ... ``` (or ``` ... ```) fence.
	if strings.HasPrefix(s, "```") {
		s = strings.TrimPrefix(s, "```")
		// drop optional language tag on the first line
		if nl := strings.IndexByte(s, '\n'); nl >= 0 && !strings.Contains(s[:nl], " ") {
			s = s[nl+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	// Take the first statement (split on ';').
	parts := strings.SplitN(s, ";", 2)
	out := strings.TrimSpace(parts[0])
	out = strings.TrimRight(out, ";")
	return out
}

// headingInput, headingHowTo, headingRules and headingExamples are the
// canonical, mergeable system-prompt sections: dataset (.queryer at
// DATA_DIR root) and schema (.queryer under DATA_DIR/<app>) overlay content
// under a matching heading is appended after the fixed app-level body, most
// specific last (Q12). headingSchema is deliberately excluded from the
// mergeable set — it's generated live from schemaDDL, not free text.
const (
	headingInput    = "Input:"
	headingHowTo    = "How to answer:"
	headingRules    = "Rules:"
	headingExamples = "Examples:"
	headingSchema   = "Schema:"
)

// canonicalHeadings is the merge order for the mergeable sections.
var canonicalHeadings = []string{headingInput, headingHowTo, headingRules, headingExamples}

func systemPrompt(schemaDDL, schema string, overlay PromptOverlay) string {
	appBody := map[string]string{
		headingInput: "You will be given the schema as CREATE TABLE statements.",
		headingHowTo: `- Unless the question is explicitly about history ("how did X change", "all versions of", "history of"), also restrict to the current version of each entity (WHERE now() BETWEEN start_at AND end_at) so the same entity isn't returned multiple times, and combine that with any other filters the question requires.
- Resolve relative dates ("today", "this week", "this month") against now()/CURRENT_DATE using explicit range or truncation logic (e.g. CAST(col AS DATE) = CURRENT_DATE, or col >= date_trunc('week', now())) — never approximate a date filter with sorting.
- Never add your own LIMIT/OFFSET — the application already paginates results. Only use LIMIT if the question explicitly asks for a specific count (e.g. "top 5", "first 10").`,
		headingRules: fmt.Sprintf(`- Output exactly ONE read-only SELECT statement. No INSERT/UPDATE/DELETE/CREATE/DROP or any DDL/DML.
- No explanations, no comments, no markdown fences, no trailing semicolon required.
- Qualify tables as <schema>.<table>. The active schema is "%s".
- Use DuckDB SQL dialect. DuckDB has no DATE(expr) function — cast to a date with CAST(expr AS DATE) or expr::DATE, never DATE(expr).`, schema),
		headingExamples: `Illustrative only, using a hypothetical app.user table:
- "users created today" -> SELECT * FROM app.user WHERE now() BETWEEN start_at AND end_at AND CAST(created_at AS DATE) = CURRENT_DATE
- "the most recently created user" / "latest user" -> SELECT * FROM app.user WHERE now() BETWEEN start_at AND end_at ORDER BY created_at DESC LIMIT 1
- "how has user 42 changed over time" -> SELECT * FROM app.user WHERE user_id = 42 ORDER BY start_at`,
	}

	datasetSections := parseSections(overlay.Dataset)
	appSections := parseSections(overlay.App)

	var b strings.Builder
	b.WriteString("You convert a natural-language question into ONE read-only DuckDB SQL query.\n\n")

	for _, h := range canonicalHeadings {
		b.WriteString(h + "\n")
		b.WriteString(appBody[h])
		if extra := find(datasetSections, h); extra != "" {
			b.WriteString("\n" + extra)
		}
		if extra := find(appSections, h); extra != "" {
			b.WriteString("\n" + extra)
		}
		b.WriteString("\n\n")
	}

	// Any non-canonical heading (or heading-less preamble) from either
	// overlay file is included verbatim rather than silently dropped, dataset
	// file first then app file, in each file's own order. A stray literal
	// "Schema:" heading in an overlay file is skipped since that section is
	// always generated, never user-authored.
	for _, sec := range append(append([]section{}, datasetSections...), appSections...) {
		if sec.heading == headingSchema || isCanonical(sec.heading) {
			continue
		}
		if sec.heading != "" {
			b.WriteString(sec.heading + "\n")
		}
		b.WriteString(sec.body + "\n\n")
	}

	b.WriteString(headingSchema + "\n" + schemaDDL)
	return b.String()
}

func isCanonical(heading string) bool {
	for _, h := range canonicalHeadings {
		if h == heading {
			return true
		}
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
