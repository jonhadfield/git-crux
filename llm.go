package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// Defaults target Apple's on-device fm model when it is installed, licensed,
	// and available (macOS 27+). Otherwise they target OpenAI's gpt-4o-mini.
	// An explicit GIT_CRUX_BASE_URL or a non-system GIT_CRUX_MODEL / -model
	// keeps that backend instead. The OpenAI API key is read from OPENAI_API_KEY
	// (see apiKey).
	defaultBaseURL = "https://api.openai.com/v1"
	defaultModel   = "gpt-4o-mini"

	// Suggested local profile when GIT_CRUX_BASE_URL points away from OpenAI and
	// GIT_CRUX_MODEL is unset. Local is opt-in; there is no automatic fallback.
	localBaseURL = "http://localhost:1234/v1"
	localModel   = "microsoft/phi-4"

	// Diff-budget tuning. The diff sent to the model is sized from the model's
	// context window rather than a fixed cap, so a small model is not overflowed
	// and a large one is not needlessly starved.
	//
	// reservedTokens must cover the Conventional Commits system prompt (~4k
	// tokens) plus the user wrapper and JSON reply. charsPerToken is 2, not 3:
	// code diffs tokenize denser than prose, and Apple fm's 8k window rejects a
	// ~20KB chunk sized at 3 chars/token with "session's transcript exceeded".
	defaultContextTokens = 8192  // assumed window for unrecognised models
	reservedTokens       = 4500  // system prompt + message wrapper + JSON reply
	charsPerToken        = 2     // bytes/token for code-heavy diffs (under-fill)
	minDiffChars         = 4000  // floor for large-window models: always show a useful amount
	maxDiffCharsCeil     = 32000 // ceiling: bound local-inference latency & "lost in the middle"
	// smallContextDiffCap is the per-part byte cap when the model window is
	// ≤8k (Apple fm, phi-3, …). Empirically ~7KB dense Go still overflows fm
	// on the first summarize; starting at 3KB usually fits without a shrink.
	smallContextTokens  = 8192
	smallContextDiffCap = 3000
)

// knownContext maps a lower-cased substring of a model id to its context window
// in tokens. The first match wins, so more specific keys come first. Sizes are
// the documented windows for each family; unknown models fall back to
// defaultContextTokens. Override directly with GIT_CRUX_CONTEXT when a model is
// loaded with a non-standard window (common in LM Studio).
var knownContext = []struct {
	match  string
	tokens int
}{
	{"phi-4", 16384},
	{"phi-3", 4096},
	{"qwen2.5", 32768},
	{"qwen", 32768},
	{"llama-3.1", 131072},
	{"llama3.1", 131072},
	{"llama-3", 8192},
	{"llama3", 8192},
	{"mixtral", 32768},
	{"mistral", 32768},
	{"gemma2", 8192},
	{"gemma", 8192},
	{"gpt-4o", 128000},
	{"gpt-4-turbo", 128000},
	{"gpt-4", 8192},
	{"gpt-3.5", 16385},
}

// contextCache holds the server probe result: one lookup per run, whatever the
// outcome. A named type so tests can reset it between cases.
type contextCache struct {
	once   sync.Once
	tokens int
}

var loadedContext contextCache

// loadedContextTokens asks an LM Studio server what window the model is actually
// loaded with, via its native /api/v0/models. Returns 0 when that is unavailable
// or the model is not loaded, leaving the caller to fall back to guessing.
//
// It reads loaded_context_length, NOT max_context_length: the latter is the
// model's theoretical maximum (131072 for deepseek-r1-7b) and using it would be
// far worse than the static guess it replaces.
//
// The OpenAI-compatible /v1/models carries no context information at all, so
// there is nothing vendor-neutral to use here. api.openai.com is skipped so a
// hosted run never pays for a request that cannot succeed.
func loadedContextTokens(model string) int {
	loadedContext.once.Do(func() {
		u, err := url.Parse(baseURL())
		if err != nil || strings.EqualFold(u.Hostname(), "api.openai.com") || isFMBaseURL(baseURL()) {
			return
		}
		u.Path, u.RawQuery = "/api/v0/models", ""

		// Short timeout: this is an optimisation, never a dependency.
		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Get(u.String())
		if err != nil {
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return
		}
		var mr struct {
			Data []struct {
				ID     string `json:"id"`
				State  string `json:"state"`
				Loaded int    `json:"loaded_context_length"`
			} `json:"data"`
		}
		if json.NewDecoder(resp.Body).Decode(&mr) != nil {
			return
		}
		for _, m := range mr.Data {
			if m.ID == model && m.State == "loaded" && m.Loaded > 0 {
				loadedContext.tokens = m.Loaded
				return
			}
		}
	})
	return loadedContext.tokens
}

// contextTokens returns the context window (in tokens) for model: an explicit
// GIT_CRUX_CONTEXT wins, then the knownContext table, then the default.
func contextTokens(model string) int {
	if n, ok := envInt("GIT_CRUX_CONTEXT"); ok {
		return n
	}
	// Ask the server before guessing from the model id. A model is routinely
	// loaded with a smaller window than its family's maximum - deepseek-r1-7b
	// at 8192 where the qwen entry below claims 32768 - and guessing high means
	// every request overflows.
	if n := loadedContextTokens(model); n > 0 {
		return n
	}
	if strings.EqualFold(model, fmModel) {
		return fmContextTokens
	}
	m := strings.ToLower(model)
	for _, e := range knownContext {
		if strings.Contains(m, e.match) {
			return e.tokens
		}
	}
	return defaultContextTokens
}

// diffBudget returns how many diff bytes to send for model. GIT_CRUX_MAX_DIFF
// overrides everything; otherwise the budget scales with the model's context
// window, clamped to a sane [floor, ceiling]. Windows of 8k or less use a
// tighter cap so the first summarize usually fits (overflow shrink remains as
// backup).
func diffBudget(model string) int {
	if n, ok := envInt("GIT_CRUX_MAX_DIFF"); ok {
		return n
	}
	ctx := contextTokens(model)
	budget := (ctx - reservedTokens) * charsPerToken
	if ctx <= smallContextTokens {
		if budget > smallContextDiffCap || budget < 1 {
			budget = smallContextDiffCap
		}
		if budget < minOverflowRetryChars {
			return minOverflowRetryChars
		}
		return budget
	}
	if budget < minDiffChars {
		return minDiffChars
	}
	if budget > maxDiffCharsCeil {
		return maxDiffCharsCeil
	}
	return budget
}

// envInt reads a positive integer from an environment variable. ok is false
// when the variable is unset, empty, non-numeric, or not positive.
func envInt(name string) (int, bool) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// defaultTimeout bounds one model request. Generous, because the first request
// may trigger a model load.
const defaultTimeout = 90 * time.Second

