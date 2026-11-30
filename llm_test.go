package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestContextTokensKnownModel(t *testing.T) {
	cases := map[string]int{
		"microsoft/phi-4":     16384,
		"Phi-4-mini":          16384, // case-insensitive substring match
		"qwen2.5-coder:7b":    32768,
		"llama-3.1-8b":        131072,
		"llama-3-8b-instruct": 8192,
		"gpt-4o":              128000,
		"system":              8192,
	}
	for model, want := range cases {
		if got := contextTokens(model); got != want {
			t.Errorf("contextTokens(%q) = %d, want %d", model, got, want)
		}
	}
}

func TestContextTokensUnknownModel(t *testing.T) {
	if got := contextTokens("some-obscure-model"); got != defaultContextTokens {
		t.Errorf("unknown model = %d, want default %d", got, defaultContextTokens)
	}
}

func TestContextTokensEnvOverride(t *testing.T) {
	t.Setenv("GIT_CRUX_CONTEXT", "4096")
	if got := contextTokens("microsoft/phi-4"); got != 4096 {
		t.Errorf("env override = %d, want 4096", got)
	}
}

func TestDiffBudgetScalesWithModel(t *testing.T) {
	loadedContext = contextCache{}
	t.Setenv("GIT_CRUX_CONTEXT", "")
	t.Setenv("GIT_CRUX_MAX_DIFF", "")
	small := diffBudget("phi-3")  // 4096 ctx → small-window cap
	large := diffBudget("gpt-4o") // 128000 ctx
	if small >= large {
		t.Errorf("budget did not scale: small(phi-3)=%d large(gpt-4o)=%d", small, large)
	}
	if small != smallContextDiffCap {
		t.Errorf("phi-3 budget = %d, want small-context cap %d", small, smallContextDiffCap)
	}
	if large > maxDiffCharsCeil {
		t.Errorf("large budget %d above ceiling %d", large, maxDiffCharsCeil)
	}
}

func TestDiffBudgetFloorAndCeiling(t *testing.T) {
	loadedContext = contextCache{}
	t.Setenv("GIT_CRUX_MAX_DIFF", "")
	t.Setenv("GIT_CRUX_CONTEXT", "1000") // tiny ≤8k window → small-context cap, not the large-window floor
	if got := diffBudget("anything"); got != smallContextDiffCap {
		t.Errorf("tiny context = %d, want small-context cap %d", got, smallContextDiffCap)
	}
	t.Setenv("GIT_CRUX_CONTEXT", "128000")
	if got := diffBudget("gpt-4o"); got != maxDiffCharsCeil {
		t.Errorf("huge context = %d, want ceiling %d", got, maxDiffCharsCeil)
	}
}

func TestDiffBudgetEnvOverrideWins(t *testing.T) {
	t.Setenv("GIT_CRUX_MAX_DIFF", "5000")
	t.Setenv("GIT_CRUX_CONTEXT", "128000") // ignored when MAX_DIFF is set
	if got := diffBudget("gpt-4o"); got != 5000 {
		t.Errorf("GIT_CRUX_MAX_DIFF override = %d, want 5000", got)
	}
}

func TestEnvIntRejectsJunk(t *testing.T) {
	t.Setenv("GIT_CRUX_CONTEXT", "not-a-number")
	if _, ok := envInt("GIT_CRUX_CONTEXT"); ok {
		t.Error("envInt accepted non-numeric value")
	}
	t.Setenv("GIT_CRUX_CONTEXT", "-5")
	if _, ok := envInt("GIT_CRUX_CONTEXT"); ok {
		t.Error("envInt accepted non-positive value")
	}
}

func TestIsContextOverflow(t *testing.T) {
	overflow := []string{
		"model server returned 400 Bad Request: context length exceeded",
		"n_keep: 9700 >= n_ctx: 8192",
		"prompt has too many tokens for the maximum context",
		"The session's transcript exceeded the model's context size.",
		"model server returned 400 Bad Request: The session's transcript exceeded the model's context size.",
		// Apple fm returns this as HTTP 500 with a JSON body — the shape users see
		// when a chunked review overfills the on-device 8k window.
		`model server returned 500 Internal Server Error: {"error":{"code":"500","message":"The session's transcript exceeded the model's context size.","type":"server_error"}}`,
	}
	for _, m := range overflow {
		if !isContextOverflow(errString(m)) {
			t.Errorf("expected overflow detection for %q", m)
		}
	}
	other := []string{"connection refused", "model returned no choices", "500 Internal Server Error: boom"}
	for _, m := range other {
		if isContextOverflow(errString(m)) {
			t.Errorf("misclassified %q as overflow", m)
		}
	}
}

func TestShrinkOverflowInput(t *testing.T) {
	if next, ok := shrinkOverflowInput(strings.Repeat("x", 9000)); !ok || next != 4500 {
		t.Errorf("9000 → next=%d ok=%v, want 4500 true", next, ok)
	}
	// Near the old minDiffChars floor: must still shrink, not bump back up.
	if next, ok := shrinkOverflowInput(strings.Repeat("x", 4023)); !ok || next != 2011 {
		t.Errorf("4023 → next=%d ok=%v, want 2011 true", next, ok)
	}
	if _, ok := shrinkOverflowInput(strings.Repeat("x", minOverflowRetryChars)); ok {
		t.Error("at minOverflowRetryChars must not retry")
	}
}

