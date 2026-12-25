---
name: decisions
description: Key architectural and technical decisions with reasoning. Load when making design choices or understanding why something is built a certain way.
triggers:
  - "why do we"
  - "why is it"
  - "decision"
  - "alternative"
  - "we chose"
edges:
  - target: context/architecture.md
    condition: when a decision relates to system structure
  - target: context/stack.md
    condition: when a decision relates to technology choice
  - target: context/auth.md
    condition: when a decision relates to login, roles, or the user store
  - target: context/deployment.md
    condition: when a decision affects build-at-deploy, infra, or release flow
last_updated: 2026-11-20
---

# Decisions

<!-- HOW TO USE THIS FILE:
     Each decision follows the format below.
     When a decision changes: DO NOT delete the old entry.
     Mark it as superseded, add the new entry above it.
     The history must be preserved — this is the event clock. -->

## Decision Log

### Server-side rendering with HTMX, not a SPA
**Date:** 2024-10-18
**Status:** Active
**Decision:** The UI is server-rendered `html/template` returning HTML fragments, enhanced by HTMX for
partial swaps. No JSON API for the browser, no client framework.
**Reasoning:** A small content-management UI maintained by a backend-leaning team; HTMX keeps state on
the server and avoids a separate frontend build/runtime.
**Alternatives considered:** React/Vue SPA (rejected — extra build, duplicated models, more moving parts).
**Consequences:** Handlers return HTML, not JSON. New screens mean new templates + a render call.
Client logic stays thin (`web/static/js`). Tailwind classes live in templates.

### Generic `Service[T]` for all content access
**Date:** 2024-10-18
**Status:** Active
**Decision:** One generic `services.Service[T]` provides cache-coordinated CRUD over the db-service API
for every model, rather than a hand-written service per entity.
**Reasoning:** Every content type has the same shape (list/get/add/update/archive with a TTL cache).
Generics collapse that into one tested implementation.
**Alternatives considered:** Per-model services (rejected — repetitive, drift-prone).
**Consequences:** Adding a content type needs no new service code — register `NewService[models.X]` in DI
and write a handler. The trade-off: callers pass endpoint strings + cache keys + predicate funcs, so
those must be kept consistent per handler.

### Two data sources — db-service API for content, Postgres only for auth
**Date:** 2026-05-21
**Status:** Active
**Decision:** Content lives behind the db-service REST API; the CMS connects to Postgres **only** to read
and manage the `cms_user_permission` table.
**Reasoning:** The db-service owns the content schema; the CMS owns nothing but its own user/role list.
Splitting keeps content ownership clear and avoids duplicating db-service logic.
**Alternatives considered:** Querying content tables directly in Postgres (rejected — bypasses db-service
ownership and validation).
**Consequences:** Never write content SQL here. Auth is the only `database/sql` usage (`db.CmsUserRepo`).

### Google OAuth + role-based access (viewer/editor/admin)
**Date:** 2026-05-21
**Status:** Active
**Decision:** Login is Google OIDC restricted to the `avantifellows.org` hosted domain; authorization is
role-based (`viewer` < `editor` < `admin`) with roles stored in `cms_user_permission` and carried in a
signed `cms_session` JWT cookie. Routes are guarded by `editor(...)`/`admin(...)` wrappers.
**Reasoning:** Real per-user accounts + revocable, role-scoped access; the org already uses Google Workspace.
**Alternatives considered:** Shared username/password basic auth (see superseded entry below).
**Consequences:** A user must exist and be active in `cms_user_permission` to sign in. See `context/auth.md`.

### Shared username/password basic auth
**Date:** 2025-10-08
**Status:** Superseded by "Google OAuth + role-based access (viewer/editor/admin)"
**Decision:** Gate the app behind a single `CMS_USERNAME`/`CMS_PASSWORD` checked against env vars.
**Reasoning:** Quickest way to keep staging private before real accounts existed.
**Consequences:** ~~Single shared credential, no per-user identity or roles.~~
**Superseded because:** No accountability, no granular access, and credentials lived in env. Replaced by
Google OAuth + the `cms_user_permission` role model (the `CMS_USERNAME`/`CMS_PASSWORD` vars were removed).

### PDF generation via headless Chrome (chromedp) with inlined CSS
**Date:** 2026-01-16
**Status:** Active
**Decision:** Question papers / answer sheets are rendered to PDF by driving headless Chrome with
chromedp: render the template to an HTML string, inline the generated stylesheet into a `<style>` tag, load it via
CDP `Page.SetDocumentContent` (not a `data:` URL), wait for MathJax to finish, then `Page.PrintToPDF`.
**Reasoning:** Papers contain MathJax-typeset math and Tailwind styling; a real browser is the only
faithful renderer. CSS is inlined because headless Chrome can't resolve relative stylesheet links from
an in-memory document. `SetDocumentContent` avoids Chrome aborting navigation on large (>~2MB) `data:` URLs.
**Alternatives considered:** wkhtmltopdf / Go PDF libs (rejected — no MathJax/modern CSS fidelity).
**Consequences:** On EC2 the binary is the Playwright-installed Chromium (`/opt/playwright-browsers`);
locally chromedp finds the system Chrome. See `patterns/generate-pdf.md`.