// modelTimeout returns GIT_CRUX_TIMEOUT (whole seconds), or defaultTimeout when
// it is unset or not a positive integer. A large local model on a machine short
// of memory can need several minutes per reply.
func modelTimeout() time.Duration {
	if n, ok := envInt("GIT_CRUX_TIMEOUT"); ok {
		return time.Duration(n) * time.Second
	}
	return defaultTimeout
}

// isTimeout reports whether err is a timeout, including http.Client.Timeout
// expiring while awaiting headers.
func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// verdict is the structured judgement returned by the model.
type verdict struct {
	// Verdict is one of: accurate, vague, incomplete, wrong.
	Verdict string `json:"verdict"`
	// Suggestion is an improved one-line message; empty when accurate.
	Suggestion string `json:"suggestion"`
	// Reason is a short phrase explaining the verdict.
	Reason string `json:"reason"`
}

func baseURL() string {
	if v := os.Getenv("GIT_CRUX_BASE_URL"); v != "" {
		u := strings.TrimRight(v, "/")
		if isFMBaseURL(u) {
			_ = ensureAppleFM()
		}
		return u
	}
	// A named non-system model is an override to OpenAI (or to whatever
	// GIT_CRUX_BASE_URL would have been). Do not auto-start fm in front of it.
	if prefersNonFMModel() {
		return defaultBaseURL
	}
	if ensureAppleFM() {
		return fmBaseURL
	}
	return defaultBaseURL
}

func modelName() string {
	if v := os.Getenv("GIT_CRUX_MODEL"); v != "" {
		return v
	}
	// Default the model to match the server we end up talking to.
	u := baseURL()
	switch {
	case isFMBaseURL(u):
		return fmModel
	case strings.HasPrefix(u, defaultBaseURL):
		return defaultModel
	default:
		return localModel
	}
}

// missingAPIKeyError returns a clear setup error when the default OpenAI
// endpoint would only 401. Local and other custom base URLs often ignore the
// key, so they are left alone.
func missingAPIKeyError() error {
	if apiKey() != "" {
		return nil
	}
	u, err := url.Parse(baseURL())
	if err != nil || !strings.EqualFold(u.Hostname(), "api.openai.com") {
		return nil
	}
	return fmt.Errorf("no API key set: export OPENAI_API_KEY (or GIT_CRUX_API_KEY), set GIT_CRUX_BASE_URL to a local server (e.g. %s), or use Apple fm on macOS 27 (sudo fm license)", localBaseURL)
}

// Commit-message styles. conventional is the default: git-crux follows the
// Conventional Commits standard (type-prefixed subjects) unless GIT_CRUX_STYLE
// or -style asks for the plain imperative style instead.
const (
	stylePlain        = "plain"
	styleConventional = "conventional"
	defaultStyle      = styleConventional
)

var conventionalTypes = []string{
	"feat", "fix", "perf", "refactor", "docs", "test", "build", "ci", "style", "chore", "revert",
}

// hasConventionalPrefix reports whether msg starts with "<type>:" or
// "<type>(scope):" (optionally "!") for one of the Conventional Commits types.
func hasConventionalPrefix(msg string) bool {
	head, _, found := strings.Cut(msg, ":")
	if !found {
		return false
	}
	head = strings.TrimSuffix(head, "!")
	if typeName, _, scoped := strings.Cut(head, "("); scoped {
		head = typeName
	}
	return slices.Contains(conventionalTypes, head)
}

// commitStyle resolves the active style: an explicit value (from the -style
// flag) wins, then GIT_CRUX_STYLE, then the default. An unrecognised value falls
// back to the default with a warning so a typo never silently changes behavior.
func commitStyle(flag string) string {
	v := strings.TrimSpace(flag)
	if v == "" {
		v = strings.TrimSpace(os.Getenv("GIT_CRUX_STYLE"))
	}
	switch strings.ToLower(v) {
	case "":
		return defaultStyle
	case stylePlain:
		return stylePlain
	case styleConventional:
		return styleConventional
	default:
		fmt.Fprintf(os.Stderr, "git-crux: unknown style %q; using %q\n", v, defaultStyle)
		return defaultStyle
	}
}

// pinnedType is the -type / GIT_CRUX_TYPE override for Conventional Commits.
// Empty means the model chooses the type from the diff. Set by runCommit /
// runHook for the duration of one invocation.
var pinnedType string

// commitType resolves a pinned Conventional Commits type from -type or
// GIT_CRUX_TYPE. Returns "" when unset or unrecognised. Trailing ":" / "!" are
// stripped so feat, feat:, and feat! all work.
func commitType(flag string) string {
	v := strings.TrimSpace(strings.ToLower(flag))
	if v == "" {
		v = strings.TrimSpace(strings.ToLower(os.Getenv("GIT_CRUX_TYPE")))
	}
	if v == "" {
		return ""
	}
	v = strings.TrimSuffix(v, ":")
	v = strings.TrimSuffix(v, "!")
	if !slices.Contains(conventionalTypes, v) {
		fmt.Fprintf(os.Stderr, "git-crux: unknown type %q; ignoring (want one of %s)\n",
			v, strings.Join(conventionalTypes, ", "))
		return ""
	}
	return v
}

// apiKey is optional; LM Studio ignores it, hosted OpenAI requires it. We fall
// back to the conventional OPENAI_API_KEY so pointing git-crux at OpenAI needs
// only a base URL and model, not a duplicated key.
func apiKey() string {
	if k := os.Getenv("GIT_CRUX_API_KEY"); k != "" {
		return k
	}
	return os.Getenv("OPENAI_API_KEY")
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// verdictResponseFormatFor pins the model output to our schema. This is the
// OpenAI/LM Studio structured-outputs format; the enum guarantees a valid
// verdict value so we never have to defend against typos like "Vague.".
// Conventional Commits also puts the type-prefix rule in the suggestion
// property description, which some servers weight more than the system prompt.
// Apple fm is not given this format — see verdictFormatForRequest.
func verdictResponseFormatFor(style string) map[string]any {
	sugg := "Complete commit message naming every new type, constructor parameter, and struct field the diff introduces (and old/new names on a rename): a subject line, then (for non-trivial changes) a blank line and a '- ' bulleted body. Empty string when the verdict is accurate."
	if style != stylePlain {
		sugg = "Complete Conventional Commits message. The first line MUST begin with a type prefix (feat:, fix:, feat!:, chore:, …); use '!' only for renaming/removing an exported symbol or changing a caller-facing signature — not for nil checks or trims inside existing functions. Name every new exported type, constructor parameter, and struct field the diff introduces (and old/new names on a rename). For non-trivial changes, a blank line and '- ' bullets follow. Empty string when the verdict is accurate."
	}
	return map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "verdict",
			"strict": true,
			"schema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"verdict":    map[string]any{"type": "string", "enum": []string{"accurate", "vague", "incomplete", "wrong"}},
					"suggestion": map[string]any{"type": "string", "description": sugg},
					"reason":     map[string]any{"type": "string"},
				},
				"required": []string{"verdict", "suggestion", "reason"},
			},
		},
	}
}