// Apple fm's 8k window cannot swallow the old ~20KB chunks sized at 3 chars/token.
// The budget for `system` must stay small enough that a single summarize call fits.
func TestDiffBudgetFitsAppleFM(t *testing.T) {
	loadedContext = contextCache{}
	t.Setenv("GIT_CRUX_CONTEXT", "")
	t.Setenv("GIT_CRUX_MAX_DIFF", "")
	t.Setenv("GIT_CRUX_BASE_URL", "")
	got := diffBudget(fmModel)
	if got != smallContextDiffCap {
		t.Errorf("Apple fm diffBudget = %d, want small-context cap %d", got, smallContextDiffCap)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// TestEvaluateRetriesOnOverflow drives the whole-diff path against a server that
// rejects the first prompt with a context-length 400, then accepts the halved
// retry — proving the budget self-corrects to the model's real context. The diff
// is kept under the budget so it takes evaluateWhole, not the chunked path.
func TestEvaluateRetriesOnOverflow(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"the number of tokens exceeds context length (n_ctx: 8192)"}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"verdict\":\"vague\",\"suggestion\":\"x\",\"reason\":\"y\"}"}}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)

	// Single file, ~18KB: under phi-4's 32KB budget (so evaluateWhole runs) but
	// large enough that one halving still clears the floor.
	diff := "diff --git a/f.go b/f.go\n--- a/f.go\n+++ b/f.go\n@@ -0,0 +1 @@\n" + strings.Repeat("+line\n", 3000)
	v, err := evaluate(context.Background(), "msg", diff, "microsoft/phi-4", stylePlain)
	if err != nil {
		t.Fatalf("expected success after retry, got %v", err)
	}
	if calls < 2 {
		t.Fatalf("expected at least one retry, got %d call(s)", calls)
	}
	if v.Verdict != "vague" {
		t.Errorf("verdict = %q, want vague", v.Verdict)
	}
}

// When the combine step overflows (Apple fm's "session's transcript exceeded"
// after many part summaries), evaluateChunked must condense the digest and
// retry rather than surfacing the 500 to the user.
func TestEvaluateChunkedRetriesCombineOverflow(t *testing.T) {
	var verdictCalls, condenseCalls int
	// Long per-part summaries so the joined digest overflows the combine step.
	longSummary := strings.Repeat("- changed thing in a large area of the codebase\n", 200)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		// Condense prompts also say "per-section summaries"; match them first.
		if strings.Contains(s, "Compress these per-section summaries") {
			condenseCalls++
			io.WriteString(w, `{"choices":[{"message":{"content":"- changed thing a\n- changed thing b\n- changed thing c"}}]}`)
			return
		}
		if strings.Contains(s, "json_schema") || strings.Contains(s, "per-section summaries") {
			verdictCalls++
			if verdictCalls == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				io.WriteString(w, `{"error":{"code":"500","message":"The session's transcript exceeded the model's context size.","type":"server_error"}}`)
				return
			}
			io.WriteString(w, `{"choices":[{"message":{"content":"{\"verdict\":\"vague\",\"suggestion\":\"feat: x\",\"reason\":\"y\"}"}}]}`)
			return
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, longSummary)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_MAX_DIFF", "200")

	diff := makeFileDiff("a.go", 80) + makeFileDiff("b.go", 80) + makeFileDiff("c.go", 80)
	v, err := evaluate(context.Background(), "msg", diff, "gpt-4o", styleConventional)
	if err != nil {
		t.Fatalf("expected combine overflow to recover, got %v", err)
	}
	if verdictCalls < 2 {
		t.Fatalf("expected combine retry, got %d verdict call(s)", verdictCalls)
	}
	if condenseCalls < 1 {
		t.Fatalf("expected digest condense before retry, got %d condense call(s)", condenseCalls)
	}
	if v.Verdict != "vague" {
		t.Errorf("verdict = %q, want vague", v.Verdict)
	}
}

// If condensing fails to shrink the digest, evaluateChunked falls back to a
// hard cut so combine overflow still recovers.
func TestEvaluateChunkedHardCutsWhenCondenseDoesNotShrink(t *testing.T) {
	var verdictCalls, condenseCalls int
	longSummary := strings.Repeat("- changed thing in a large area of the codebase\n", 200)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		if strings.Contains(s, "Compress these per-section summaries") {
			condenseCalls++
			// Echo a still-huge list so len(condensed) is not smaller.
			fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, longSummary+longSummary)
			return
		}
		if strings.Contains(s, "json_schema") || strings.Contains(s, "per-section summaries") {
			verdictCalls++
			if verdictCalls == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				io.WriteString(w, `{"error":{"code":"500","message":"The session's transcript exceeded the model's context size.","type":"server_error"}}`)
				return
			}
			io.WriteString(w, `{"choices":[{"message":{"content":"{\"verdict\":\"vague\",\"suggestion\":\"feat: x\",\"reason\":\"y\"}"}}]}`)
			return
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, longSummary)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_MAX_DIFF", "200")

	diff := makeFileDiff("a.go", 80) + makeFileDiff("b.go", 80) + makeFileDiff("c.go", 80)
	v, err := evaluate(context.Background(), "msg", diff, "gpt-4o", styleConventional)
	if err != nil {
		t.Fatalf("expected hard-cut fallback to recover, got %v", err)
	}
	if condenseCalls < 1 {
		t.Fatalf("expected a condense attempt, got %d", condenseCalls)
	}
	if verdictCalls < 2 {
		t.Fatalf("expected combine retry after hard cut, got %d verdict call(s)", verdictCalls)
	}
	if v.Verdict != "vague" {
		t.Errorf("verdict = %q, want vague", v.Verdict)
	}
}

