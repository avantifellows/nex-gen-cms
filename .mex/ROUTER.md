---
name: router
description: Session bootstrap and navigation hub. Read at the start of every session before any task. Contains project state, routing table, and behavioural contract.
edges:
  - target: context/architecture.md
    condition: when working on system design, integrations, or understanding how components connect
  - target: context/stack.md
    condition: when working with specific technologies, libraries, or making tech decisions
  - target: context/conventions.md
    condition: when writing new code, reviewing code, or unsure about project patterns
  - target: context/decisions.md
    condition: when making architectural choices or understanding why something is built a certain way
  - target: context/setup.md
    condition: when setting up the dev environment or running the project for the first time
  - target: patterns/INDEX.md
    condition: when starting a task — check the pattern index for a matching pattern file
  - target: context/auth.md
    condition: when working on login, sessions, roles, route guards, or the Postgres user store
  - target: context/deployment.md
    condition: when deploying, changing AWS/Terraform infra, CI/CD, or release operations
last_updated: 2026-12-18
---

# Session Bootstrap

If you haven't already read `AGENTS.md`, read it now — it contains the project identity, non-negotiables, and commands.

Then read this file fully before doing anything else in this session.

## Current Project State

**Working:**
- Google OAuth login (`avantifellows.org`) + role-based access (viewer/editor/admin) backed by
  `cms_user_permission`; `DEV_LOGIN_EMAIL` bypass for local/E2E.
- Content CRUD for chapters, topics, concepts, resources, tests, problems, skills, tags, exams via the
  db-service API + `go-cache` (generic `Service[T]`).
- Problem editor math templates include a piecewise/cases insert via the existing MathLive editor.
- Problem editor images can be kept inline with surrounding labels/text via the image toolbar; editor
  surfaces are resizable, keep the preview size in sync, and stay within the page card; add/edit
  problem pages use full width.
- `CreateProblem`/`CreateProblems`/`UpdateProblem` do the duplicate check themselves before saving: they
  call db-service's `"problems/similar-search"` with each language's question text and options extracted from
  the same payload, plus `curriculum_id` (via `Problem.ResolvedCurriculumID()`, read from the payload's
  `curriculum_grades[0]`) so a look-alike in an unrelated curriculum no longer blocks a save
  (`UpdateProblem` also excludes the problem's own id from the results, since its own saved text
  otherwise self-matches at ~100%). Matches → respond `409` + render `duplicate_problems_modal.html`
  instead of saving. The frontend injects that modal; "Save Anyway" re-POSTs/PATCHes the same payload
  with `?confirmDuplicates=true`, which skips the check. No matches → saves directly, same as before.