// verdictFormatForRequest is the response_format sent on the first verdict
// call. Apple fm often answers a strict json_schema request with empty content
// or an empty-field shell, forcing an unconstrained retry; skipping the schema
// there saves a round trip. Other backends keep the schema so the enum and
// suggestion description still constrain the first answer.
func verdictFormatForRequest(style string) any {
	if isFMBaseURL(baseURL()) {
		return nil
	}
	return verdictResponseFormatFor(style)
}

// maxChunks bounds how many parts a single review fans out into, so a pathologically
// large diff can't trigger an unbounded number of model calls. Beyond this the tail
// is summarized from the file map only (see evaluateChunked).
const maxChunks = 20

// evaluate asks the model whether message accurately describes diff. A diff that
// fits the budget is reviewed in one call (evaluateWhole); a larger one is split
// into parts, each summarized separately, and judged as a whole from those
// summaries (evaluateChunked) so nothing is silently dropped.
func evaluate(ctx context.Context, message, diff, model, style string) (*verdict, error) {
	budget := diffBudget(model)
	var v *verdict
	var err error
	if len(diff) <= budget {
		v, err = evaluateWhole(ctx, message, diff, model, style, budget)
	} else {
		v, err = evaluateChunked(ctx, message, diff, model, style, budget)
	}
	if err != nil {
		return v, err
	}
	clampEmptyMessage(message, v)
	clampPlaceholderMessage(message, v)
	clampParrotedReason(message, diff, v)
	clampPinnedType(style, pinnedType, v)
	return v, nil
}

// clampPinnedType forces a non-empty suggestion to begin with the pinned
// Conventional Commits type when the user asked for one.
func clampPinnedType(style, pinned string, v *verdict) {
	if v == nil || pinned == "" || style == stylePlain {
		return
	}
	if strings.TrimSpace(v.Suggestion) == "" {
		return
	}
	v.Suggestion = forceTypePrefix(pinned, v.Suggestion)
}

// forceTypePrefix rewrites the subject line to start with pinned: (or pinned!:
// when the existing subject already marked a breaking change).
func forceTypePrefix(pinned, suggestion string) string {
	lines := strings.SplitN(suggestion, "\n", 2)
	subject := strings.TrimSpace(lines[0])
	breaking := false
	if i := strings.Index(subject, ":"); i > 0 {
		head := subject[:i]
		if strings.HasSuffix(head, "!") {
			head = strings.TrimSuffix(head, "!")
			breaking = true
		}
		if typeName, _, scoped := strings.Cut(head, "("); scoped {
			head = typeName
		}
		if slices.Contains(conventionalTypes, head) {
			subject = strings.TrimSpace(subject[i+1:])
		}
	}
	prefix := pinned + ":"
	if breaking {
		prefix = pinned + "!:"
	}
	rewritten := prefix + " " + subject
	if len(lines) == 1 {
		return rewritten
	}
	return rewritten + "\n" + lines[1]
}

// clampEmptyMessage is a backstop: an empty developer message has nothing to
// judge as accurate, incomplete, or wrong. Small models sometimes copy prompt
// examples and invent those labels for generate-from-scratch.
func clampEmptyMessage(message string, v *verdict) {
	if v == nil || strings.TrimSpace(message) != "" || v.Verdict == "vague" {
		return
	}
	v.Verdict = "vague"
	if strings.TrimSpace(v.Reason) == "" {
		v.Reason = "no commit message was provided"
	}
}

// placeholderMessages are content-free subjects that never "name" a change.
// Small on-device models sometimes still mark them accurate or incomplete.
var placeholderMessages = map[string]struct{}{
	"stuff": {}, "wip": {}, "update": {}, "fix": {}, "changes": {},
	"updates my application": {},
}

func isPlaceholderMessage(message string) bool {
	_, ok := placeholderMessages[strings.ToLower(strings.TrimSpace(message))]
	return ok
}

// clampPlaceholderMessage forces known placeholders to "vague". Suggestion is
// left intact when present so refine can still offer it.
func clampPlaceholderMessage(message string, v *verdict) {
	if v == nil || !isPlaceholderMessage(message) || v.Verdict == "vague" {
		return
	}
	v.Verdict = "vague"
	if strings.TrimSpace(v.Reason) == "" {
		v.Reason = "placeholder names nothing about the change"
	}
}

// clampParrotedReason replaces example-copied reasons that do not fit the diff.
// Small models often reuse "unrelated API version bump not mentioned" from the
// incomplete examples even when the diff has no version change.
func clampParrotedReason(message, diff string, v *verdict) {
	if v == nil {
		return
	}
	reason := strings.ToLower(v.Reason)
	lowerDiff := strings.ToLower(diff)
	if strings.Contains(reason, "api version") || strings.Contains(reason, "version bump") {
		hasVersion := strings.Contains(lowerDiff, "/api/v") || strings.Contains(lowerDiff, "api_base") ||
			(strings.Contains(lowerDiff, "v1") && strings.Contains(lowerDiff, "v2"))
		if !hasVersion {
			if strings.TrimSpace(message) == "" {
				v.Reason = "no commit message was provided"
			} else {
				v.Reason = "reason did not match the diff"
			}
		}
	}
}

// evaluateWhole reviews a diff that fits in a single request. It starts from the
// model's estimated budget and, if the prompt overflows the model's ACTUAL loaded
// context, halves the diff and retries down to a floor — discovering the real
// limit empirically, since a model can be loaded with a smaller window than its
// nominal maximum (e.g. phi-4 loaded at 8K instead of 16K).
func evaluateWhole(ctx context.Context, message, diff, model, style string, budget int) (*verdict, error) {
	for {
		v, err := evaluateWithBudget(ctx, message, diff, model, style, budget)
		if err == nil || !isContextOverflow(err) || budget <= minDiffChars {
			return v, err
		}
		next := budget / 2
		if next < minDiffChars {
			next = minDiffChars
		}
		fmt.Fprintf(os.Stderr, "git-crux: prompt exceeded model context; retrying with a smaller diff (%d→%d bytes)\n", budget, next)
		budget = next
	}
}

// errNoChoices is returned when the server answers with an empty choices array.
// LM Studio does this when the prompt does not fit the model's LOADED context:
// HTTP 200, no error text, no usage, just nothing. The cause has to be inferred
// from the shape of the reply because the server never states it.
var errNoChoices = errors.New("model returned no choices (the prompt may exceed the model's context window)")