// TestEvaluateChunkedFlow forces the chunked path with a tiny budget and proves
// the map-reduce shape: several summarize calls (no schema) feed one final
// verdict call (with schema), whose result is returned.
func TestEvaluateChunkedFlow(t *testing.T) {
	var summarizeCalls, verdictCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "json_schema") {
			verdictCalls++
			io.WriteString(w, `{"choices":[{"message":{"content":"{\"verdict\":\"vague\",\"suggestion\":\"feat: x\",\"reason\":\"y\"}"}}]}`)
			return
		}
		summarizeCalls++
		io.WriteString(w, `{"choices":[{"message":{"content":"- changed thing"}}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_MAX_DIFF", "200") // tiny budget → force chunking

	// Three files, each on its own chunk under the 200-byte budget.
	diff := makeFileDiff("a.go", 80) + makeFileDiff("b.go", 80) + makeFileDiff("c.go", 80)
	v, err := evaluate(context.Background(), "msg", diff, "gpt-4o", styleConventional)
	if err != nil {
		t.Fatalf("chunked evaluate failed: %v", err)
	}
	if summarizeCalls < 2 {
		t.Errorf("expected multiple summarize calls, got %d", summarizeCalls)
	}
	if verdictCalls != 1 {
		t.Errorf("expected exactly one verdict call, got %d", verdictCalls)
	}
	if v.Verdict != "vague" || v.Suggestion != "feat: x" {
		t.Errorf("unexpected verdict: %+v", v)
	}
}

// TestEvaluateNoRetryOnOtherErrors ensures a non-context error fails fast.
func TestEvaluateNoRetryOnOtherErrors(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "boom")
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)

	if _, err := evaluate(context.Background(), "msg", "diff --git a/f b/f\n+x\n", "microsoft/phi-4", stylePlain); err == nil {
		t.Fatal("expected error")
	}
	if calls != 1 {
		t.Errorf("expected no retry, got %d calls", calls)
	}
}

// TestParseVerdict covers the messy shapes a local model may wrap its JSON in:
// bare object, markdown fences, and surrounding prose.
func TestParseVerdict(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    verdict
	}{
		{
			name:    "bare object",
			content: `{"verdict":"vague","suggestion":"Do the thing","reason":"too generic"}`,
			want:    verdict{"vague", "Do the thing", "too generic"},
		},
		{
			name:    "markdown fenced",
			content: "```json\n{\"verdict\":\"accurate\",\"suggestion\":\"\",\"reason\":\"matches\"}\n```",
			want:    verdict{"accurate", "", "matches"},
		},
		{
			name:    "wrapped in prose",
			content: `Sure! Here is the verdict: {"verdict":"wrong","suggestion":"Fix it","reason":"mismatch"} Hope that helps.`,
			want:    verdict{"wrong", "Fix it", "mismatch"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseVerdict(c.content)
			if err != nil {
				t.Fatalf("parseVerdict(%q) errored: %v", c.content, err)
			}
			if *got != c.want {
				t.Errorf("parseVerdict(%q) = %+v, want %+v", c.content, *got, c.want)
			}
		})
	}
}

func TestParseVerdictRejectsNonJSON(t *testing.T) {
	if _, err := parseVerdict("I cannot help with that."); err == nil {
		t.Error("expected error for content with no JSON object")
	}
}

// TestEvaluateRetriesOnTransientNetworkError drops the first connection before
// any response (a transport error), then answers the retry — proving a one-off
// network blip self-heals rather than failing the whole evaluation.
func TestEvaluateRetriesOnTransientNetworkError(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("ResponseWriter is not a Hijacker")
			}
			conn, _, _ := hj.Hijack()
			conn.Close() // no response → client sees a transport error
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"verdict\":\"accurate\",\"suggestion\":\"\",\"reason\":\"ok\"}"}}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)

	v, err := evaluate(context.Background(), "msg", "diff --git a/f b/f\n+x\n", "gpt-4o", stylePlain)
	if err != nil {
		t.Fatalf("expected success after transient retry, got %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected exactly 2 calls (1 fail + 1 retry), got %d", calls)
	}
	if v.Verdict != "accurate" {
		t.Errorf("verdict = %q, want accurate", v.Verdict)
	}
}

func TestCommitStyle(t *testing.T) {
	t.Run("flag wins over env", func(t *testing.T) {
		t.Setenv("GIT_CRUX_STYLE", "conventional")
		if got := commitStyle("plain"); got != stylePlain {
			t.Errorf("flag override = %q, want %q", got, stylePlain)
		}
	})
	t.Run("env when no flag", func(t *testing.T) {
		t.Setenv("GIT_CRUX_STYLE", "plain")
		if got := commitStyle(""); got != stylePlain {
			t.Errorf("env value = %q, want %q", got, stylePlain)
		}
	})
	t.Run("default is conventional", func(t *testing.T) {
		t.Setenv("GIT_CRUX_STYLE", "")
		if got := commitStyle(""); got != styleConventional {
			t.Errorf("default = %q, want %q", got, styleConventional)
		}
	})
	t.Run("unknown falls back to default", func(t *testing.T) {
		t.Setenv("GIT_CRUX_STYLE", "")
		if got := commitStyle("emoji"); got != defaultStyle {
			t.Errorf("unknown style = %q, want default %q", got, defaultStyle)
		}
	})
	t.Run("case-insensitive", func(t *testing.T) {
		t.Setenv("GIT_CRUX_STYLE", "")
		if got := commitStyle("Plain"); got != stylePlain {
			t.Errorf("mixed case = %q, want %q", got, stylePlain)
		}
	})
}

func TestCommitType(t *testing.T) {
	t.Run("flag wins over env", func(t *testing.T) {
		t.Setenv("GIT_CRUX_TYPE", "fix")
		if got := commitType("feat"); got != "feat" {
			t.Errorf("flag override = %q, want feat", got)
		}
	})
	t.Run("env when no flag", func(t *testing.T) {
		t.Setenv("GIT_CRUX_TYPE", "chore")
		if got := commitType(""); got != "chore" {
			t.Errorf("env value = %q, want chore", got)
		}
	})
	t.Run("strips suffix punctuation", func(t *testing.T) {
		t.Setenv("GIT_CRUX_TYPE", "")
		if got := commitType("feat:"); got != "feat" {
			t.Errorf("feat: = %q, want feat", got)
		}
		if got := commitType("fix!"); got != "fix" {
			t.Errorf("fix! = %q, want fix", got)
		}
	})
	t.Run("unknown ignored", func(t *testing.T) {
		t.Setenv("GIT_CRUX_TYPE", "")
		if got := commitType("banana"); got != "" {
			t.Errorf("unknown = %q, want empty", got)
		}
	})
	t.Run("empty default", func(t *testing.T) {
		t.Setenv("GIT_CRUX_TYPE", "")
		if got := commitType(""); got != "" {
			t.Errorf("default = %q, want empty", got)
		}
	})
}

