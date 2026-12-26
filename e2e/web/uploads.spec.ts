import { readFileSync } from 'node:fs';
import { type Request } from '@playwright/test';
import { drag } from './drag.js';
import { test, expect } from './fixtures.js';
import { plan } from './harness.js';
import { pdf } from './pdf.js';
import { button, card, dialog, expectImage, expectProcessed, expectReading, reader, uploadForm } from './ui.js';

const seedCount = Object.keys(plan.documents).length;
const uploads = '**/api/v1/documents';

function idempotencyKey(request: Request) {
  const headers = request.headers();
  expect(headers.authorization).toBeUndefined();
  expect(headers['content-type']).toMatch(/^multipart\/form-data; boundary=/);
  expect(headers['idempotency-key']).toMatch(/^[a-zA-Z0-9._~-]{1,128}$/);
  return headers['idempotency-key'];
}

function pause() {
  let release!: () => void;
  const wait = new Promise<void>(resolve => { release = resolve; });
  return { wait, release };
}

test('An interrupted upload reuses its key only for the same title and file', async ({ page, library }) => {
  const file = pdf({ pages: 1, label: 'March bill' });
  await library.register(file, { pages: 1, markdown: '# March bill\n\nInvoice' });
  const keys: string[] = [];
  let saved: number | undefined;
  await page.route(uploads, async route => {
    const request = route.request();
    if (request.method() !== 'POST') return route.continue();
    keys.push(idempotencyKey(request));
    if (keys.length === 4) {
      // Core has committed the upload, but the browser loses its response.
      const response = await route.fetch();
      expect(response.status()).toBe(201);
      saved = (await response.json()).id;
    }
    if (keys.length < 5) return route.abort('connectionreset');
    await route.continue();
  });

  await page.goto('/');
  const { form, title, picker, submit } = await uploadForm(page);
  async function interrupted() {
    await Promise.all([page.waitForRequest(uploads), submit.click()]);
    await expect(form.getByRole('alert')).toBeVisible();
    await expect(submit).toBeEnabled();
  }

  await picker.setInputFiles({ name: 'bicycle.pdf', mimeType: 'application/pdf', buffer: pdf({ pages: 1 }) });
  await title.fill('Receipt');
  await interrupted();
  await title.fill(' Receipt ');
  await interrupted();
  await title.fill('March bill');
  await interrupted();
  await picker.setInputFiles({ name: 'march.pdf', mimeType: 'application/pdf', buffer: file });
  await interrupted();
  const [replay] = await Promise.all([page.waitForResponse(uploads), submit.click()]);
  expect(replay.status()).toBe(200);
  expect(await replay.headerValue('Idempotency-Replayed')).toBe('true');
  expect(saved).toBeDefined();
  await expectReading(page, saved!);
  await expectProcessed(page);
  await expect(reader(page).locator('.title h2')).toHaveText('March bill');
  expect(keys).toHaveLength(5);
  expect(keys[0]).toBe(keys[1]);
  expect(keys[3]).toBe(keys[4]);
  expect(new Set(keys).size).toBe(3);
  await button(reader(page), 'Close reader').click();
  await expect(page.locator('.result-title h1 span')).toHaveText(String(seedCount + 1));
});