// isContextOverflow reports whether err is the model server rejecting the prompt
// for exceeding its context window, as opposed to any other failure. Apple fm
// says "the session's transcript exceeded the model's context size"; OpenAI and
// llama.cpp use "context length" / "n_ctx" / "too many tokens".
func isContextOverflow(err error) bool {
	// Checked before the string match: this one carries no message to match on.
	if errors.Is(err, errNoChoices) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "context length") ||
		strings.Contains(s, "context window") ||
		strings.Contains(s, "context size") ||
		strings.Contains(s, "transcript exceeded") ||
		strings.Contains(s, "n_ctx") ||
		strings.Contains(s, "tokens to keep") ||
		strings.Contains(s, "maximum context") ||
		strings.Contains(s, "too many tokens")
}

// evaluateWithBudget performs one verdict /chat/completions call, sending at most
// budget bytes of diff.
func evaluateWithBudget(ctx context.Context, message, diff, model, style string, budget int) (*verdict, error) {
	return verdictCall(ctx, model, "asking "+modelLabel(model), style, message, []chatMessage{
		{Role: "system", Content: systemPrompt(style)},
		{Role: "user", Content: userPrompt(message, diffSummary(diff), truncateDiff(diff, budget))},
	})
}

// evaluateChunked reviews a diff too large for one request. It splits the diff
// into parts (chunkDiff), asks the model to summarize each part, then judges the
// developer's message against the combined summaries plus the full file map. This
// keeps every file in view — unlike truncation, which would drop the diff's tail.
func evaluateChunked(ctx context.Context, message, diff, model, style string, budget int) (*verdict, error) {
	chunks := chunkDiff(diff, budget)
	if len(chunks) > maxChunks {
		fmt.Fprintf(os.Stderr, "git-crux: very large diff; summarizing the first %d of %d parts (tail covered by the file map)\n", maxChunks, len(chunks))
		chunks = chunks[:maxChunks]
	} else {
		fmt.Fprintf(os.Stderr, "git-crux: large diff; reviewing in %d parts\n", len(chunks))
	}

	summaries := make([]string, 0, len(chunks))
	for i, c := range chunks {
		s, err := summarizeChunk(ctx, c, model, i+1, len(chunks), budget)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(s) != "" {
			summaries = append(summaries, s)
		}
	}

	digest := strings.Join(summaries, "\n")
	for attempt := 0; ; attempt++ {
		v, err := verdictCall(ctx, model, "combining summaries", style, message, []chatMessage{
			{Role: "system", Content: systemPrompt(style)},
			{Role: "user", Content: userPromptDigest(message, diffSummary(diff), digest)},
		})
		if err == nil || !isContextOverflow(err) {
			return v, err
		}
		if attempt >= maxDigestRetries {
			return v, err
		}
		// Prefer a model condense that keeps every distinct change over a
		// blind byte cut that drops the second half of the summaries.
		if condensed, cerr := condenseDigest(ctx, model, digest); cerr == nil {
			if n := strings.TrimSpace(condensed); n != "" && len(n) < len(digest) {
				fmt.Fprintf(os.Stderr, "git-crux: summary digest exceeded model context; condensing (%d→%d bytes)\n", len(digest), len(n))
				digest = n
				continue
			}
		}
		next, ok := shrinkOverflowInput(digest)
		if !ok {
			return v, err
		}
		fmt.Fprintf(os.Stderr, "git-crux: summary digest exceeded model context; retrying with a smaller digest (%d→%d bytes)\n", len(digest), next)
		digest = digest[:next]
	}
}

// maxDigestRetries caps how many times the combine step may condense or
// hard-cut after a context overflow before surfacing the error.
const maxDigestRetries = 8

// condenseDigest asks the model to rewrite a too-long per-part summary list
// into a shorter bullet list that still covers every distinct change. If the
// condense request itself overflows, the input is hard-cut and retried.
func condenseDigest(ctx context.Context, model, digest string) (string, error) {
	c := digest
	for {
		reply, err := chatCompletion(ctx, model, "condensing summaries", nil, []chatMessage{
			{Role: "system", Content: condenseDigestSystemPrompt},
			{Role: "user", Content: "Compress these per-section summaries into a shorter bullet list that still covers every distinct change:\n" + c},
		})
		if err == nil {
			return strings.TrimSpace(reply.Content), nil
		}
		if !isContextOverflow(err) {
			return "", err
		}
		next, ok := shrinkOverflowInput(c)
		if !ok {
			return "", err
		}
		fmt.Fprintf(os.Stderr, "git-crux: digest condense exceeded model context; retrying with a smaller input (%d→%d bytes)\n", len(c), next)
		c = c[:next]
	}
}

// minOverflowRetryChars is the smallest input we will retry after a context
// overflow. Below this, further shrinking is unlikely to help and we surface
// the error. Kept well under minDiffChars so a floor bump cannot fight
// truncate()'s "...(diff truncated)..." suffix into an infinite loop.
const minOverflowRetryChars = 512

// shrinkOverflowInput returns the next hard-cut length (half of n), or false
// when the input is already too small to retry.
func shrinkOverflowInput(s string) (int, bool) {
	next := len(s) / 2
	if next < minOverflowRetryChars {
		return 0, false
	}
	return next, true
}

// summarizeChunk asks the model to describe the changes in one part of a large
// diff as terse bullet lines. If the part still overflows the model's real
// context, it halves the part and retries down to minOverflowRetryChars.
func summarizeChunk(ctx context.Context, chunk, model string, part, total, budget int) (string, error) {
	c := chunk
	for {
		reply, err := chatCompletion(ctx, model, fmt.Sprintf("summarizing part %d/%d", part, total), nil, []chatMessage{
			{Role: "system", Content: summarizeSystemPrompt},
			{Role: "user", Content: fmt.Sprintf("Part %d of %d of the staged diff:\n%s", part, total, c)},
		})
		if err == nil {
			// Content only: a summary taken from the reasoning channel would
			// be the model thinking aloud, not bullet lines.
			return strings.TrimSpace(reply.Content), nil
		}
		if !isContextOverflow(err) {
			return "", err
		}
		next, ok := shrinkOverflowInput(c)
		if !ok {
			return "", err
		}
		fmt.Fprintf(os.Stderr, "git-crux: part %d/%d exceeded model context; retrying with a smaller slice (%d→%d bytes)\n", part, total, len(c), next)
		// Hard cut — do not use truncate(), whose marker suffix can leave the
		// string longer than the target and loop forever near the floor.
		c = c[:next]
	}
}

// finishVerdict parses and normalizes a model's verdict reply.
func finishVerdict(content string) (*verdict, error) {
	v, err := parseVerdict(content)
	if err != nil {
		return nil, err
	}
	v.Verdict = strings.ToLower(strings.TrimSpace(v.Verdict))
	v.Suggestion = strings.TrimSpace(v.Suggestion)
	return v, nil
}