func TestForceTypePrefix(t *testing.T) {
	if got := forceTypePrefix("feat", "Add a logger"); got != "feat: Add a logger" {
		t.Errorf("plain subject = %q", got)
	}
	if got := forceTypePrefix("fix", "chore: correct off-by-one"); got != "fix: correct off-by-one" {
		t.Errorf("replace type = %q", got)
	}
	if got := forceTypePrefix("feat", "chore!: rename Foo to Bar"); got != "feat!: rename Foo to Bar" {
		t.Errorf("preserve breaking = %q", got)
	}
	if got := forceTypePrefix("docs", "feat(api): update README\n\n- Note the flag"); got != "docs: update README\n\n- Note the flag" {
		t.Errorf("scoped + body = %q", got)
	}
}

func TestClampPinnedType(t *testing.T) {
	v := &verdict{Verdict: "vague", Suggestion: "chore: add Metrics"}
	clampPinnedType(styleConventional, "feat", v)
	if v.Suggestion != "feat: add Metrics" {
		t.Errorf("suggestion = %q, want feat prefix", v.Suggestion)
	}
	plain := &verdict{Verdict: "vague", Suggestion: "Add a logger"}
	clampPinnedType(stylePlain, "feat", plain)
	if plain.Suggestion != "Add a logger" {
		t.Errorf("plain style must ignore pin, got %q", plain.Suggestion)
	}
	accurate := &verdict{Verdict: "accurate", Suggestion: ""}
	clampPinnedType(styleConventional, "feat", accurate)
	if accurate.Suggestion != "" {
		t.Errorf("accurate empty suggestion must stay empty, got %q", accurate.Suggestion)
	}
}

// TestSystemPromptStyle confirms each style injects its own format rules: the
// conventional prompt names the standard and the type vocabulary; the plain one
// does neither.
func TestSystemPromptPinnedType(t *testing.T) {
	pinnedType = "feat"
	t.Cleanup(func() { pinnedType = "" })
	got := systemPrompt(styleConventional)
	if !strings.Contains(got, `Pinned type override`) || !strings.Contains(got, `"feat"`) {
		t.Fatalf("conventional prompt missing pinned type override:\n%s", got)
	}
	plain := systemPrompt(stylePlain)
	if strings.Contains(plain, "Pinned type override") {
		t.Fatal("plain prompt must not include pinned type override")
	}
}

func TestSystemPromptStyle(t *testing.T) {
	conv := systemPrompt(styleConventional)
	if !strings.Contains(conv, "Conventional Commits") {
		t.Error("conventional prompt missing the standard's name")
	}
	for _, typ := range []string{"feat:", "fix:", "chore:", "refactor:"} {
		if !strings.Contains(conv, typ) {
			t.Errorf("conventional prompt missing type %q", typ)
		}
	}
	if !strings.Contains(conv, `choose "vague", not "incomplete"`) {
		t.Error("conventional prompt should say a missing type prefix is vague, not incomplete")
	}
	if !strings.Contains(conv, `"verdict":"incomplete"`) {
		t.Error("conventional examples should include an incomplete case")
	}
	if !strings.Contains(conv, "starts with a type prefix") {
		t.Error("conventional prompt should require a type prefix when generating from an empty message")
	}
	if !strings.Contains(conv, "mechanism IS the change") {
		t.Error("prompt should treat a named mechanism as the change, not an unrelated second change")
	}
	if !strings.Contains(conv, "Placeholders do NOT name the change") {
		t.Error("prompt should reject placeholder messages as vague")
	}
	if !strings.Contains(conv, "second unrelated omitted change") {
		t.Error("prompt should prefer incomplete when a second unrelated change is omitted")
	}
	if !strings.Contains(conv, `does NOT make the message "accurate"`) {
		t.Error("conventional prompt should say a type prefix does not fix incomplete")
	}
	if !strings.Contains(conv, "feat: add debounce to the search box") {
		t.Error("conventional examples should include the incomplete search-box case")
	}
	if !strings.Contains(conv, "feat!:") {
		t.Error("conventional prompt should require ! for breaking API changes")
	}
	if !strings.Contains(conv, `MUST use "!"`) {
		t.Error("conventional prompt should require ! on empty-message breaking renames")
	}
	if !strings.Contains(conv, "NEVER copy a reason from the examples") {
		t.Error("prompt should forbid parroting example reasons onto unrelated diffs")
	}
	if !strings.Contains(conv, "constructor parameter") {
		t.Error("conventional prompt should require grounding suggestions in diff identifiers")
	}
	if !strings.Contains(conv, `empty message is always "vague"`) {
		t.Error("conventional prompt should keep empty messages as vague, not wrong")
	}
	if !strings.Contains(conv, "optional scope is fine") {
		t.Error("conventional prompt should accept a reasonable optional scope")
	}
	plain := systemPrompt(stylePlain)
	if strings.Contains(plain, "Conventional Commits") {
		t.Error("plain prompt should not mention Conventional Commits")
	}
	if !strings.Contains(plain, "constructor parameter") {
		t.Error("plain prompt should require grounding empty generates in diff identifiers")
	}
	// Both styles share the verdict vocabulary.
	for _, p := range []string{conv, plain} {
		if !strings.Contains(p, `"incomplete"`) {
			t.Error("prompt missing shared verdict vocabulary")
		}
	}
}

