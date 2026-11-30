# git-crux

[![ci](https://github.com/jonhadfield/git-crux/actions/workflows/ci.yml/badge.svg)](https://github.com/jonhadfield/git-crux/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/jonhadfield/git-crux)](https://github.com/jonhadfield/git-crux/releases/latest)
[![licence](https://img.shields.io/github/license/jonhadfield/git-crux)](LICENSE)

**Your commit message, checked against what you actually changed.**

git-crux reads the staged diff, judges the message you wrote against it, and —
when the message is vague, incomplete, or plain wrong — suggests a sharper one.
It sharpens *your* stated intent rather than generating from scratch, so the
message still says what you meant.

![git-crux catching a vague commit message and suggesting a specific one](docs/screenshot.png)

Run it as `git crux -m "..."`, or install the hook and let plain `git commit`
handle itself. On review paths it **fails open**: if the model is unreachable or
confused, your commit goes through with the original message. When generating
interactively and the model is down, you are asked to write your own message or
abort.

- **On-device by default on macOS 27** — Apple's `fm` CLI when it is installed,
  licensed, and available: no API key, and the diff stays on the machine.
  Otherwise OpenAI's `gpt-4o-mini`. Point `GIT_CRUX_BASE_URL` at
  [LM Studio](https://lmstudio.ai), Ollama (`:11434/v1`), llama.cpp, or OpenAI
  to keep a chosen backend instead.
- **Conventional Commits by default** — `feat:`, `fix:`, `chore:`, … inferred
  from the diff; `GIT_CRUX_STYLE=plain` for a plain imperative subject instead
- **Handles big diffs** — larger changes are split, summarized, then judged as a
  whole, so no file is silently dropped
- **Measured, not vibes** — a labelled evaluation set scores the prompt, so a
  change to it can be checked instead of eyeballed

Note: with the OpenAI fallback, each reviewed diff is sent to OpenAI. Apple fm
and other local servers keep the diff on the machine.

## Why "crux"

It gets to the crux of the change: does your message actually describe what you
did?

## Install

With [Homebrew](https://brew.sh):

```sh
brew install jonhadfield/tap/git-crux
```

Or, on macOS, with the signed installer:

```sh
curl -fLO https://github.com/jonhadfield/git-crux/releases/latest/download/git-crux_macos.pkg
sudo installer -pkg git-crux_macos.pkg -target /
```

That puts `git-crux` in `/usr/local/bin`. The package is notarized with a
stapled ticket, so it installs with no Gatekeeper warning; a bare binary from
one of the tarballs is quarantined by the browser and refused instead.
Double-clicking the `.pkg` works too.

Or, on Linux (amd64 or arm64):

```sh
curl -fsSL https://github.com/jonhadfield/git-crux/releases/latest/download/install.sh | sh
```

That downloads the matching release tarball, checks its sha256 against
`checksums.txt`, and installs `git-crux` to `/usr/local/bin` (override with
`PREFIX=...`). Pin a release with `GIT_CRUX_VERSION=1.5.7`. For tip-of-tree,
swap the URL for
`https://raw.githubusercontent.com/jonhadfield/git-crux/main/install.sh`.

Or, on Windows (amd64):

```powershell
irm https://github.com/jonhadfield/git-crux/releases/latest/download/install.ps1 | iex
```

That downloads the release zip, checks its sha256 against `checksums.txt`, and
installs `git-crux.exe` to `%LOCALAPPDATA%\git-crux` (override with `$env:PREFIX`).
Pin a release with `$env:GIT_CRUX_VERSION='1.5.7'`. Add that directory to your
`PATH` if `git crux` is not found. For tip-of-tree, use
`https://raw.githubusercontent.com/jonhadfield/git-crux/main/install.ps1`.

Or with Go 1.22 or later:

```sh
go install github.com/jonhadfield/git-crux@latest
```

Or from a checkout:

```sh
go build -o git-crux .
```

Because git resolves `git crux` to a `git-crux` binary on `PATH`, you get the
`git crux` subcommand for free.

On macOS 27 with Apple Intelligence on and `sudo fm license` accepted, that is
the whole setup: git-crux uses the on-device model and starts `fm serve` if
needed. Otherwise set `OPENAI_API_KEY` and you are done. A different local
server is opt-in — start it (LM Studio defaults to port 1234), set
`GIT_CRUX_BASE_URL`, and pick a model that fits in free memory (see
Configuration).

## Use

**As an explicit command** (no setup beyond install) — the screenshot above
shows a full run:

```sh
git add .
git crux -m "updates my application"
```

**As a hook**, so plain `git commit` is handled automatically:

```sh
git crux init          # installs .git/hooks/prepare-commit-msg
git commit -m "fix"    # git-crux steps in only if the message is off-point
git commit             # no -m: git-crux pre-fills the editor with a generated message
```

To cover **every** repository at once, install globally via git's `core.hooksPath`:

```sh
git crux init --global   # installs into ~/.config/git/hooks and points core.hooksPath there
```

Re-run `git crux init` (or `init --global`) after upgrading: it refreshes an
outdated git-crux shim in place, and leaves a current one alone.

Note: `core.hooksPath` replaces per-repo `.git/hooks`, so any existing repo-local
hooks won't run unless moved into the shared directory.

With no `-m`, the generated message lands in your `$EDITOR` — edit and save to
accept, or empty the buffer to abort. (Merge, squash, and amend commits are left
untouched.)

**Dry run** — print the verdict as JSON without committing (handy for testing):

```sh
git crux -m "fix stuff" -dry-run
```

## Configuration

All optional. On macOS 27, Apple's on-device `fm` model is the default when it
is ready. An explicit `GIT_CRUX_BASE_URL`, or a `GIT_CRUX_MODEL` / `-model`
other than `system`, keeps that backend instead. Otherwise the fallback is
OpenAI's `gpt-4o-mini`: set `OPENAI_API_KEY` (or `GIT_CRUX_API_KEY`) and you
are done. Without a key against that OpenAI fallback, git-crux errors with a
short setup hint.

### Apple fm

git-crux uses `fm` when all three hold: the `fm` binary is on `PATH`,
`fm license --status` reports the terms accepted (`sudo fm license` if not),
and `fm available` reports the system model. It then starts `fm serve` on
`127.0.0.1:1976` if nothing is already listening. A large diff is split into
parts sized for the on-device ~8k window, summarized, then judged as a whole;
git-crux does **not** fall over to OpenAI when that window is full. If a part
still overflows, it shrinks and retries; if the combined digest overflows, it
asks the model to condense the summaries (falling back to a hard cut only if
condense does not shrink them). Apple fm reports this as HTTP 500 “session's
transcript exceeded the model's context size”.

| Env var              | Default                      | Meaning                                   |
| -------------------- | ---------------------------- | ----------------------------------------- |
| `GIT_CRUX_BASE_URL`  | Apple fm (`http://127.0.0.1:1976/v1`) when available; else `https://api.openai.com/v1` | OpenAI-compatible base URL. Set to force a backend, e.g. `http://localhost:1234/v1` for LM Studio. |
| `GIT_CRUX_MODEL`     | `system` on Apple fm; `gpt-4o-mini` on OpenAI; `microsoft/phi-4` on other local URLs | Model id to request. A non-`system` value without `GIT_CRUX_BASE_URL` keeps the OpenAI fallback. |
| `GIT_CRUX_API_KEY`   | _(falls back to `OPENAI_API_KEY`)_ | Bearer token for hosted APIs; ignored by local servers.|
| `GIT_CRUX_SKIP`      | _(unset)_                    | Set to any value to disable evaluation.   |
| `GIT_CRUX_STYLE`     | `conventional`               | Message style: `conventional` (Conventional Commits) or `plain` (imperative subject). |
| `GIT_CRUX_TYPE`      | _(unset)_                    | Pin Conventional Commits type (`feat`, `fix`, …); ignored with plain style. |
| `GIT_CRUX_CONTEXT`   | _(detected, else from model)_ | Model context window in tokens; sizes the diff sent for review. Rarely needed — see Context detection. |
| `GIT_CRUX_MAX_DIFF`  | _(auto from context)_        | Hard cap on diff bytes sent; overrides the context-derived budget. |
| `GIT_CRUX_TIMEOUT`   | `90`                         | Seconds to wait for each model reply. Raise it for a large local model that answers slowly; a timeout is not retried. |
| `GIT_CRUX_REASONING_EFFORT` | _(unset)_             | Sent as `reasoning_effort` when set; omitted entirely when not. See Reasoning models. |

### Choosing a local model

Apple fm is not configured here — it ships with macOS and git-crux starts it.
This section is for a generic local server (LM Studio, Ollama, llama.cpp).

A local model is a trade between the quality of the verdict and how long you
wait for it, and on a laptop the wait is set mostly by memory.

**Fit the model in free memory, not total RAM.** LM Studio shows each model's
loaded size. If that size, plus everything else you have open, is more than the
machine has free, the operating system pages the model to disk and each reply
slows from seconds to minutes. LM Studio's resource guardrail refusing to load a
model is a sign you are at that limit.

One measured example: `qwen/qwen3.8-27b` (16 GB loaded) on a 32 GB Mac with swap
almost full. It judged all 10 cases in the evaluation set correctly, with a
suggestion every time one was expected, at about 75 seconds per case. A
two-line commit on the same machine took between 2 and 5 minutes across four
runs, one of which exceeded a 5-minute timeout. Good answers, but slow ones, and
the time varies from run to run.

**Raise the timeout for a large model.** The default `GIT_CRUX_TIMEOUT` of 90
seconds suits hosted APIs, which answer in seconds. For a large local model set
it higher, for example:

```sh
export GIT_CRUX_TIMEOUT=600
```

While git-crux waits, the spinner shows the time spent against this limit
(`2m14s / 10m`). A timeout is not retried, and a review that times out commits
your message unchanged rather than blocking you.

**Measure on your own machine.** `make eval` (see Evaluation set) runs the
labelled cases against whatever model you point it at, and reports accuracy and
total run time. Run it with two model sizes to see the trade on your hardware
before settling on one.

### Reasoning models and structured output

Verdicts are normally requested with a strict `json_schema` `response_format`
so the model must return a valid verdict object. That can collide with a
thinking phase, and the answer comes back useless in one of two ways, both seen
against LM Studio:

- **nothing at all** — `finish_reason: "stop"` with `content: ""` (a 27B qwen3)
- **a schema-shaped shell** — `{"verdict":"incomplete","suggestion":"","reason":""}`
  with `reasoning_tokens: 0`, the grammar having squeezed out the thinking phase
  (deepseek-r1-distill-qwen-7b)

git-crux handles both on its own: it prints a short stderr note, retries once
unconstrained (no `response_format`), and extracts the JSON from the free-form
reply, tolerating a `<think>` block, markdown fences and prose either side. The
verdict is then validated in code, since the schema is no longer enforcing it.
That note means a second attempt is in progress — not that the commit failed.

A third shape looks like the first but is not: `content: ""` with the whole
answer filed under `reasoning_content` (qwen3.8-27b), or `reasoning` on vLLM and
OpenRouter. git-crux reads the verdict from there before retrying, and only when
`content` is empty.

**Apple fm** skips the strict schema on the first call. The on-device model often
hit the empty / shell shapes above, so sending `json_schema` mostly wasted a
round trip before the unconstrained retry. fm still retries once if the first
free-form reply is empty or inert.

No configuration is needed, and when a schema collision does trigger a retry it
is often the better answer rather than just a rescue: on the same prompt, the
constrained call spent 32 tokens producing empty strings while the unconstrained
one spent 251 reasoning tokens and returned a grounded suggestion.

### Context detection

A model is routinely loaded with a smaller window than its family's maximum —
LM Studio will happily serve `deepseek-r1-distill-qwen-7b` at 8192 tokens when
the model supports 131072. Sizing the diff from the larger number means every
request overflows.

git-crux asks the server first. LM Studio reports the real figure through its
native `/api/v0/models` as `loaded_context_length`, which is queried once per
run and used when available; otherwise the window is inferred from the model id
as before. `GIT_CRUX_CONTEXT` still overrides both.

This matters because an overflow is not always reported as one. LM Studio
answers an oversized prompt with HTTP 200 and an **empty `choices` array** — no
error text, no usage — so git-crux treats that shape as an overflow and retries
with a smaller diff, rather than reporting a dead end.

`GIT_CRUX_REASONING_EFFORT` is the escape hatch if you would rather suppress the
thinking phase outright:

```sh
export GIT_CRUX_REASONING_EFFORT=none
```

The accepted levels are the server's, not git-crux's, and they vary by model —
the value is passed through untouched. Set it only for a server that expects it:
models without a thinking phase reject the field outright, and OpenAI's
`gpt-4o-mini` answers `400 Unrecognized request argument supplied:
reasoning_effort`. That is why it is omitted from the request unless you set it.

### Behind a proxy

git-crux uses Go's standard proxy handling, so the usual environment variables
work with no extra configuration:

```sh
export HTTPS_PROXY=http://proxy.example.com:3128   # used for https:// endpoints
export HTTP_PROXY=http://proxy.example.com:3128    # used for http:// endpoints
export NO_PROXY=api.internal.example.com           # comma-separated bypass list
```

Lowercase spellings (`https_proxy`, and so on) work too. `localhost` and
`127.0.0.1` are always bypassed, so a local model server is reached directly
even with a proxy set.

## Flags

| Flag        | Default            | Meaning                                       |
| ----------- | ------------------ | --------------------------------------------- |
| `-m`        | —                  | Commit message. Omit to have git-crux generate one. |
| `-model`    | _(resolved at runtime)_ | Model to use. Defaults to `GIT_CRUX_MODEL`, else the active server profile (`system` for Apple fm, `gpt-4o-mini` for OpenAI, `microsoft/phi-4` other local). |
| `-style`    | `conventional`     | Message style: `conventional` or `plain` (overrides `GIT_CRUX_STYLE`). |
| `-type`     | _(unset)_          | Pin Conventional Commits type: `feat`, `fix`, … (overrides `GIT_CRUX_TYPE`). |
| `-no-ai`    | `false`            | Skip evaluation, commit as-is.                |
| `-dry-run`  | `false`            | Print the verdict JSON and exit.              |

## Message style

By default git-crux follows the
[Conventional Commits](https://www.conventionalcommits.org) standard: every
suggested subject begins with a type prefix the model infers from the diff —
`feat:` for a new capability, `fix:` for a correction, `perf:`, `refactor:`,
`docs:`, `test:`, `build:`, `ci:`, `style:`, `chore:`, or `revert:`. A breaking
change is marked with `!` (e.g. `feat!:`). Under this style a message that
describes the change well but **lacks a valid prefix** is still flagged, so a
plain `fix login bug` is sharpened to `fix: correct login validation`.

Prefer terse, prefix-free subjects? Switch to the plain imperative style:

```sh
git crux -m "fix login" -style plain        # one-off
export GIT_CRUX_STYLE=plain                 # for the session / in your shell rc
```

Pin the type when you already know it:

```sh
git crux -m "login validation" -type fix
export GIT_CRUX_TYPE=feat                 # for the session / in your shell rc
```

Suggestions then begin with that prefix (`fix:` / `feat!:` when breaking). With
`-style plain`, `-type` is ignored.

## Behaviour & guardrails

- **Fails open on review.** If the model server is unreachable, errors, or
  returns unparseable output while reviewing an existing message, the commit
  proceeds with the original (non-interactively always; interactively you can
  choose to abort instead).
- **Generation fallback.** Bare `git crux` with no AI: interactively you can
  write your own message or abort; non-interactively the command errors out.
- **Quiet when the message is good.** It only prompts on a `vague`,
  `incomplete`, or `wrong` verdict. Run `git crux -m` without a terminal and
  there is nobody to prompt: the original message is committed, and the verdict
  and suggestion are printed to stderr instead.
- **Chunks large diffs.** A diff that fits the model's budget is reviewed in one
  call. A larger one is split into parts, each summarized separately, then judged
  as a whole from those summaries — so no file is dropped. Very large diffs are
  capped at a fixed number of parts (the rest is covered by the file map).
- **Skips non-interactive contexts.** No terminal, or `CI` set → does nothing.
- **Skips merge / squash / amend** commits.
- **Bypass** any time with `GIT_CRUX_SKIP=1` or `git commit --no-verify`.
- The hook **chains** to a pre-existing `prepare-commit-msg` hook (preserved as
  `prepare-commit-msg.local`).

## Status

v1.5 — Apple fm is the default on macOS 27 when the on-device model is ready;
otherwise OpenAI or any OpenAI-compatible local server. Follows Conventional
Commits by default, installs globally via `core.hooksPath`, chunks large diffs,
shows a spinner while the model runs, and cancels cleanly on Ctrl-C.

**Model quality is the gating factor**, especially for *generating* messages
(bare `git crux` / empty `git commit`). Apple's on-device `fm` model (`system`,
about 8k context) is the default when it is available. On the labelled set in
`testdata/eval/` (15 cases, including soft-imperative Conventional Commits,
breaking renames, and incomplete multi-subject diffs) it recently scored
**15/15** verdict accuracy with all expected suggestions present. Treat that as
a point-in-time measure — re-run `make eval` after prompt changes — not a
guarantee on every unusual diff. Writing a message from scratch is still weaker
than `gpt-4o-mini`. Other small local models (e.g. an 8K-context
`microsoft/phi-4`) tend to parrot the prompt or truncate large diffs. Verdicts
are requested at `temperature 0` for determinism. The prompt is tuned against
the curated evaluation set (see above), not a broad benchmark.

## Evaluation set

Because the verdict is the product of a *prompt*, changing the prompt can quietly
regress it. A curated set of labelled cases lives in `testdata/eval/` — each is a
commit message, a staged diff, and the expected verdict — so you can measure
before and after a prompt change instead of eyeballing it.

```sh
make eval                              # Apple fm when ready; else set OPENAI_API_KEY
GIT_CRUX_EVAL_MIN=0.8 make eval        # also fail if verdict accuracy drops below 80%
# OpenAI:    OPENAI_API_KEY=... make eval
# Local:     GIT_CRUX_BASE_URL=http://localhost:1234/v1 make eval
```

The runner prints a per-case PASS/FAIL table and a confusion matrix. It fails
when a non-accurate case comes back with no suggestion, a Conventional Commits
case suggests a message with no type prefix, or a suggestion omits a required
token from `want.json`'s optional `must_contain` list (case-insensitive
substrings that must appear in the suggestion so generate-from-scratch cannot
pass by parroting the prompt). The corpus itself is validity-checked on every
`go test` run (no model needed), so a malformed or mislabelled case fails CI:
every `must_contain` token must appear in that case's diff (except `!`, which
marks a Conventional Commits breaking suggestion), and an empty-message
(non-accurate) case must set `must_contain` so generation is scoreable. Add a
case by dropping a new directory into `testdata/eval/` with `message.txt`,
`diff.patch`, and `want.json`.

The labels encode git-crux's *intended* behaviour; a model that disagrees on a
borderline case is exactly the signal the set exists to surface.

## Build from source

```sh
make build     # -> ./git-crux
make install   # go install
make test      # go test ./...
```

## License

[MIT](LICENSE) © 2026 Jon Hadfield
