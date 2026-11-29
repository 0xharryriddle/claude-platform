import { expect, test, type Page } from '@playwright/test';

const ADMIN = 'http://127.0.0.1:18000/_admin';

async function newChat(page: Page, maxTokens: number) {
  await page.goto('/');
  await page.getByRole('button', { name: 'New chat' }).click();
  const mt = page.getByLabel('Max tokens');
  await mt.fill(String(maxTokens));
  await mt.press('Tab');
}

async function send(page: Page, text: string) {
  const box = page.getByRole('textbox', { name: 'Message' });
  await box.fill(text);
  await box.press('Enter');
}

const assistant = (page: Page) => page.locator('article[data-role="assistant"]').last();
const done = (page: Page) => expect(page.getByRole('button', { name: 'Stop' })).toHaveCount(0, { timeout: 15_000 });

test('send streams an answer', async ({ page }) => {
  await newChat(page, 5);
  await send(page, 'hi');
  await expect(assistant(page)).toContainText('word');
  await done(page);
  await expect(assistant(page)).toContainText('word word word word word');
});

test('stop keeps the partial answer', async ({ page }) => {
  await newChat(page, 200);
  await send(page, 'a long one');
  await expect(assistant(page)).toContainText('word');
  await page.getByRole('button', { name: 'Stop' }).click();
  await expect(assistant(page)).toContainText('stopped');
  await expect(assistant(page)).toContainText('word');
});

test('edit creates a branch', async ({ page }) => {
  await newChat(page, 3);
  await send(page, 'first question');
  await done(page);
  const user = page.locator('article[data-role="user"]').first();
  await user.getByRole('button', { name: 'Edit' }).click();
  await user.getByRole('textbox').fill('second question');
  await user.getByRole('button', { name: 'Send' }).click();
  await expect(page.getByLabel('Branches').first()).toContainText('2/2');
  await expect(page.getByRole('main').getByText('second question')).toBeVisible();
  await done(page);
  await page.getByRole('button', { name: 'Previous branch' }).first().click();
  await expect(page.getByRole('main').getByText('first question')).toBeVisible();
  await expect(page.getByLabel('Branches').first()).toContainText('1/2');
});

test('reload keeps history', async ({ page }) => {
  await newChat(page, 3);
  await send(page, 'remember me');
  await done(page);
  await page.reload();
  await page.getByRole('navigation', { name: 'Conversations' }).getByRole('button', { name: 'remember me' }).click();
  await expect(page.locator('article[data-role="user"]')).toContainText('remember me');
  await expect(assistant(page)).toContainText('word');
});

test('429 shows the error card', async ({ page, request }) => {
  await request.post(ADMIN, { data: { error_rate: 1, error_status: 429 } });
  try {
    await newChat(page, 3);
    await send(page, 'too fast');
    const card = assistant(page).getByRole('alert');
    await expect(card).toContainText('rate_limit_error');
    await expect(card).toContainText('HTTP 429');
    await expect(card).toContainText(/retry in \d+s/);
    await expect(card.getByRole('button', { name: 'Retry' })).toBeVisible();
  } finally {
    await request.post(ADMIN, { data: { error_rate: 0, error_status: 500 } });
  }
});

test('inspector shows x-backend and ttfb', async ({ page }) => {
  await newChat(page, 3);
  await send(page, 'inspect me');
  await done(page);
  await assistant(page).getByRole('button', { name: 'Inspect' }).click();
  const panel = page.getByTestId('inspector');
  await expect(panel).toContainText('x-backend');
  await expect(panel).toContainText('backend');
  await expect(panel).toContainText('BFF ttfb');
  await expect(panel).toContainText(/req_[0-9a-f]{24}/);
  await expect(panel).toContainText('ok · HTTP 200');
});