func TestDefaultProfileWithKey(t *testing.T) {
	t.Setenv("GIT_CRUX_BASE_URL", "")
	t.Setenv("GIT_CRUX_MODEL", "")
	t.Setenv("GIT_CRUX_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "sk-test")
	if got := baseURL(); got != defaultBaseURL {
		t.Errorf("baseURL with key = %q, want %q", got, defaultBaseURL)
	}
	if got := modelName(); got != defaultModel {
		t.Errorf("modelName with key = %q, want %q", got, defaultModel)
	}
}

func TestDefaultProfileWithoutKey(t *testing.T) {
	// OpenAI remains the default even with no key; the request path then fails
	// with a clear missing-key error instead of assuming a local server.
	t.Setenv("GIT_CRUX_BASE_URL", "")
	t.Setenv("GIT_CRUX_MODEL", "")
	t.Setenv("GIT_CRUX_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	if got := baseURL(); got != defaultBaseURL {
		t.Errorf("baseURL without key = %q, want %q", got, defaultBaseURL)
	}
	if got := modelName(); got != defaultModel {
		t.Errorf("modelName without key = %q, want %q", got, defaultModel)
	}
	if err := missingAPIKeyError(); err == nil {
		t.Fatal("expected missingAPIKeyError when OpenAI is default and no key is set")
	}
}

func TestMissingAPIKeySkippedForLocal(t *testing.T) {
	t.Setenv("GIT_CRUX_BASE_URL", localBaseURL)
	t.Setenv("GIT_CRUX_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	if err := missingAPIKeyError(); err != nil {
		t.Errorf("local base URL should not require a key, got %v", err)
	}
}

func TestExplicitLocalURLKeepsLocalModel(t *testing.T) {
	// A user with a key who points at a local server should still get the local
	// model default, not gpt-4o-mini sent to localhost.
	t.Setenv("GIT_CRUX_BASE_URL", "http://localhost:1234/v1")
	t.Setenv("GIT_CRUX_MODEL", "")
	t.Setenv("OPENAI_API_KEY", "sk-test")
	if got := modelName(); got != localModel {
		t.Errorf("modelName with explicit local URL = %q, want %q", got, localModel)
	}
}

func TestConnectHint(t *testing.T) {
	// A local endpoint means a missing local server, whatever the proxy says:
	// localhost is bypassed by Go's proxy handling, so the proxy is irrelevant.
	t.Setenv("HTTPS_PROXY", "http://proxy.example.com:3128")
	for _, url := range []string{
		"http://localhost:1234/v1",
		"http://127.0.0.1:1234/v1",
		"http://[::1]:1234/v1",
	} {
		if got, want := connectHint(url), "is your local model server running?"; got != want {
			t.Errorf("connectHint(%q) = %q, want %q", url, got, want)
		}
	}

	// A hosted endpoint with a proxy configured: name the variable to check,
	// never its value, which may carry credentials.
	got := connectHint("https://api.openai.com/v1")
	if want := "check your network connection and the proxy in HTTPS_PROXY"; got != want {
		t.Errorf("proxied hosted endpoint = %q, want %q", got, want)
	}
	if strings.Contains(got, "proxy.example.com") {
		t.Errorf("hint leaks the proxy value: %q", got)
	}
	if strings.Contains(got, "LM Studio") {
		t.Errorf("hosted endpoint should not mention LM Studio: %q", got)
	}
}

func TestConnectHintNoProxy(t *testing.T) {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		t.Setenv(name, "")
	}
	if got, want := connectHint("https://api.openai.com/v1"), "check your network connection"; got != want {
		t.Errorf("connectHint = %q, want %q", got, want)
	}
}