test('Dropping a PDF anywhere opens it before OCR and keeps its place through indexing and matching', async ({ page, library }) => {
  const file = { name: 'bicycle.pdf', buffer: pdf({ pages: 2 }) };
  const first = '# Bicycle receipt\n\nPurchase';
  const markdown = first + '\n\nWarranty';
  await library.register(file.buffer, {
    pages: 2, markdown, page_ranges: [
      { page: 1, start: 0, end: first.length },
      { page: 2, start: first.length + 2, end: markdown.length },
    ],
  });

  await page.goto('/');
  const sidebar = page.locator('aside');
  await button(sidebar, 'New collection').click();
  const collection = dialog(page, 'New collection');
  await collection.getByLabel('Name').fill('Repair bills');
  await collection.getByLabel('Description').fill('Bicycle receipt');
  await button(collection, 'Create').click();
  const repairs = sidebar.getByTitle('Bicycle receipt', { exact: true });
  await expect(repairs).toHaveAttribute('aria-description', 'Bicycle receipt');
  await sidebar.getByRole('button', { name: /All documents/ }).click();
  await expect(page.locator('.result-title h1')).toHaveText(`All documents ${seedCount}`);

  const overlay = page.locator('.file-drop');
  const uploadsStarted: Request[] = [];
  page.on('request', request => {
    if (request.method() === 'POST' && new URL(request.url()).pathname === '/api/v1/documents') {
      uploadsStarted.push(request);
    }
  });
  const link = await drag(sidebar);
  await expect(overlay).toBeHidden();
  expect(await link('drop')).toBe(false);
  const cancelled = await drag(page.locator('header.top'), file);
  await expect(overlay).toBeVisible();
  expect(await overlay.evaluate(el => el.getAnimations({ subtree: true }).length)).toBeGreaterThan(0);
  expect(await overlay.evaluate(el => el.clientWidth >= innerWidth && el.clientHeight >= innerHeight)).toBe(true);
  await cancelled('dragleave');
  await expect(overlay).toBeHidden();
  expect(uploadsStarted).toHaveLength(0);

  // A usable card should appear from the upload response alone, even if a
  // concurrent refresh of the library has not returned.
  const grid = pause();
  let refreshing = false;
  await page.route(/\/api\/v1\/documents\?/, async route => {
    refreshing = true;
    await grid.wait;
    await route.continue();
  });
  const finishOcr = library.hold('ocr');
  const finishIndexing = library.hold('embedding');
  const finishMatching = library.hold('matching');
  const drop = await drag(sidebar, file);
  await expect(overlay).toContainText('Drop to upload');
  const [response, accepted] = await Promise.all([page.waitForResponse(uploads), drop('drop')]);
  expect(accepted).toBe(true);
  expect(response.status()).toBe(201);
  const { id } = await response.json();
  const item = card(page, id);
  try {
    await expect(overlay).toBeHidden();
    await expect(item.locator('strong')).toHaveText(file.name);
    await expect(item.locator('.status')).toHaveText('Running OCR');
    await expectImage(item.locator('.preview img'));
    await item.click();
    expect(refreshing).toBe(true);
  } finally {
    grid.release();
  }

  const viewer = reader(page);
  const progress = viewer.locator('.reader > header .status');
  const heading = viewer.locator('.title h2');
  await expect(progress).toHaveText('Running OCR');
  await expect(heading).toHaveText(file.name);
  await button(viewer, 'Delete document').click();
  const prompt = dialog(page, 'Delete document?');
  await expect(prompt).toContainText(file.name);
  await button(prompt, 'Cancel').click();
  const firstPage = viewer.locator('.pdf-page[data-page="1"]');
  await expect(firstPage.locator('.pdf-surface canvas')).toBeVisible();
  await expect(firstPage.locator('.textLayer')).toHaveText('Selectable sheet 1');
  await expect(viewer.locator('.ocr-pending')).toHaveCount(2);
  await button(viewer, 'Go to page 2').click();
  await expect(viewer.locator('.pdf-location span')).toHaveText('2 of 2');

  finishOcr();
  await expect(progress).toHaveText('Indexing for search');
  await expect(item.locator('.status')).toHaveText('Indexing for search');
  await expect(heading).toHaveText('Bicycle receipt');
  await expect(viewer.locator('.ocr-page[data-page="2"]')).toContainText('Warranty');
  await expect(viewer.locator('.ocr-pending')).toHaveCount(0);
  await expect(viewer.locator('.pdf-location span')).toHaveText('2 of 2');
  finishIndexing();
  await expect(progress).toHaveText('Matching collections');
  await expect(item.locator('.status')).toHaveText('Matching collections');
  finishMatching();
  await expectProcessed(page);
  await expect(item.locator('.status')).toHaveCount(0);
  await expect(item.locator('strong')).toHaveText('Bicycle receipt');
  await button(viewer, 'Close reader').click();
  expect(uploadsStarted).toHaveLength(1);
  expect(uploadsStarted[0].postData()).not.toContain('name="title"');

  await repairs.click();
  await button(page, 'Edit collection').click();
  await button(dialog(page, 'Edit collection'), 'Delete collection').click();
  await button(dialog(page, 'Delete collection?'), 'Delete').click();
  await expect(repairs).toHaveCount(0);
});