### Generated Tailwind output.css is not committed
**Date:** 2026-06-01
**Status:** Active
**Decision:** `web/static/css/output.css` is `.gitignore`d and built from `input.css` at deploy time,
in CI, and locally (`npm run build:css`).
**Reasoning:** The generated file is large and churns on every class change, polluting diffs and causing
merge conflicts.
**Alternatives considered:** Committing the built CSS (rejected — noisy diffs/merges).
**Consequences:** A fresh clone has no styles until `npm run build:css` runs (`make run` does it for you).
The Tailwind v4 build needs Node 22.

### Cache generated test PDFs in S3, keyed by content hash
**Date:** 2026-09-18
**Status:** Active
**Decision:** `TestsHandler.DownloadPdf` hashes the post-injection HTML + header (SHA-256, plus a
`pdfCacheVersion` const covering PrintToPDF settings that never appear in that HTML) and checks it
against `Test.TypeParams.PdfUrls[pdfCacheKey].Hash`. A match with the S3 object still present redirects
(302) to a presigned GET URL instead of re-rendering. A miss renders via chromedp as before, serves the
PDF immediately, then uploads to S3 and PATCHes the cache entry onto the test in a detached background
goroutine (`context.WithoutCancel`) so a closed download tab can't abort the upload.
**Reasoning:** Chromedp rendering is the slowest part of a download (up to the 60s context timeout) and
most downloads of the same test/language are byte-identical — cache them instead of re-rendering every
time. `AWS_S3_BUCKET` being unset makes `storage.NewPdfStore` return a nil `*PdfStore`, so local dev
without AWS credentials is unaffected; every cache check/write is a no-op in that case.
**Alternatives considered:** Caching in Postgres/go-cache (rejected — PDFs are large binary blobs, wrong
fit for either); invalidating on test-edit events (rejected — content hash is simpler and also covers
CSS/header/render-setting changes that aren't "edits" to the test itself).
**Consequences:** The background cache write re-fetches the test with `onlyRemote=true` right before
PATCHing (`GetObject`'s new param) rather than reusing the copy from before the render, so it can't revert
a concurrent edit made during the (up to 60s) render. Bumping `pdfCacheVersion` is required whenever
`buildPdfTasks`'s `PrintToPDF` options change, since those aren't part of the hashed content. See
`patterns/generate-pdf.md` and `terraform/s3.tf`/`terraform/iam.tf`.

### Bulk upload reads PDFs with Bedrock, in the background, and tags the result for review
**Date:** 2026-12-18
**Status:** Active
**Decision:** A PDF is read by Claude on Amazon Bedrock (India inference profile) in 2-page chunks inside an
in-memory background job that the page polls every 5s. Problems are saved only when the user presses Save, by a background
save on the same job (6 parallel duplicate checks, then db-service batches of 25, polled every 3s), tagged "needs verification" (topic/skill/difficulty are model guesses). The user can correct
each problem's type before saving; a reviewer's comment on the edit screen adds the locked tag "needs production
intervention".
**Reasoning:** A whole PDF in one request exceeds timeouts and output limits; Bedrock keeps PDFs in India and
needs no API key (instance role); saving after review avoids polluting the question bank; the problem type is not
editable after saving (`16a54966`), so it is chosen before.
**Alternatives considered:** OpenRouter/Qwen (replaced, no data-residency control); saving automatically as
chunks finish (rejected, no chance to fix types); server-side tagging for review comments (rejected, done in the
tags box instead).
**Consequences:** A server restart loses unsaved results or a save in progress; failed problems must be
re-uploaded. Saving is a background job because 200 problems of checks and batches outlast nginx's 60s and the
30s db-service client; a batch that gets no answer is reported as "may have been saved", not as failed.

### Problems belong to a chapter, with optional topics
**Date:** 2026-10-28
**Status:** Active
**Decision:** A problem's scope is a required chapter plus zero or more topics (which may be of other
chapters), replacing the old single required topic. The Problems tab moved from the topic screen to the
chapter screen; concepts stay on topics.
**Reasoning:** Problems were forced under one topic although many span topics or have none; the chapter
is the level at which teachers browse and build tests.
**Alternatives considered:** Keeping the topic scope and adding a chapter view (rejected, two sources of
truth); moving concepts to chapters (rejected, concepts are topic-level knowledge).
**Consequences:** Moves send a request without topic keys so topics survive; copies keep topics; db-service
lists problems by `chapter_id` and filters by `topic_id`, with opt-in paging. The legacy `topic_id` on a
problem is no longer read or sent by the CMS.

### Test configuration is changed in place on the edit screen, and saved with the normal update
**Date:** 2026-11-20
**Status:** Active
**Decision:** A test's curriculum-grades, test type and exam are changed from a "Test Configuration" dialog on
the edit screen. The dialog is the Add Test dialog in `configuration` mode, opened in place with no history
entry. Confirm only changes the page; the existing update PATCH saves it when Save is clicked.
**Reasoning:** Mistakes made while creating a test could not be fixed. Reusing the dialog and the update call
avoids a second endpoint and a second copy of the rule check.
**Alternatives considered:** A separate move/reclassify endpoint (rejected, the update PATCH already carries
these fields); remapping problems into the new exam's sections automatically (rejected, an incompatible exam or
test type is blocked instead); opening the dialog with a history entry (rejected, going Back restores the page
from an htmx HTML snapshot and discards what Confirm applied).
**Consequences:** The check of problems against the new rule runs in the browser, so the server does not refuse
an incompatible update. A changed exam or type resets instructions, duration and marks to the new rule. The
pending choice lives in a hidden input so it survives htmx restoring the page.