func TestStripThinkBlocks(t *testing.T) {
	cases := map[string]string{
		"<think>weighing it up</think>{\"verdict\":\"vague\"}": "{\"verdict\":\"vague\"}",
		"a<think>one</think>b<think>two</think>c":              "abc",
		"no thinking here": "no thinking here",
		// Unterminated: the reply was cut off mid-thought, so drop the tail.
		"before<think>never closed": "before",
	}
	for in, want := range cases {
		if got := stripThinkBlocks(in); got != want {
			t.Errorf("stripThinkBlocks(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExtractJSONObject(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"bare", `{"a":1}`, `{"a":1}`},
		{"fenced", "```json\n{\"a\":1}\n```", `{"a":1}`},
		{"prose either side", `Here you go: {"a":1} hope that helps`, `{"a":1}`},
		{"after think block", "<think>hmm {not json}</think>\n{\"a\":1}", `{"a":1}`},
		{"nested", `{"a":{"b":2}}`, `{"a":{"b":2}}`},
		// A brace inside a string must not end the object, and a trailing "}"
		// in prose must not extend it - the old first-{ to last-} span did both.
		{"brace in string", `{"suggestion":"fix: handle } in input"} then prose}`, `{"suggestion":"fix: handle } in input"}`},
		{"escaped quote", `{"reason":"says \"done\" but isn't"}`, `{"reason":"says \"done\" but isn't"}`},
	}
	for _, c := range cases {
		got, ok := extractJSONObject(c.in)
		if !ok || got != c.want {
			t.Errorf("%s: extractJSONObject(%q) = %q, %v; want %q, true", c.name, c.in, got, ok, c.want)
		}
	}
	if _, ok := extractJSONObject("no object here"); ok {
		t.Error("expected no object")
	}
	if _, ok := extractJSONObject(`{"unclosed": 1`); ok {
		t.Error("unbalanced object should not parse")
	}
}

func TestParseVerdictEmptyContentExplainsItself(t *testing.T) {
	_, err := parseVerdict("   ")
	if err == nil {
		t.Fatal("expected an error for empty content")
	}
	for _, want := range []string{"empty content", "json_schema", "GIT_CRUX_REASONING_EFFORT"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestValidateVerdict(t *testing.T) {
	for _, ok := range []string{"accurate", "vague", "incomplete", "wrong"} {
		if err := validateVerdict(&verdict{Verdict: ok}); err != nil {
			t.Errorf("validateVerdict(%q) = %v, want nil", ok, err)
		}
	}
	if err := validateVerdict(&verdict{Verdict: "probably fine"}); err == nil {
		t.Error("expected an error for an invented verdict")
	}
}

func TestReasoningEffortOnlyWhenSet(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		bodies = append(bodies, body)
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"verdict\":\"accurate\",\"suggestion\":\"\",\"reason\":\"ok\"}"}}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)

	t.Setenv("GIT_CRUX_REASONING_EFFORT", "")
	if _, err := verdictCall(context.Background(), "m", "l", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, present := bodies[0]["reasoning_effort"]; present {
		t.Error("reasoning_effort must be omitted when the env var is unset")
	}

	t.Setenv("GIT_CRUX_REASONING_EFFORT", "none")
	if _, err := verdictCall(context.Background(), "m", "l", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if got := bodies[1]["reasoning_effort"]; got != "none" {
		t.Errorf("reasoning_effort = %v, want \"none\"", got)
	}
}

// The bug this fixes: a strict json_schema request answered with empty content.
func TestEmptyContentFallsBackExactlyOnce(t *testing.T) {
	var calls []bool // whether each request carried response_format
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		_, structured := body["response_format"]
		calls = append(calls, structured)
		if structured {
			fmt.Fprint(w, `{"choices":[{"message":{"content":""}}]}`) // the observed failure
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"<think>pondering</think>\n`+"```"+`json\n{\"verdict\":\"vague\",\"suggestion\":\"feat: add x\",\"reason\":\"generic\"}\n`+"```"+`"}}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_REASONING_EFFORT", "")

	v, err := verdictCall(context.Background(), "m", "l", "", "", nil)
	if err != nil {
		t.Fatalf("expected the fallback to recover, got %v", err)
	}
	if v.Verdict != "vague" || v.Suggestion != "feat: add x" {
		t.Errorf("got %+v", v)
	}
	if len(calls) != 2 || !calls[0] || calls[1] {
		t.Errorf("want exactly 2 calls (structured, then unconstrained), got %v", calls)
	}
}

func TestEmptyContentRetriedOnlyOnce(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		fmt.Fprint(w, `{"choices":[{"message":{"content":""}}]}`) // empty both times
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_REASONING_EFFORT", "")

	if _, err := verdictCall(context.Background(), "m", "l", "", "", nil); err == nil {
		t.Fatal("expected an error when both attempts come back empty")
	}
	if n != 2 {
		t.Errorf("made %d requests, want exactly 2", n)
	}
}

// A transport-level failure must not trigger the fallback: the retry is for
// empty content only, and genuine errors still fail open in the caller.
func TestHTTPErrorDoesNotFallBack(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "boom")
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)

	if _, err := verdictCall(context.Background(), "m", "l", "", "", nil); err == nil {
		t.Fatal("expected the server error to surface")
	}
	if n != 1 {
		t.Errorf("made %d requests, want 1 (no fallback on HTTP errors)", n)
	}
}

func TestUsableVerdict(t *testing.T) {
	cases := []struct {
		v     verdict
		style string
		want  bool
	}{
		{verdict{Verdict: "accurate", Suggestion: ""}, styleConventional, true},
		{verdict{Verdict: "vague", Suggestion: "feat: x"}, styleConventional, true},
		{verdict{Verdict: "vague", Suggestion: "Add a logger"}, styleConventional, false},
		{verdict{Verdict: "vague", Suggestion: "Add a logger"}, stylePlain, true},
		{verdict{Verdict: "incomplete", Suggestion: ""}, styleConventional, false},
		{verdict{Verdict: "wrong", Suggestion: "   "}, styleConventional, false},
	}
	for _, c := range cases {
		if got := usableVerdict(&c.v, c.style); got != c.want {
			t.Errorf("usableVerdict(%+v, %q) = %v, want %v", c.v, c.style, got, c.want)
		}
	}
}

func TestClampEmptyMessage(t *testing.T) {
	v := &verdict{Verdict: "accurate", Suggestion: "feat: add a logger", Reason: "valid feat prefix matching the change"}
	clampEmptyMessage("", v)
	if v.Verdict != "vague" {
		t.Errorf("empty message: verdict = %q, want vague", v.Verdict)
	}
	if v.Suggestion != "feat: add a logger" {
		t.Errorf("empty message: suggestion was rewritten to %q", v.Suggestion)
	}

	wrong := &verdict{Verdict: "wrong", Suggestion: "feat!: rename GetUser to FetchUser", Reason: "prefix lacks !"}
	clampEmptyMessage("", wrong)
	if wrong.Verdict != "vague" {
		t.Errorf("empty+wrong: verdict = %q, want vague", wrong.Verdict)
	}
	if wrong.Suggestion != "feat!: rename GetUser to FetchUser" {
		t.Errorf("empty+wrong: suggestion rewritten to %q", wrong.Suggestion)
	}

	kept := &verdict{Verdict: "accurate", Suggestion: "", Reason: "matches"}
	clampEmptyMessage("feat: add a logger", kept)
	if kept.Verdict != "accurate" {
		t.Errorf("non-empty message: verdict = %q, want accurate", kept.Verdict)
	}
}

func TestClampPlaceholderMessage(t *testing.T) {
	v := &verdict{Verdict: "accurate", Suggestion: "", Reason: "names the retry"}
	clampPlaceholderMessage("wip", v)
	if v.Verdict != "vague" {
		t.Errorf("wip: verdict = %q, want vague", v.Verdict)
	}
	inc := &verdict{Verdict: "incomplete", Suggestion: "Retry send", Reason: "retry not mentioned"}
	clampPlaceholderMessage("wip", inc)
	if inc.Verdict != "vague" {
		t.Errorf("wip+incomplete: verdict = %q, want vague", inc.Verdict)
	}
	concrete := &verdict{Verdict: "accurate", Suggestion: "", Reason: "ok"}
	clampPlaceholderMessage("add retry with backoff", concrete)
	if concrete.Verdict != "accurate" {
		t.Errorf("concrete message should stay accurate, got %q", concrete.Verdict)
	}
}

func TestClampEmptyMessageFromIncomplete(t *testing.T) {
	v := &verdict{Verdict: "incomplete", Suggestion: "feat!: rename GetUser to FetchUser", Reason: "parroted example"}
	clampEmptyMessage("", v)
	if v.Verdict != "vague" {
		t.Errorf("empty+incomplete: verdict = %q, want vague", v.Verdict)
	}
}

func TestClampParrotedReason(t *testing.T) {
	renameDiff := "diff --git a/api.go b/api.go\n-func GetUser\n+func FetchUser\n"
	v := &verdict{Reason: "unrelated API version bump not mentioned"}
	clampParrotedReason("", renameDiff, v)
	if v.Reason != "no commit message was provided" {
		t.Errorf("empty+parrot: reason = %q", v.Reason)
	}
	kept := &verdict{Reason: "unrelated API version bump not mentioned"}
	versionDiff := "export const API_BASE = '/api/v2'\n"
	clampParrotedReason("feat: debounce", versionDiff, kept)
	if kept.Reason != "unrelated API version bump not mentioned" {
		t.Errorf("version diff should keep reason, got %q", kept.Reason)
	}
}

func TestHasConventionalPrefix(t *testing.T) {
	yes := []string{"feat: x", "fix(api): y", "chore!: z", "feat(api)!: w"}
	for _, s := range yes {
		if !hasConventionalPrefix(s) {
			t.Errorf("%q should count as prefixed", s)
		}
	}
	no := []string{"Add a logger", "feature: x", "feat", ""}
	for _, s := range no {
		if hasConventionalPrefix(s) {
			t.Errorf("%q should not count as prefixed", s)
		}
	}
}

func TestVerdictResponseFormatFor(t *testing.T) {
	conv := fmt.Sprint(verdictResponseFormatFor(styleConventional))
	if !strings.Contains(conv, "type prefix") {
		t.Error("conventional schema should require a type prefix")
	}
	if !strings.Contains(conv, "feat!:") {
		t.Error("conventional schema should mention breaking API changes")
	}
	if !strings.Contains(conv, "constructor parameter") {
		t.Error("conventional schema should require grounded identifiers")
	}
	plain := fmt.Sprint(verdictResponseFormatFor(stylePlain))
	if strings.Contains(plain, "type prefix") {
		t.Error("plain schema should not require a type prefix")
	}
	if !strings.Contains(plain, "constructor parameter") {
		t.Error("plain schema should require grounded identifiers")
	}
}

func TestVerdictFormatForRequestSkipsAppleFM(t *testing.T) {
	t.Setenv("GIT_CRUX_BASE_URL", fmBaseURL)
	if got := verdictFormatForRequest(styleConventional); got != nil {
		t.Errorf("Apple fm format = %#v, want nil", got)
	}

	t.Setenv("GIT_CRUX_BASE_URL", "http://127.0.0.1:1234/v1")
	if got := verdictFormatForRequest(styleConventional); got == nil {
		t.Fatal("non-fm local server should still get the strict schema")
	}
}

// The second failure shape: the schema is satisfied but the fields are empty,
// which is what deepseek-r1-distill-qwen-7b returns under LM Studio.
func TestEmptyFieldsFallsBack(t *testing.T) {
	var calls []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		_, structured := body["response_format"]
		calls = append(calls, structured)
		if structured {
			fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"reason\":\"\",\"suggestion\":\"\",\"verdict\":\"incomplete\"}"}}]}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"verdict\":\"vague\",\"suggestion\":\"feat: add sum function\",\"reason\":\"generic\"}"}}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_REASONING_EFFORT", "")

	v, err := verdictCall(context.Background(), "m", "l", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if v.Suggestion != "feat: add sum function" {
		t.Errorf("got %+v, want the unconstrained answer", v)
	}
	if len(calls) != 2 || !calls[0] || calls[1] {
		t.Errorf("want structured then unconstrained, got %v", calls)
	}
}