// reasoningEffort returns GIT_CRUX_REASONING_EFFORT, or "" when unset. Passed
// through untouched as reasoning_effort: the accepted levels are the server's
// business, not ours, and they differ between models.
func reasoningEffort() string {
	return strings.TrimSpace(os.Getenv("GIT_CRUX_REASONING_EFFORT"))
}

// stripThinkBlocks removes the <think>...</think> sections a reasoning model
// emits before its answer. An unterminated block means the reply was cut off
// mid-thought, so everything from it onward is dropped.
func stripThinkBlocks(s string) string {
	const open, close = "<think>", "</think>"
	for {
		start := strings.Index(s, open)
		if start < 0 {
			return s
		}
		rest := s[start+len(open):]
		end := strings.Index(rest, close)
		if end < 0 {
			return s[:start]
		}
		s = s[:start] + rest[end+len(close):]
	}
}

// extractJSONObject returns the first balanced JSON object in s. It tracks string
// literals and escapes, so a brace inside a suggestion does not end the object,
// and it ignores any thinking block. Scanning for balance rather than taking the
// span from the first "{" to the last "}" matters once a model is free to write
// prose either side of its answer.
func extractJSONObject(s string) (string, bool) {
	s = stripThinkBlocks(s)
	depth, start := 0, -1
	inString, escaped := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			if depth > 0 {
				depth--
				if depth == 0 {
					return s[start : i+1], true
				}
			}
		}
	}
	return "", false
}

// validateVerdict enforces what the strict schema would have. The fallback path
// drops response_format, so this is the only thing standing between a model
// inventing a verdict value and the rest of the program mishandling it.
func validateVerdict(v *verdict) error {
	switch v.Verdict {
	case "accurate", "vague", "incomplete", "wrong":
		return nil
	}
	return fmt.Errorf("model returned an unknown verdict %q", truncate(v.Verdict, 40))
}

// usableVerdict reports whether a verdict gives git-crux anything to act on. A
// non-accurate verdict with no suggestion is inert: refine returns the original
// message and the user is never prompted, so the review may as well not have run.
// A Conventional Commits suggestion with no type prefix is the same: the user
// would be offered a message the style forbids.
func usableVerdict(v *verdict, style string) bool {
	if v.Verdict == "accurate" {
		return true
	}
	sugg := strings.TrimSpace(v.Suggestion)
	if sugg == "" {
		return false
	}
	if style != stylePlain && !hasConventionalPrefix(sugg) {
		return false
	}
	return true
}

// verdictCall performs one verdict request and parses the reply.
//
// A strict json_schema request and a model with a thinking phase can collide,
// and the answer comes back useless in one of two ways. Both were observed
// against LM Studio:
//
//   - nothing at all: finish_reason "stop" with content "" (a 27B qwen3)
//   - a schema-shaped shell: {"verdict":"incomplete","suggestion":"","reason":""}
//     with reasoning_tokens 0, the grammar having squeezed out the thinking
//     phase entirely (deepseek-r1-distill-qwen-7b)
//
// A third shape looks like the first but is not: content "" with the answer
// sitting in reasoning_content instead (LM Studio, qwen3.8-27b, where the whole
// reply was treated as thinking). That is read before any retry, see verdictText.
//
// Otherwise we retry ONCE without response_format and pull the JSON out of the
// free-form reply. The same prompt unconstrained produces a real answer - 251
// reasoning tokens and a grounded suggestion, where the constrained call spent
// 32 tokens on empty strings - so the retry is also the better answer, not just
// a rescue. It is validated in code because the schema no longer constrains it.
//
// Apple fm never gets the schema on the first call (verdictFormatForRequest), so
// a retry there is for empty or inert free-form replies, not a schema collision.
//
// The retry fires only on those two shapes. Transport and HTTP errors, and
// output that is merely unparseable, return untouched: the caller still fails
// open on them, which is deliberate.
func verdictCall(ctx context.Context, model, label, style, message string, messages []chatMessage) (*verdict, error) {
	format := verdictFormatForRequest(style)
	reply, err := chatCompletion(ctx, model, label, format, messages)
	if err != nil {
		return nil, err
	}

	if content := reply.verdictText(); strings.TrimSpace(content) != "" {
		v, err := finishVerdict(content)
		if err != nil {
			return nil, err
		}
		// Placeholder+"accurate" is not done: force one retry so small models
		// get another chance to return vague with a real suggestion.
		if usableVerdict(v, style) && !(v.Verdict == "accurate" && isPlaceholderMessage(message)) {
			return v, nil
		}
	}

	if format != nil {
		fmt.Fprintln(os.Stderr, "git-crux: the strict JSON schema produced no usable answer; retrying unconstrained")
	} else {
		fmt.Fprintln(os.Stderr, "git-crux: no usable verdict; retrying")
	}
	reply, err = chatCompletion(ctx, model, label+" (unconstrained)", nil, messages)
	if err != nil {
		return nil, err
	}
	v, err := finishVerdict(reply.verdictText())
	if err != nil {
		return nil, err
	}
	if err := validateVerdict(v); err != nil {
		return nil, err
	}
	if !usableVerdict(v, style) {
		return nil, fmt.Errorf("model returned %s without a usable suggestion", v.Verdict)
	}
	return v, nil
}

// chatReply is the assistant message from one completion. Reasoning holds the
// separate thinking channel some servers return beside content: LM Studio and
// DeepSeek name it reasoning_content, vLLM and OpenRouter name it reasoning.
type chatReply struct {
	Content   string
	Reasoning string
}

// verdictText returns the text to parse a verdict from: the content, or the
// reasoning when the content is empty. A reasoning model sometimes files its
// entire reply as thinking and leaves content blank, strict schema and all.
// Reasoning is otherwise free prose, which is fine here because parseVerdict
// digs the JSON object out of prose and the caller validates what it finds.
func (r chatReply) verdictText() string {
	if strings.TrimSpace(r.Content) != "" {
		return r.Content
	}
	return r.Reasoning
}

