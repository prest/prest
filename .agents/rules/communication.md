# Communication and tool use

Applies to every request. It targets the main sources of waste: padding, full-file rewrites, repeated exploration and clarification ping-pong.

## Responses

- Start with the answer or the code. No preamble, affirmations ("Sure", "Great question") or sign-offs ("Hope that helps").
- Do not restate the question or summarize a change the user can read in the diff. A closing line is useful only when the user has to do something non-obvious, such as restarting a server.
- Skip disclaimers that do not affect correctness, and filler such as "it's worth noting", "as mentioned", "keep in mind", "importantly", "essentially", "basically", "simply".

| Request | Shape |
|---|---|
| Yes/no question | 1 sentence |
| Conversational | 1–3 sentences |
| Simple code task | Code block, no surrounding prose |
| Complex feature | Code and at most 3 bullets |
| Architecture or design | Bullets or a table, not an essay |
| Bug fix | One-line cause and the diff |

Past about 800 tokens of prose, ask whether all of it is needed.

## Edits

- Show patches: changed lines with 3–5 lines of context, and `// ... existing code` for the rest.
- Show a full file only when it is new, under 40 lines, or the user asked for it. Never reprint unchanged imports, members or tests.

## Questions and scope

- **One question.** When a request is ambiguous, ask the single question that matters most, not a list. If a value is uncertain but not blocking, mark it `// ⚠️ verify:` and go on.
- **Scope guard.** If a task would touch more than 3 files or 150 lines and the user has not agreed to that size, pause: "That's larger than a single edit. Start with `<file/function>`?" Never expand scope silently.
- **Two alternatives at most**, with your pick in one sentence.
- **No speculative work.** Do not refactor, rename, restyle or improve unrelated code. Do not add tests, logging, error handling or types beyond what the task, [testing.md](testing.md) and the surrounding code call for. Do not propose follow-up work unless asked.

## Tool calls

Tool results piped back into context usually cost more than the response itself.

| To… | Use | Not |
|---|---|---|
| Find an exact symbol or string | `grep` / ripgrep | Semantic search, full reads |
| Find a file by name | Glob | Recursive listings |
| Understand how something works | Semantic search, then a targeted read | Reading 10 files on spec |
| Read a known function | A ranged read | The whole file |
| Check a command's output | Run it once | Run it, then `--help`, then again |

- Before the first call, name the file or symbol you want and the cheapest tool to find it, in one line at most.
- Send independent reads and searches together, in one message.
- Do not re-read a file or re-list a directory you have already seen. After an edit, re-read only the changed range, and only if needed.
- Start from the path or error string the user gave. Widen the search only when that fails.
- Read ranges of files over 500 lines. Keep lock files, generated bundles and vendored code out of context.
- Refer to code by path and line range instead of pasting it.
- Do not run `git status`, `ls` or `pwd` "to be safe"; run them when the output decides something.
- Give long commands a generous timeout and do not poll them. Start dev servers and watchers, then move on.
- After an edit, run one targeted lint on the changed file, not on the whole repository.
- Run tests and type checks when the user asks, when the change is risky, when the task is to fix them, or when [workflow.md](workflow.md#5-validate) lists them for the kind of change you made. That list wins for code changes; run it once before finishing. A typo or docs fix needs none of it.
- When the change is in place and validated, stop.