// When both the schema call and the unconstrained retry return a non-accurate
// verdict with an empty suggestion, surface an error rather than an inert
// verdict the caller would treat as a successful review.
func TestUnconstrainedEmptySuggestionErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"verdict\":\"wrong\",\"suggestion\":\"\",\"reason\":\"readme claim\"}"}}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_REASONING_EFFORT", "")

	_, err := verdictCall(context.Background(), "m", "l", stylePlain, "", nil)
	if err == nil {
		t.Fatal("expected error when unconstrained retry has no suggestion")
	}
	if !strings.Contains(err.Error(), "usable suggestion") {
		t.Errorf("got %v, want usable-suggestion error", err)
	}
}

// An accurate verdict legitimately carries no suggestion; it must not retry.
func TestAccurateDoesNotFallBack(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"verdict\":\"accurate\",\"suggestion\":\"\",\"reason\":\"describes the change\"}"}}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_REASONING_EFFORT", "")

	v, err := verdictCall(context.Background(), "m", "l", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if v.Verdict != "accurate" || n != 1 {
		t.Errorf("verdict=%q after %d requests; want accurate after 1", v.Verdict, n)
	}
}

// LM Studio answers an oversized prompt with HTTP 200 and an empty choices
// array: no error text to match on, so the overflow has to be inferred from
// the shape of the reply or the halving retry never runs.
func TestNoChoicesCountsAsContextOverflow(t *testing.T) {
	if !isContextOverflow(errNoChoices) {
		t.Error("errNoChoices must be treated as a context overflow")
	}
	if !isContextOverflow(fmt.Errorf("wrapped: %w", errNoChoices)) {
		t.Error("a wrapped errNoChoices must still be recognised")
	}
	if isContextOverflow(errors.New("connection refused")) {
		t.Error("an unrelated error must not be treated as an overflow")
	}
}

func TestNoChoicesSurfacesAsErrNoChoices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[]}`) // exactly what LM Studio returns
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_REASONING_EFFORT", "")

	_, err := chatCompletion(context.Background(), "m", "l", nil, nil)
	if !errors.Is(err, errNoChoices) {
		t.Fatalf("got %v, want errNoChoices", err)
	}
	if !strings.Contains(err.Error(), "context") {
		t.Errorf("the message should point at the context window, got %q", err)
	}
}

func TestLoadedContextTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v0/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// max_context_length is the model's theoretical maximum and must be
		// ignored; loaded_context_length is what the server can actually take.
		fmt.Fprint(w, `{"data":[
			{"id":"other","state":"loaded","max_context_length":131072,"loaded_context_length":4096},
			{"id":"m","state":"loaded","max_context_length":131072,"loaded_context_length":8192}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL+"/v1")

	loadedContext = contextCache{}
	if got := loadedContextTokens("m"); got != 8192 {
		t.Errorf("loadedContextTokens = %d, want 8192 (not the 131072 maximum)", got)
	}

	// contextTokens must prefer the probe over the guess from the model id...
	loadedContext = contextCache{}
	t.Setenv("GIT_CRUX_MODEL", "m")
	if got := contextTokens("m"); got != 8192 {
		t.Errorf("contextTokens = %d, want the probed 8192", got)
	}
	// ...but an explicit override still wins over both.
	loadedContext = contextCache{}
	t.Setenv("GIT_CRUX_CONTEXT", "2048")
	if got := contextTokens("m"); got != 2048 {
		t.Errorf("contextTokens = %d, want the explicit 2048", got)
	}
}