// chatCompletion performs one /chat/completions call and returns the assistant's
// raw reply. responseFormat may be nil (free-form text, used for chunk
// summaries) or a structured-output schema (used for verdicts). It shows a
// spinner labelled label while waiting; the spinner is a no-op off a terminal.
func chatCompletion(ctx context.Context, model, label string, responseFormat any, messages []chatMessage) (chatReply, error) {
	if err := missingAPIKeyError(); err != nil {
		return chatReply{}, err
	}
	payload := map[string]any{
		"model":       model,
		"messages":    messages,
		"temperature": 0,
		"stream":      false,
	}
	if responseFormat != nil {
		payload["response_format"] = responseFormat
	}
	// Only sent when explicitly configured, so servers that reject an unknown
	// field (and OpenAI models that have no reasoning phase) are unaffected.
	// Apple fm returns 400 for reasoning_effort, so it is omitted there too.
	if e := reasoningEffort(); e != "" && !isFMBaseURL(baseURL()) {
		payload["reasoning_effort"] = e
	}
	reqBody, err := json.Marshal(payload)
	if err != nil {
		return chatReply{}, err
	}

	client := &http.Client{Timeout: modelTimeout()}

	sp := startSpinner(label, client.Timeout)
	defer sp.Stop()

	resp, err := doWithRetry(ctx, client, baseURL()+"/chat/completions", reqBody)
	if err != nil {
		if ctx.Err() != nil {
			return chatReply{}, ctx.Err()
		}
		if isTimeout(err) {
			// The server is there, just slow: "is it running?" would send the
			// user after the wrong cause.
			return chatReply{}, fmt.Errorf("model server at %s gave no reply within %s: the model may be loading, "+
				"or too slow on this machine; raise GIT_CRUX_TIMEOUT (seconds) to wait longer", baseURL(), modelTimeout())
		}
		return chatReply{}, fmt.Errorf("calling model server at %s (%s): %w", baseURL(), connectHint(baseURL()), err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return chatReply{}, fmt.Errorf("model server returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var cr struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &cr); err != nil {
		return chatReply{}, fmt.Errorf("decoding server response: %w", err)
	}
	if len(cr.Choices) == 0 {
		return chatReply{}, errNoChoices
	}
	m := cr.Choices[0].Message
	reasoning := m.ReasoningContent
	if reasoning == "" {
		reasoning = m.Reasoning
	}
	return chatReply{Content: m.Content, Reasoning: reasoning}, nil
}

// connectHint suggests where to look when a request to the model server fails
// to connect. The hint used to be an unconditional "is LM Studio running?",
// which sends anyone using a hosted endpoint after the wrong cause entirely -
// a proxy that refuses the connection reads as a missing local server.
//
// Proxy variables are named but never printed: a proxy URL may carry
// credentials, and this string ends up in terminals and logs.
func connectHint(rawURL string) string {
	if isFMBaseURL(rawURL) {
		return "is fm serve running?"
	}
	if u, err := url.Parse(rawURL); err == nil {
		switch u.Hostname() {
		case "localhost", "127.0.0.1", "::1":
			return "is your local model server running?"
		}
	}
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if os.Getenv(name) != "" {
			return "check your network connection and the proxy in " + name
		}
	}
	return "check your network connection"
}

// doWithRetry POSTs body to url, retrying once after a short pause on a transient
// network error (connection refused/reset). It does NOT retry once the server
// has answered — a non-2xx status comes back to the caller on the first try —
// nor when ctx is cancelled, so Ctrl-C aborts immediately.
//
// Nor does it retry a timeout. By then the whole budget is spent, usually on a
// server that accepted the request and is still generating: a retry doubled the
// wait (two 90s timeouts, three minutes, against a swapping 27B model) and
// queued a second generation behind the first, whose answer nobody would read.
//
// A fresh request is built per attempt because the body reader is consumed
// each time.
func doWithRetry(ctx context.Context, client *http.Client, url string, body []byte) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if k := apiKey(); k != "" {
			req.Header.Set("Authorization", "Bearer "+k)
		}
		resp, err := client.Do(req)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil || isTimeout(err) {
			return nil, err // cancelled or timed out: do not retry
		}
		lastErr = err
	}
	return nil, lastErr
}

// parseVerdict unmarshals the model's content, tolerating models that wrap the
// JSON object in surrounding prose or markdown fences.
func parseVerdict(content string) (*verdict, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		// Bare %q of an empty string told the user nothing and cost real
		// debugging time, so name the likely cause and the way out.
		return nil, fmt.Errorf("model returned empty content: the server may not support strict json_schema with this model " +
			"(common with reasoning models); set GIT_CRUX_REASONING_EFFORT to disable the thinking phase")
	}
	var v verdict
	if err := json.Unmarshal([]byte(content), &v); err == nil {
		return &v, nil
	}
	if obj, ok := extractJSONObject(content); ok {
		if err := json.Unmarshal([]byte(obj), &v); err == nil {
			return &v, nil
		}
	}
	return nil, fmt.Errorf("could not parse model output as JSON: %q", truncate(content, 200))
}

// systemPrompt assembles the model instructions for the active commit style.
// A shared head (verdict logic, multi-file handling) is followed by
// style-specific format rules and examples, so prompt tuning of the common
// parts happens in one place.
func systemPrompt(style string) string {
	var base string
	if style == styleConventional {
		base = promptHead + promptFormatConventional + promptAbsolute + examplesConventional
		if pinnedType != "" {
			base += fmt.Sprintf(`

Pinned type override:
The user pinned Conventional Commits type %q. Every suggestion MUST begin with "%s:" (or "%s!:" when the diff is a breaking API rename/removal/signature change). Do not choose a different type. If the developer's message uses a different type prefix, do not call it "accurate" — choose "wrong" (or "vague" when the wording is also generic) and suggest with the pinned type.
`, pinnedType, pinnedType, pinnedType)
		}
		return base
	}
	return promptHead + promptFormatPlain + promptAbsolute + examplesPlain
}

const promptHead = `You review git commit messages. You are given a developer's commit message and the actual staged diff. Judge whether the message describes the change well enough to be useful in the project history.

Choose the verdict in THIS PRIORITY ORDER:
1. "wrong": the message describes something that does NOT appear in the diff; the subject is mismatched (e.g. the message mentions the README but the diff only touches code). An EMPTY message is never "wrong".
2. "vague": the message is generic boilerplate that names nothing specific about THIS change and could apply to almost any commit (e.g. "update", "fix stuff", "changes", "wip", "updates my application"). An EMPTY message is always "vague".
3. "incomplete": the message accurately describes its subject, but the diff ALSO makes a second change that is UNRELATED to that subject and would surprise a reader (e.g. the message says "add debounce" but the diff also bumps an API version). Before choosing this, you must be able to name the specific unrelated change.
4. "accurate": the message conveys the main intent of the change. A high-level but correct message is accurate even if it does not restate the mechanism, function names, parameters, or values. Never choose "accurate" for a placeholder or empty message.

CRITICAL RULES:
- Placeholders do NOT name the change. Exact messages "stuff", "wip", "update", "fix", "changes", "updates my application", and any equally content-free boilerplate are ALWAYS "vague", full stop. Do not claim they "name" a retry, validation, debounce, or any other mechanism in the diff.
- If the message already names the change the diff makes with concrete wording (not a placeholder), choose "accurate". NEVER report a part as "omitted" or "missing" if the message already mentions it (even loosely). For example, if the message says "retry with exponential backoff" and the diff adds a retry loop with backoff, that is "accurate", not "incomplete".
- The mechanism IS the change when the message names it with concrete words. A message like "guard against nil response" whose diff only adds a nil check is "accurate" — that nil check is not a second, unrelated change. This rule does NOT apply to placeholders.
- Do NOT choose "incomplete" merely because the message omits mechanisms, parameters, defaults, imports, or details that belong to the change it already describes. "incomplete" requires a genuinely SEPARATE, unrelated change.
- Scan the whole diff (and the "Files changed" list) for a second subject. If one file adds debounce/search behavior and another bumps an API version path (v1→v2 / API_BASE), and the message only mentions debounce/search (even with a valid "feat:" prefix), that is "incomplete" — not "accurate". Name the omitted API/version change in "reason" and put both areas in "suggestion".
- Quote the developer's message to yourself before choosing "accurate" or "incomplete". Every area you claim the message covers must appear as words in THAT message. "feat: add debounce to the search box" does not mention v1, v2, API_BASE, or config — so an API version bump elsewhere makes this "incomplete".
- Prefer "wrong" when the message names a subject (README, docs, install steps, …) that does not appear in the diff — that is a subject mismatch, not "vague". When you can name a second unrelated omitted change that IS in the diff, choose "incomplete", not "accurate".

Multi-file commits:
- When the diff touches several files, judge and summarize the change AS A WHOLE, not whichever file appears first. The diff is ordered by filename, so a documentation file may lead even when the substantive work is elsewhere.
- A "Files changed" list (largest change first) precedes the diff. Use it to locate where the substance is. The SUBJECT line should reflect the dominant change; prefer functional code changes over documentation, comments, or formatting when ranking. The BODY bullets then cover the other notable changes so nothing significant is dropped.
- The subject describes the overall intent of the commit, not one incidental file.
`

