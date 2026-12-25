import { test, expect, Page } from '@playwright/test';
import { BASE_URL } from './utils';
import * as fs from 'fs';
import * as path from 'path';

// A problem must never end up in a test twice. These specs run the real script of src_problem_row.html
// (addQuestionToTest) in a stubbed page, with /add-question-to-test mocked, so they need no server data.
test.use({ storageState: { cookies: [], origins: [] } });

const HARNESS_URL = `${BASE_URL}/__add-question-to-test-harness`;
const ADD_ENDPOINT = /\/add-question-to-test/;

function rowScript(): string {
  const template = fs.readFileSync(path.join(__dirname, '../web/html/src_problem_row.html'), 'utf-8');
  const match = template.match(/<script>([\s\S]*?)<\/script>/);
  if (!match) throw new Error('src_problem_row.html has no script');
  return match[1];
}

function plusRow(id: number): string {
  return `<tr><td><button class="plus" data-id="${id}" data-subject="5" data-subtype="mcq_single_answer"
    data-difficulty="easy" onclick="addQuestionToTest(this)">+</button></td></tr>`;
}

// the same shape as the server's reply: an out-of-band row appended to the right-hand table
function destRow(id: number): string {
  return `<tbody hx-swap-oob="beforeend:#questions-table-body"><tr id="problem-${id}"
    data-subject="subject-5" data-subtype="subtype-mcq_single_answer"><td></td></tr></tbody>`;
}

async function openHarness(page: Page, leftIds: number[], rightIds: number[] = []) {
  await page.route(HARNESS_URL, route => route.fulfill({
    status: 200,
    contentType: 'text/html',
    body: `<html><body>
      <script src="https://unpkg.com/htmx.org@2.0.4"></script>
      <script type="application/json" id="test-context-json">
        {"testId":"1","testRule":null,"examId":"0","jeeAdvancedExamId":"0"}</script>
      <table><tbody id="bank">${leftIds.map(plusRow).join('')}</tbody></table>
      <table><tbody id="questions-table-body">${rightIds.map(id =>
        `<tr id="problem-${id}"><td>${id}</td></tr>`).join('')}</tbody></table>
      <script>
        // the rest of the add/edit test screen, which these specs don't exercise
        var mode = "new";
        var added = 0;
        function incrementLevelCount() { added++; }
        function updateTotalMarks() {}
        function initSortableForSections() {}
        function updateSubjectArrowStates() {}
      </script>
      <script>${rowScript()}</script>
      <script>inheritMarkingScheme = function () {};</script>
    </body></html>`,
  }));
  await page.goto(HARNESS_URL);
  await page.waitForFunction(() => (window as any).htmx);
}

test('a quick double-click on "+" adds the problem once', async ({ page }) => {
  let requests = 0;
  await page.route(ADD_ENDPOINT, async route => {
    requests++;
    await new Promise(resolve => setTimeout(resolve, 300)); // the window the "+" row is still on screen
    await route.fulfill({ status: 200, contentType: 'text/html', body: destRow(1) });
  });
  await openHarness(page, [1]);

  await page.locator('#bank .plus').dblclick();

  await expect(page.locator('#questions-table-body tr#problem-1')).toHaveCount(1);
  await expect(page.locator('#bank tr')).toHaveCount(0);
  expect(requests).toBe(1);
});

test('the "+" button is disabled while its add is pending', async ({ page }) => {
  let respond: () => void = () => {};
  const held = new Promise<void>(resolve => { respond = resolve; });
  await page.route(ADD_ENDPOINT, async route => {
    await held; // keep the request pending until the spec lets it go
    await route.fulfill({ status: 200, contentType: 'text/html', body: destRow(1) });
  });
  await openHarness(page, [1]);

  const plus = page.locator('#bank .plus');
  await plus.click();
  await expect(plus).toBeDisabled();

  respond();
  await expect(page.locator('#questions-table-body tr#problem-1')).toHaveCount(1);
  await expect(page.locator('#bank tr')).toHaveCount(0);
});

test('a problem whose add failed can be added again', async ({ page }) => {
  let requests = 0;
  await page.route(ADD_ENDPOINT, async route => {
    requests++;
    if (requests === 1) {
      await route.fulfill({ status: 500, contentType: 'text/plain', body: 'boom' });
    } else {
      await route.fulfill({ status: 200, contentType: 'text/html', body: destRow(1) });
    }
  });
  await openHarness(page, [1]);

  await page.locator('#bank .plus').click();
  await expect.poll(() => requests).toBe(1);
  await expect(page.locator('#questions-table-body tr#problem-1')).toHaveCount(0);
  // the pending id is released once the failed request has settled
  await expect.poll(() => page.evaluate(() => (window as any).pendingAddIds.size)).toBe(0);
  await expect(page.locator('#bank .plus')).toBeEnabled();

  await page.locator('#bank .plus').click();

  await expect(page.locator('#questions-table-body tr#problem-1')).toHaveCount(1);
  expect(requests).toBe(2);
});