func TestLoadedContextTokensFallsBackQuietly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"m","state":"not-loaded","max_context_length":131072}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL+"/v1")

	loadedContext = contextCache{}
	if got := loadedContextTokens("m"); got != 0 {
		t.Errorf("an unloaded model must probe to 0, got %d", got)
	}
	loadedContext = contextCache{}
	if got := loadedContextTokens("absent"); got != 0 {
		t.Errorf("an unknown model must probe to 0, got %d", got)
	}
	// The guess is then used, unchanged from before this feature existed.
	loadedContext = contextCache{}
	if got := contextTokens("microsoft/phi-4"); got != 16384 {
		t.Errorf("contextTokens = %d, want the 16384 guess", got)
	}
}

// A hosted endpoint must not be probed: /api/v0/models cannot succeed there and
// the request would only add latency to every run.
func TestOpenAIIsNotProbed(t *testing.T) {
	t.Setenv("GIT_CRUX_BASE_URL", "https://api.openai.com/v1")
	loadedContext = contextCache{}
	start := time.Now()
	if got := loadedContextTokens("gpt-4o-mini"); got != 0 {
		t.Errorf("got %d, want 0", got)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("took %v; api.openai.com should be skipped without a request", elapsed)
	}
}

// Observed against LM Studio with qwen3.8-27b: content "" and the complete,
// schema-shaped answer filed under reasoning_content. It should be read on the
// first call, with no unconstrained retry.
func TestVerdictReadFromReasoningContent(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"","reasoning_content":"{\"reason\": \"missing type prefix for build change\", \"suggestion\": \"build: update gateway to v1.1.39\", \"verdict\": \"vague\"}","tool_calls":[]},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_REASONING_EFFORT", "")

	v, err := verdictCall(context.Background(), "m", "l", "", "", nil)
	if err != nil {
		t.Fatalf("expected the verdict from reasoning_content, got %v", err)
	}
	if v.Verdict != "vague" || v.Suggestion != "build: update gateway to v1.1.39" {
		t.Errorf("got %+v", v)
	}
	if n != 1 {
		t.Errorf("want 1 call, got %d", n)
	}
}

// Servers that name the field "reasoning" (vLLM, OpenRouter) are read the same way.
func TestVerdictReadFromReasoningField(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"","reasoning":"The message is fine. {\"verdict\":\"accurate\",\"suggestion\":\"\",\"reason\":\"ok\"}"}}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_REASONING_EFFORT", "")

	v, err := verdictCall(context.Background(), "m", "l", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if v.Verdict != "accurate" {
		t.Errorf("got %+v", v)
	}
}

// Content wins when both are present: the reasoning is only the model's
// working, and may contain draft JSON it later rejected.
func TestContentPreferredOverReasoning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"verdict\":\"accurate\",\"suggestion\":\"\",\"reason\":\"ok\"}","reasoning_content":"{\"verdict\":\"wrong\",\"suggestion\":\"draft\",\"reason\":\"first thought\"}"}}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_REASONING_EFFORT", "")

	v, err := verdictCall(context.Background(), "m", "l", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if v.Verdict != "accurate" {
		t.Errorf("got %+v, want the content's verdict", v)
	}
}

// Chunk summaries must not fall back to reasoning: it would put the model's
// thinking into the digest the final verdict is judged against.
func TestSummaryIgnoresReasoning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"","reasoning_content":"Let me look at this diff..."}}]}`)
	}))
	defer srv.Close()
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_REASONING_EFFORT", "")

	got, err := summarizeChunk(context.Background(), "diff", "m", 1, 1, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Errorf("summary = %q, want empty", got)
	}
}

func TestModelTimeout(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want time.Duration
	}{
		{"", defaultTimeout},
		{"300", 300 * time.Second},
		{" 45 ", 45 * time.Second},
		{"0", defaultTimeout},
		{"-5", defaultTimeout},
		{"2m", defaultTimeout}, // whole seconds only; a typo must not disable the limit
	} {
		t.Setenv("GIT_CRUX_TIMEOUT", tc.env)
		if got := modelTimeout(); got != tc.want {
			t.Errorf("GIT_CRUX_TIMEOUT=%q: got %s, want %s", tc.env, got, tc.want)
		}
	}
}

// A timeout used to be retried like a refused connection, doubling the wait and
// leaving the server generating a second answer nobody would read.
func TestTimeoutIsNotRetried(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select { // a server still generating when the client gives up
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	t.Setenv("GIT_CRUX_BASE_URL", srv.URL)
	t.Setenv("GIT_CRUX_REASONING_EFFORT", "")
	t.Setenv("GIT_CRUX_TIMEOUT", "1")

	_, err := chatCompletion(context.Background(), "m", "l", nil, nil)
	if err == nil {
		t.Fatal("expected a timeout error")
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server saw %d requests, want 1", n)
	}
	// Name the knob, and do not suggest the server is down: it answered the
	// connection, it just had not replied yet.
	for _, want := range []string{"no reply within 1s", "GIT_CRUX_TIMEOUT"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "running?") {
		t.Errorf("error %q should not ask whether the server is running", err)
	}
}

// A refused connection is still retried once: that is the transient case the
// retry exists for.
func TestRefusedConnectionIsRetried(t *testing.T) {
	var attempts int
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		attempts++
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	})}

	_, err := doWithRetry(context.Background(), client, "http://localhost:1234/v1/chat/completions", nil)
	if err == nil {
		t.Fatal("expected a connection error")
	}
	if attempts != 2 {
		t.Errorf("got %d attempts, want 2", attempts)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