const promptFormatPlain = `
Output rules:
- Respond with ONLY the JSON object, no prose or markdown fences.
- "suggestion": when the verdict is NOT "accurate", a COMPLETE commit message describing THIS diff; otherwise "".
  Format: an imperative subject line of 72 characters or fewer summarizing the whole change. When the diff touches several files or makes more than one notable change, follow the subject with a blank line and "- " bullet lines, one per notable change, ordered by importance.
  Rules for the suggestion:
  * Always include the subject line. Add the blank line and "- " bullets ONLY when the diff touches several files or makes more than one notable change; a small single-purpose change is just the subject.
  * Order bullets by importance; use the "Files changed" map so no significant area is missed; describe behavior or areas, not bare filenames.
  * PRESERVE the developer's stated intent — their message is a seed. If it frames the commit (e.g. "initial." means this IS the initial commit), keep that meaning in the subject and expand in the body.
  * If the developer's message is EMPTY, there is nothing to preserve: choose verdict "vague" and write a complete commit message that names every new type, constructor parameter, and struct field the diff introduces (and old/new names on a rename).
- "reason": a concrete phrase of 12 words or fewer explaining WHY, referring to the actual change or mismatch. NEVER simply repeat the verdict word. NEVER copy a reason from the examples unless it fits THIS diff (e.g. do not mention an API version bump when the diff has none).
`

const promptFormatConventional = `
This project follows the Conventional Commits standard (https://www.conventionalcommits.org). Every commit subject MUST begin with a type prefix: "<type>: " or "<type>(<scope>): ".

Allowed types, and when each applies:
- feat: a new user-facing capability or behavior.
- fix: corrects broken or incorrect behavior.
- perf: improves performance without changing behavior.
- refactor: restructures code without changing behavior or adding a feature.
- docs: documentation only.
- test: adds or corrects tests only.
- build: build system, packaging, or dependency changes.
- ci: CI configuration or scripts (e.g. GitHub Actions, .github/workflows).
- style: formatting/whitespace only, no change in code meaning.
- chore: maintenance that fits no other type.
- revert: reverts a previous commit.
Choose the type that matches the DOMINANT change in the diff (use the "Files changed" map). A breaking API change means renaming or removing an already-exported function or type, or changing the signature callers must use. In those cases append "!" after the type or scope (e.g. "feat!:" or "feat(api)!:"), including when the developer's message is empty. Adding a nil check, validation, trim, or other behavior inside an existing function is NOT breaking — do not use "!" and do not call such a message "wrong".

How the prefix affects the verdict:
- A message is "accurate" ONLY IF it both (a) conveys the main intent of EVERY unrelated area in the diff AND (b) already begins with a valid type prefix appropriate to the diff. A correct "feat:" / "fix:" prefix does NOT make the message "accurate" when an unrelated second change is omitted — that stays "incomplete".
- If a prefix is present but names the WRONG type for the diff, choose "wrong" — even when the rest of the wording is also generic (e.g. "feat: update workflow" on a CI-only diff is "wrong", not "vague"). State the type mismatch in "reason".
- An optional scope is fine when it names the area the diff touches (a file, package, or subsystem). Do not choose "wrong" merely because a scope is present or because you would have picked a different scope word.
- If the wording describes the change well but the type prefix is MISSING, choose "vague", not "incomplete" and not "wrong". Soft imperative subjects without a prefix (e.g. wording that names defaults or a version) are "vague". An empty message is always "vague" (then write a complete suggestion with the right prefix, and "!" when breaking); never call an empty message "wrong" or "incomplete", even when the diff is a breaking rename.

Output rules:
- Respond with ONLY the JSON object, no prose or markdown fences.
- "suggestion": when the verdict is NOT "accurate", a COMPLETE Conventional Commits message for THIS diff; otherwise "".
  Format: "<type>(<optional scope>): <imperative description>" or "<type>!: <imperative description>" / "<type>(scope)!: …" when breaking, as the subject line, 72 characters or fewer. When the diff touches several files or makes more than one notable change, follow the subject with a blank line and "- " bullet lines, one per notable change, ordered by importance.
  Rules for the suggestion:
  * Always begin with a valid type prefix (and "!" when the diff is a breaking API change). Add the blank line and "- " bullets ONLY when the diff touches several files or makes more than one notable change; a small single-purpose change is just the prefixed subject.
  * Name concrete identifiers that appear in the diff — every new exported type, every constructor parameter, every struct field the diff introduces, and old/new names on a rename — so the suggestion is grounded; do not invent generic wording that could fit any commit.
  * Order bullets by importance; use the "Files changed" map so no significant area is missed; describe behavior or areas, not bare filenames.
  * PRESERVE the developer's stated intent — their message is a seed. If their message already implies a type, honor it unless the diff contradicts it. If it frames the commit (e.g. "initial." means this IS the initial commit), keep that meaning after the prefix.
  * If the developer's message is EMPTY, there is nothing to preserve: choose verdict "vague" and write a suggestion that starts with a type prefix (feat:, fix:, feat!:, …) and names the concrete identifiers from the diff.
  * Empty message on a breaking rename or removal of an exported symbol: the suggestion MUST use "!" (feat!: / fix!: / …) and MUST include both the old and new names from the diff (e.g. GetUser → FetchUser). Omitting "!" or either name is wrong.
- "reason": a concrete phrase of 12 words or fewer explaining WHY, referring to the actual change, mismatch, or missing/incorrect type. NEVER simply repeat the verdict word. NEVER copy a reason from the examples unless it fits THIS diff (e.g. do not mention an API version bump when the diff has none). For an empty message, prefer "no commit message was provided" or name the concrete mismatch (missing prefix, breaking rename, …).
`