- Server-rendered HTML + HTMX UI; Tailwind v4 styling (built from `input.css`; generated CSS not committed).
- Tests list screen: a Subject filter for Chapter Tests (`Test.ChapterTestSubjectID`, applied client-side
  via each row's `data-subject-id` - never round-trips to the server).
- The add/edit-test Sequence dropdown marks sequence numbers already used for the chosen
  Program/Type Code/Year (a checkmark suffix, sourced from db-service's `resources/test-sequences`
  endpoint via a new `GetTestSequenceOptions` fragment handler) and stays disabled until all three
  are chosen.
- Add/Edit Test screen's chapter dropdown (Question Bank tab) shows `<code> - <name>` per chapter, not
  just the name, so users who know the chapter code can find it directly. The Question Bank loads a
  chapter's problems on its own (`/api/question-bank/problems`); its topic dropdown is an optional filter
  that starts at "All Topics".
- Problems are scoped to a **chapter** (required) with zero or more **topics** (optional, may belong to other
  chapters). The Problems tab lives on the chapter screen (2nd tab, 10 rows at a time via the
  `infinite-scroll` extension, optional single-topic filter). Add/edit/copy pick topics from a checklist
  (`/api/topics?view=checklist`) plus a picker for other chapters' topics; copy keeps the original's topics and
  lands on the destination chapter's Problems tab; move changes the chapter only and never touches topics;
  the problem screen lists all of a problem's topics. The Problems tab and the Question Bank both send the
  selected `curriculum_id` to db-service, so a chapter shared by several curricula only lists problems of the
  selected curriculum. Concepts still belong to topics only (topic screen
  Concepts tab). The topic screen has no Problems tab, and the legacy single `Problem.TopicID` is gone.
- **Bulk upload of problems from a PDF** (chapter Problems tab -> Add New Problem -> Bulk Upload): the PDF goes to
  `internal/extraction`, which splits it into 2-page chunks and reads them in a background `Jobs` entry (in memory,
  polled every 5s) with Amazon Bedrock (Claude Haiku 5.5 via the India inference profile; credentials from the
  AWS default chain, none = the screen says it is not set up). Printed answer keys are applied, the model solves
  only unanswered problems, figures are cropped out of the pages (OpenDataLoader + `pdftoppm`; optional). The
  result screen lets the user fix each problem's type, then `/chapter/bulk-upload/save` starts a background
  save (polled via `/chapter/bulk-upload/save/progress` every 3s): duplicate checks with `problems/similar-search`
  run 6 at a time, the rest go to db-service `resources/problems/batch` in slices of 25, tagged "needs
  verification". See `context/architecture.md`.
- Review Comments box on the edit problem screen (`type_params.review_comments`): a non-empty comment puts the
  locked tag "needs production intervention" on the problem (client-side, `input_tags.html`); the chapter
  Problems tab has "Needs verification only" and "Needs production intervention only" filters (client-side, row
  `data-*` values) and a badge for each tag.
- Edit Test has a "Test Configuration" link that changes a test's curriculum-grades, test type and exam. It
  opens the Add Test dialog (`add_test_modal.html`; `AddTestDialogData.Mode` is `configuration`, with `new` and
  `copy` the other modes) in place over the edit screen, with no history entry. A different exam or test type
  checks the problems on screen against the new rule (`POST /tests/validate-test`, then `validateProblemRows`)
  and blocks Confirm on conflicts. Confirm only changes the page (`applyTestConfiguration`): the pending choice
  sits in the hidden `test-configuration-store` input beside the saved one, and a changed exam or type resets
  instructions, duration and marks to the new rule. Nothing is sent until Save, whose PATCH carries the held type
  and exam, and `curriculum_grades` only when they changed. The edit screen has no test type dropdown any more.
- Question paper / answer sheet / combined PDF generation via headless Chrome (chromedp + MathJax).
- Admin user management (`/admin/users`), move/copy of resources & problems.
- Generated test PDFs are cached in S3 by content hash (`TestsHandler.DownloadPdf` + the `storage.PdfStore`
  type) — a repeat download redirects to a presigned URL instead of re-rendering via chromedp; optional,
  `AWS_S3_BUCKET` unset just disables it. See `context/decisions.md` and
  `patterns/generate-pdf.md`.
- AWS deploy via Terraform + GitHub Actions (staging on `main`, prod on `release`).
- Go unit tests (cmd, config, views) + Playwright E2E (home/chapters); `go build`/`go test` green.

**Not yet built / partial:**
- Sorting is inconsistent: chapters/topics are server-managed, tests are client-managed (sessionStorage) — not unified.
- E2E coverage is thin (only a few specs); most flows are untested.
- Failed saves of a bulk upload cannot be retried on the screen (upload again); the reading job lives in
  process memory, so a server restart loses unsaved results.
- No job queue/scheduler (the bulk-upload reader is an in-memory goroutine job, no persistence), no general file/object storage (problem images are still inlined as base64) —
  S3 is used narrowly for the PDF cache only. No cache beyond in-process `go-cache` for content data.

**Known issues:**
- db-service endpoint strings are inconsistent about leading slashes (`"chapter"` vs `"/skill"`) — watch for double/missing slashes.
- The `go-cache` list can go stale (5m TTL) if a mutation bypasses `Service[T]`'s cache update.
- PDFs depend on a Chrome binary + system fonts being present (Playwright Chromium on EC2); missing either breaks PDFs.
- A fresh clone has no styles until `npm run build:css` runs.

## Routing Table

Load the relevant file based on the current task. Always load `context/architecture.md` first if not already in context this session.

| Task type | Load |
|-----------|------|
| Understanding how the system works | `context/architecture.md` |
| Working with a specific technology | `context/stack.md` |
| Writing or reviewing code | `context/conventions.md` |
| Making a design decision | `context/decisions.md` |
| Setting up or running the project | `context/setup.md` |
| Login, sessions, roles, or the user store | `context/auth.md` |
| Deploying, infra, CI/CD, or release ops | `context/deployment.md` |
| Any specific task | Check `patterns/INDEX.md` for a matching pattern |

## Behavioural Contract

For every task, follow this loop:

1. **CONTEXT** — Load the relevant context file(s) from the routing table above. Check `patterns/INDEX.md` for a matching pattern. If one exists, follow it. Narrate what you load: "Loading architecture context..."
2. **BUILD** — Do the work. If a pattern exists, follow its Steps. If you are about to deviate from an established pattern, say so before writing any code — state the deviation and why.
3. **VERIFY** — Load `context/conventions.md` and run the Verify Checklist item by item. State each item and whether the output passes. Do not summarise — enumerate explicitly.
4. **DEBUG** — If verification fails or something breaks, check `patterns/INDEX.md` for a debug pattern. Follow it. Fix the issue and re-run VERIFY.
5. **GROW** — After meaningful work, run this binary checklist:
   - **Ground:** What changed in reality? Name the changed behavior, system, command, dependency, or workflow.
   - **Record:** If project state changed, update the "Current Project State" section above. If documented facts changed, update the relevant `context/` file surgically.
   - **Orient:** If this task can recur and no pattern exists, create one in `patterns/` using `patterns/README.md`, then add it to `patterns/INDEX.md`. If a pattern exists but you learned a gotcha, update it.
   - **Write:** Bump `last_updated` in every scaffold file you changed. If the why matters, run `mex log --type decision "<what changed and why>"` or `mex log "<note>"`.