test('Mixed drops in the reader and upload form allow retries and independent transfers', async ({ page, library }) => {
  const ledger = { name: 'ledger.pdf', buffer: pdf({ pages: 1, label: 'Ledger' }) };
  const empty = { name: 'empty.pdf', buffer: Buffer.alloc(0) };
  const march = { name: 'march.pdf', buffer: pdf({ pages: 1, label: 'March' }) };
  // Different file bytes keep these copies separate from the initial library.
  const variant = (name: string) => ({
    name,
    buffer: Buffer.concat([readFileSync(new URL('../testdata/' + name, import.meta.url)), Buffer.from('drop')]),
  });
  const hotel = variant('hotel.jpg');
  const january = variant('january.png');
  for (const { name, buffer } of [ledger, march, hotel, january]) {
    await library.register(buffer, { pages: 1, markdown: '# Uploaded ' + name });
  }
  const finish = library.hold('ocr');
  const slow = pause();
  const attempts: Record<string, string[]> = {};
  await page.route(uploads, async route => {
    const request = route.request();
    if (request.method() !== 'POST') return route.continue();
    const body = request.postData()!;
    expect(body).not.toContain('name="title"');
    const filename = body.match(/filename="([^"]+)"/)![1];
    const keys = attempts[filename] ??= [];
    keys.push(idempotencyKey(request));
    if (filename === hotel.name && keys.length === 1) return route.abort('connectionreset');
    if (filename === march.name) await slow.wait;
    await route.continue();
  });
  await page.goto('/');
  await card(page, plan.documents.bicycle).click();
  const viewer = reader(page);
  const overlay = page.locator('.file-drop');
  const sheet = viewer.locator('.pdf-page .pdf-surface canvas');
  await expect(sheet).toBeVisible();
  const drop = await drag(sheet, ledger, empty, hotel);
  await expect(overlay).toBeVisible();
  expect(await drop('drop')).toBe(true);
  await expect(overlay).toBeHidden();
  await expect(viewer.locator('.upload-tray .transfer-open')).toContainText(ledger.name);
  await expect(button(viewer, 'Retry')).toBeVisible();
  await button(viewer, 'Close reader').click();
  const count = page.locator('.result-title h1 span');
  await expect(count).toHaveText(String(seedCount + 1));
  await expect(page.getByText(/file is empty/i)).toBeVisible();
  await button(page, 'Retry').click();
  await expect(count).toHaveText(String(seedCount + 2));
  expect(attempts[hotel.name]).toHaveLength(2);
  expect(attempts[hotel.name][0]).toBe(attempts[hotel.name][1]);
  expect(attempts[ledger.name]).toHaveLength(1);
  expect(attempts[empty.name]).toBeUndefined();

  const { form, title } = await uploadForm(page);
  await title.fill('Draft');
  const selection = await drag(form.locator('.dropzone'), ledger);
  expect(await selection('drop')).toBe(true);
  await expect(form.locator('.dropzone')).toContainText(ledger.name);
  await expect(title).toHaveValue('Draft');
  await button(form, 'Cancel').click();
  await expect(form).toBeHidden();
  expect(attempts[ledger.name]).toHaveLength(1);

  await page.emulateMedia({ reducedMotion: 'reduce' });
  await button(page, 'Upload document').click();
  const choose = await drag(form.locator('.dropzone'), march, january);
  await expect(overlay).toBeVisible();
  expect(await overlay.evaluate(el => el.getAnimations({ subtree: true }).length)).toBe(0);
  expect(await choose('drop')).toBe(true);
  await button(form, 'Upload 2 files').click();
  try {
    await expect(count).toHaveText(String(seedCount + 3));
    await expect(page.locator('.transfer.sending')).toContainText(march.name);
    await expect(page.locator('.item .document strong').first()).toHaveText(january.name);
    expect(attempts[march.name]).toHaveLength(1);
  } finally {
    slow.release();
  }
  await expect(count).toHaveText(String(seedCount + 4));
  await page.locator('.transfer-open').filter({ hasText: march.name }).click();
  await expect(viewer.locator('.title h2')).toHaveText(march.name);
  expect(attempts[january.name]).toHaveLength(1);
  expect(new Set(Object.values(attempts).map(keys => keys[0])).size).toBe(4);
  finish();
  await expectProcessed(page);
});