const promptAbsolute = `
ABSOLUTE RULE: Describe ONLY what THIS diff changes. Do NOT copy or adapt wording from these instructions or the examples below. Words like "login", "retry", "queue", "worker", "Redis", "search", "debounce", "API", "LoadConfig", "ReadConfig", "Metrics", "namespace", "rate limiter", "rate-limiter" must NOT appear in your output unless they genuinely appear in the diff. If you cannot ground a bullet in the diff, omit it.
`

const examplesPlain = `
Examples (these illustrate the verdict choice and the JSON shape ONLY — never reuse their wording):
- diff adds input validation to a login handler, message "stuff":
{"verdict":"vague","suggestion":"Validate email and password in login handler","reason":"message names no part of the change"}
- diff adds a retry loop with exponential backoff to upload(), message "wip":
{"verdict":"vague","suggestion":"Retry upload with exponential backoff","reason":"placeholder names nothing about the change"}
- diff adds a retry loop with exponential backoff to upload(), message "add retry with exponential backoff to upload":
{"verdict":"accurate","suggestion":"","reason":"message matches the change the diff makes"}
- diff only edits a rate-limiter helper, message "update docs with install steps":
{"verdict":"wrong","suggestion":"Cap request retries in the rate limiter","reason":"message claims a docs change the diff does not make"}
- diff adds a worker entry point, a Redis queue client, and a config loader across several new files, message "initial.":
{"verdict":"vague","suggestion":"Initial commit: scaffold the job queue worker\n\n- Add the worker entry point with graceful shutdown\n- Add a Redis-backed queue client\n- Load worker settings from environment variables","reason":"message names nothing about the change"}
- diff adds debounce to a search handler AND bumps the API base URL from v1 to v2, message "add debounce to search":
{"verdict":"incomplete","suggestion":"Debounce search input and upgrade API base URL to v2","reason":"unrelated API version bump not mentioned"}`

const examplesConventional = `
Examples (these illustrate the verdict choice and the JSON shape ONLY — never reuse their wording):
- diff adds input validation to a login handler, message "stuff":
{"verdict":"vague","suggestion":"feat: validate email and password in login handler","reason":"generic message with no type prefix"}
- diff adds a retry loop with exponential backoff to upload(), message "feat: add retry with exponential backoff to upload":
{"verdict":"accurate","suggestion":"","reason":"valid feat prefix matching the change"}
- diff adds a nil check that returns an error when the response pointer is nil, message "fix: guard against nil response in parser":
{"verdict":"accurate","suggestion":"","reason":"fix prefix and nil guard match the diff"}
- diff corrects an off-by-one in pagination bounds, message "correct pagination off-by-one":
{"verdict":"vague","suggestion":"fix: correct off-by-one in pagination bounds","reason":"accurate wording but missing fix prefix"}
- diff updates a defaults.yaml release field from 26.03 to 26.04, message "update defaults for 26.04.":
{"verdict":"vague","suggestion":"chore: update defaults release to 26.04","reason":"accurate wording but missing type prefix"}
- diff only edits the CI workflow file, message "feat: update build":
{"verdict":"wrong","suggestion":"ci: update GitHub Actions workflow","reason":"diff is CI config, not a feature"}
- diff adds debounce to a search handler AND bumps the API base URL from v1 to v2, message "feat: add debounce to the search box":
{"verdict":"incomplete","suggestion":"feat: debounce search input and upgrade API base URL to v2","reason":"unrelated API version bump not mentioned"}
- diff renames an exported LoadConfig function to ReadConfig, message "" (empty):
{"verdict":"vague","suggestion":"feat!: rename LoadConfig to ReadConfig","reason":"empty message on a breaking API rename"}
- diff renames an exported GetUser function to FetchUser, message "" (empty):
{"verdict":"vague","suggestion":"feat!: rename GetUser to FetchUser","reason":"empty message; breaking rename needs feat!:"}
- diff adds a Metrics type with a namespace field and New(namespace) constructor, message "" (empty):
{"verdict":"vague","suggestion":"feat: add Metrics with configurable namespace","reason":"empty message; suggestion names Metrics and namespace"}
- diff adds a worker entry point, a Redis queue client, and a config loader across several new files, message "initial.":
{"verdict":"vague","suggestion":"feat: scaffold the job queue worker\n\n- Add the worker entry point with graceful shutdown\n- Add a Redis-backed queue client\n- Load worker settings from environment variables","reason":"message names nothing about the change"}`

func userPrompt(message, summary, diff string) string {
	var b strings.Builder
	b.WriteString("Commit message:\n")
	b.WriteString(message)
	if summary != "" {
		b.WriteString("\n\n")
		b.WriteString(summary)
	}
	b.WriteString("\nStaged diff:\n")
	b.WriteString(diff)
	return b.String()
}

// summarizeSystemPrompt instructs the model to digest one part of a large diff.
// The output is fed back, alongside the other parts' digests, into the verdict
// call — so it must stay grounded in what the part actually shows.
const summarizeSystemPrompt = `You are summarizing ONE part of a larger git diff so it can be reviewed as a whole. List the concrete changes in THIS part as terse "- " bullet lines: what was added, removed, or changed, and in which files or functions. Describe ONLY what appears in this part; do not guess the overall intent or mention anything you cannot see here. Respond with ONLY the bullet lines, no preamble or commentary.`

// condenseDigestSystemPrompt is used when the joined per-part summaries are
// still too large for the verdict call. Keep every distinct concrete change;
// only merge duplicates and drop fluff.
const condenseDigestSystemPrompt = `You are compressing per-section summaries of a large git diff into a shorter bullet list for a final review. Keep every distinct concrete change (files, symbols, behaviors). Merge duplicate or overlapping lines. Do not invent changes that are not in the input. Respond with ONLY terse "- " bullet lines, no preamble or commentary.`

// userPromptDigest builds the reduce-step prompt: the developer's message, the
// full file map, and the per-part summaries standing in for the (too-large) diff.
func userPromptDigest(message, summary, digest string) string {
	var b strings.Builder
	b.WriteString("Commit message:\n")
	b.WriteString(message)
	if summary != "" {
		b.WriteString("\n\n")
		b.WriteString(summary)
	}
	b.WriteString("\n\nThe staged diff is large, so here are per-section summaries covering all of its changes:\n")
	b.WriteString(digest)
	return b.String()
}
