import { readFileSync } from 'node:fs';
import type { Locator } from '@playwright/test';
import { drag } from './drag.js';
import { expect, plan, test } from './fixtures.js';
import { uploadPath } from '../harness.js';
import { pdf } from './pdf.js';
import { uploadPdf } from './reader.js';
import { button, card, dialog, expectImage, expectProcessed, expectReading, reader, uploadForm } from '../ui.js';

const docs = '/api/v1/documents';
const invoice = 'March service at the observatory. Meter number 128546. Total due by April first is 40 dollars.';

test.afterEach(async ({ page }) => {
  expect(await page.pageErrors()).toEqual([]);
});

async function checkVersions(viewer: Locator, original: boolean) {
  await expect(button(viewer, 'Original orientation')).toHaveAttribute('aria-pressed', String(original));
  for (const variant of ['original', 'modified']) {
    const link = viewer.getByRole('link', { name: 'Download ' + variant });
    await expect(link).toBeInViewport();
    const params = new URL(await link.evaluate((a: HTMLAnchorElement) => a.href)).searchParams;
    expect(params.get('variant')).toBe(variant);
    expect(params.has('original')).toBe(false);
    expect(params.get('revision')).toBeTruthy();
  }
}

async function checkDraft(viewer: Locator, original: boolean) {
  await checkVersions(viewer, original);
  await expect(viewer.locator('.pdf-page').first()).toHaveAttribute('data-source-page', '2');
  const tilt = Math.tan(4 * Math.PI / 180);
  const ratios = original ? [3 / 4, 3 / 4] : [4 / 3, (3 + 4 * tilt) / (4 + 3 * tilt)];
  for (const [index, ratio] of ratios.entries()) {
    const source = index + 1;
    const selector = '[data-source-page="' + source + '"]';
    const paper = viewer.locator('.pdf-page' + selector + ' .paper');
    await expect(paper.locator('.textLayer')).toHaveText('Selectable sheet ' + source);
    await expect(paper.locator('canvas')).toBeVisible();
    await expect.poll(() => paper.evaluate(node => {
      const box = node.getBoundingClientRect();
      return box.width / box.height;
    })).toBeCloseTo(ratio, 2);
    const text = await paper.locator('.textLayer span').first().boundingBox();
    expect(text!.height > text!.width).toBe(ratio > 1);
    const thumbnail = viewer.locator('.pdf-thumb-row' + selector + ' img');
    await expect.poll(() => thumbnail.evaluate((img: HTMLImageElement, expected) =>
      Math.abs(img.naturalWidth / img.naturalHeight - expected), ratio)).toBeLessThan(0.02);
  }
}

test('A repeated upload outside the cached list preserves the count and opens the corrected PDF', async ({ page, library }) => {
  const viewer = reader(page);
  const archive = await uploadPdf(library, { pages: 2, label: 'Archive', text: () => invoice });
  await page.goto('/');
  await expect(card(page, archive)).toBeVisible();
  const firstTitle = page.locator('.item .document strong').first();
  const first = await firstTitle.innerText();

  // Another client added the original since our current window was fetched.
  const bytes = pdf({ pages: 2 });
  await library.register(bytes, {
    pages: 2, markdown: invoice + '\n\n' + invoice,
    page_corrections: [
      { page: 1, clockwise: 90, confidence: 0.98, deskew: 0 },
      { page: 2, clockwise: 0, confidence: 0.96, deskew: -4 },
    ],
  });
  const id = await library.upload(bytes, 'March invoice');
  const { revision } = await library.waitReady(id);
  const thumbs: URLSearchParams[] = [];
  page.on('request', req => {
    const url = new URL(req.url());
    if (url.pathname === docs + '/' + id + '/thumbnail' && url.searchParams.get('width') === '212')
      thumbs.push(url.searchParams);
  });
  const form = await uploadForm(page);
  await form.picker.setInputFiles({ name: 'copy.pdf', mimeType: 'application/pdf', buffer: bytes });
  await form.title.fill('Do not replace the title');
  let resume!: () => void;
  const hold = new Promise<void>(resolve => { resume = resolve; });
  await page.route('**' + docs + '?*', async route => {
    await hold;
    await route.continue();
  }, { times: 1 });
  const tray = page.locator('.transfer-open');
  try {
    await Promise.all([page.waitForRequest('**' + docs + '?*'), form.submit.click()]);
    await expect(tray).toContainText('Already in Loom');
    await expect(button(page, 'All documents ' + (plan.count + 1))).toBeVisible();
    await expect(firstTitle).toHaveText(first);
    await expect(card(page, id)).toHaveCount(0);
  } finally {
    resume();
  }
  await expect(button(page, 'All documents ' + (plan.count + 2))).toBeVisible();
  await tray.click();
  await expectReading(page, id);
  await expect(viewer.locator('.title h2')).toHaveText('March invoice');
  await button(viewer, 'Edit pages').click();
  await button(viewer, 'Move page 2 up').click();
  await expect(button(viewer, 'View duplicates')).toBeDisabled();
  await checkDraft(viewer, false);
  const toggle = button(viewer, 'Original orientation');
  await toggle.click();
  await checkDraft(viewer, true);
  await toggle.click();
  await checkDraft(viewer, false);
  expect(thumbs.every(params => params.get('revision') === revision)).toBe(true);
  for (const page of ['1', '2']) {
    const requested = thumbs.filter(params => params.get('page') === page);
    expect(requested.map(params => params.get('original'))).toEqual([null, 'true']);
  }
  await button(viewer, 'Cancel').click();
  await button(viewer, 'View duplicates').click();
  await expect(dialog(page, 'Duplicates')).toContainText('Matching OCR text');
});

test('Duplicates distinguish identical files from matching scans and recover from a removed match', async ({ page, request, library }) => {
  // Uploading identical bytes reuses a document. Trimming two distinct
  // copies down to the same first page gives a genuine byte-for-byte match.
  const base = pdf({ pages: 2, label: 'March invoice' });
  async function trim(tag: string, heading: string) {
    const bytes = Buffer.concat([base, Buffer.from('% ' + tag + '\n')]);
    await library.register(bytes, { pages: 2, markdown: heading + '\n\n' + invoice });
    const id = await library.upload(bytes, tag);
    const { revision } = await library.waitReady(id);
    const result = await request.put(docs + '/' + id + '/pages', { data: { revision, pages: [1] } });
    expect(result.status()).toBe(200);
    await library.waitReady(id);
    return id;
  }
  const march = await trim('March', '# March invoice\n\nArchived invoice');
  const archived = await trim('Backup', 'March invoice\n\n# Archived invoice');
  const scan = Buffer.concat([readFileSync(uploadPath('scan.png')), Buffer.from('invoice')]);
  await library.register(scan, {
    pages: 1, markdown: 'March invoice\n\nArchived invoice\n\n' + invoice,
    page_corrections: [{ page: 1, clockwise: 270, confidence: 0.99, deskew: 0 }],
  });
  const photo = await library.upload(scan, 'Invoice photo', 'photo.png');
  await library.waitReady(photo);

  await page.goto('/');
  const filter = button(page, 'Duplicates 3');
  const cards = page.locator('.item .document');
  await filter.click();
  await expect(cards.locator('.duplicate-count')).toHaveText(['2', '2', '2']);
  const [search] = await Promise.all([
    page.waitForRequest('**' + docs + '/search'), page.getByLabel('Search documents').fill('photo'),
  ]);
  expect(search.postDataJSON().duplicates).toBe(true);
  await expect(page.locator('.chip')).toContainText('Duplicates');
  await expect(cards.first().locator('mark').first()).toHaveText(/photo/i);
  await expect(cards.first()).toContainText('Invoice photo');
  await expect(filter).toBeVisible();
  await button(page, 'Clear search').click();
  await expect(cards).toHaveCount(3);

  const viewer = reader(page);
  const matches = dialog(page, 'Duplicates');
  async function showMatches() {
    await card(page, march).click();
    await expectReading(page, march);
    await button(viewer, 'View duplicates').click();
    await expect(matches).toContainText('Identical file');
    await expect(matches).toContainText('Matching OCR text');
  }
  await showMatches();
  await matches.getByText('Invoice photo').click();
  await expectReading(page, photo);
  await page.setViewportSize({ width: 390, height: 760 });
  const image = viewer.locator('.paper img');
  for (const [step, original] of [false, true, false].entries()) {
    if (step > 0) await button(viewer, 'Original orientation').click();
    await checkVersions(viewer, original);
    await expectImage(image);
    const params = new URL(await image.evaluate((img: HTMLImageElement) => img.src)).searchParams;
    expect(params.get('original')).toBe(original ? 'true' : null);
    expect(params.get('revision')).toBeTruthy();
    expect(await image.evaluate((img: HTMLImageElement) => img.naturalWidth > img.naturalHeight)).toBe(original);
  }
  expect(await viewer.evaluate(node => node.scrollWidth <= node.clientWidth)).toBe(true);
  const [download] = await Promise.all([
    page.waitForEvent('download'),
    viewer.getByLabel('Download original').click(),
  ]);
  expect(readFileSync(await download.path()).equals(scan)).toBe(true);
  await button(viewer, 'Close reader').click();

  await page.setViewportSize({ width: 1280, height: 900 });
  await showMatches();
  const backup = matches.getByText('Archived invoice');
  await library.remove(archived);
  await backup.click();
  await expect(matches.getByRole('alert')).toHaveText('Document not found');
  await expect(backup).toHaveCount(0);
  await button(matches, 'Close duplicates').click();
  await expectReading(page, march);
  await button(viewer, 'Delete document').click();
  const confirm = dialog(page, 'Delete document?');
  await expect(confirm).toContainText('stored original and any edits');
  await button(confirm, 'Cancel').click();
  await expect(confirm).toBeHidden();
  await expectReading(page, march);
  await button(viewer, 'Delete document').click();
  const [deleted] = await Promise.all([
    page.waitForResponse(r => r.request().method() === 'DELETE' &&
      new URL(r.url()).pathname === docs + '/' + march),
    button(confirm, 'Delete').click(),
  ]);
  expect(deleted.status()).toBe(204);
  await expect(page.locator('main .empty')).toContainText('No duplicates found.');
  await button(page, 'View all documents').click();
  await expect(page.locator('nav button').filter({ hasText: 'Duplicates' })).toHaveCount(0);
  await expect(button(page, 'All documents ' + (plan.count + 1))).toBeVisible();
  await expect(card(page, photo)).toBeVisible();
});

test('A duplicate in progress keeps its title while a replayed drop is a normal success', async ({ page, library }) => {
  const waiting = { name: 'waiting.pdf', buffer: pdf({ pages: 1, label: 'Waiting' }) };
  const fresh = { name: 'new.pdf', buffer: pdf({ pages: 1, label: 'Fresh' }) };
  await library.register(waiting.buffer, { pages: 1, markdown: '# Completed invoice\n\n' + invoice });
  await library.register(fresh.buffer, { pages: 1, markdown: '# Fresh document' });
  const finish = library.hold('ocr');
  const id = await library.upload(waiting.buffer, '');
  await page.goto('/');
  await expect(card(page, id)).toContainText('Processing document');

  // The server committed the second upload but its response was lost.
  let lostKey: string | undefined;
  await page.route('**' + docs, async route => {
    const req = route.request();
    if (!lostKey && req.method() === 'POST' && req.postData()?.includes('filename="new.pdf"')) {
      lostKey = req.headers()['idempotency-key'];
      expect((await route.fetch()).status()).toBe(201);
      return route.abort('connectionreset');
    }
    return route.continue();
  });
  const drop = await drag(page.locator('header.top'), waiting, fresh);
  expect(await drop('drop')).toBe(true);
  const tray = page.locator('.transfer-open');
  const pending = tray.filter({ hasText: waiting.name });
  await expect(pending).toContainText('Already in Loom');
  const [replay] = await Promise.all([page.waitForResponse('**' + docs), button(page, 'Retry').click()]);
  expect(await replay.headerValue('Idempotency-Replayed')).toBe('true');
  expect(replay.request().headers()['idempotency-key']).toBe(lostKey);
  await expect(tray).toHaveCount(2);
  await expect(tray.filter({ hasText: fresh.name })).not.toContainText('Already in Loom');
  await pending.click();
  await expectReading(page, id);
  const viewer = reader(page);
  await expect(viewer.locator('.title h2')).toHaveText('Processing document');
  await expect(viewer.locator('header .status')).toHaveText('Running OCR');
  finish();
  await expect(viewer.locator('.title h2')).toHaveText('Completed invoice');
  await expectProcessed(page);
  await button(viewer, 'Close reader').click();
  await expect(button(page, 'All documents ' + (plan.count + 2))).toBeVisible();
});

test('Delete confirmation stays anchored, fits short windows and keeps the reader open on failure', async ({ page, library }) => {
  const title = 'Archive-' + 'X'.repeat(152);
  const id = await uploadPdf(library, { pages: 1, label: title });
  await page.goto('/');
  await card(page, id).click();
  await expectReading(page, id);
  const viewer = reader(page);
  const trigger = button(viewer, 'Delete document');
  const confirm = dialog(page, 'Delete document?');
  await trigger.click();
  await expect(confirm).toContainText(title);
  await expect(button(confirm, 'Cancel')).toBeFocused();
  for (const [width, height] of [[1280, 900], [390, 844], [568, 320], [320, 220]]) {
    await page.setViewportSize({ width, height });
    await expect(confirm.getByRole('heading')).toBeInViewport({ ratio: 1 });
    for (const action of ['Cancel', 'Delete'])
      await expect(button(confirm, action)).toBeInViewport({ ratio: 1 });
    // The reader remains the only modal. In a short window the popup
    // may center itself to keep both actions reachable.
    await expect.poll(() => confirm.evaluate(node => {
      const box = node.getBoundingClientRect();
      const anchor = node.previousElementSibling!.getBoundingClientRect();
      return node.matches(':popover-open') && document.querySelectorAll(':modal').length === 1 &&
        (innerHeight < 400 || Math.abs(box.top - anchor.bottom - 8) < 2) &&
        box.left >= 11 && box.right <= innerWidth - 11 && box.top >= 11 && box.bottom <= innerHeight - 11 &&
        box.width <= 340 && box.height <= 270 && node.scrollWidth === node.clientWidth;
    })).toBe(true);
  }
  await page.keyboard.press('Escape');
  await expect(confirm).toBeHidden();
  await expect(trigger).toBeFocused();
  await page.setViewportSize({ width: 1280, height: 900 });
  await trigger.click();
  await expect(confirm).toBeVisible();
  await viewer.locator('.title h2').click();
  await expect(confirm).toBeHidden();
  await page.route('**' + docs + '/' + id, route => route.request().method() === 'DELETE'
    ? route.fulfill({ status: 503, json: { detail: 'Please retry' } }) : route.continue());
  await trigger.click();
  await button(confirm, 'Delete').click();
  await expect(confirm.getByRole('alert')).toHaveText('Please retry');
  await expect(confirm.getByRole('alert')).toBeInViewport({ ratio: 1 });
  await expect(button(confirm, 'Delete')).toBeEnabled();
  await button(confirm, 'Cancel').click();
  await expect(confirm).toBeHidden();
  await button(viewer, 'Close reader').click();
  await expect(card(page, id)).toBeVisible();
});

test('Canceling collection deletion preserves the draft and confirming leaves the library intact', async ({ page, request }) => {
  const name = 'Work notes';
  const created = await request.post('/api/v1/collections', { data: { name } });
  expect(created.status()).toBe(201);
  const collection = '/api/v1/collections/' + (await created.json()).id;
  try {
    expect((await request.put(collection + '/documents/' + plan.documents.bicycle)).status()).toBe(204);
    await page.goto('/');
    const entry = page.locator('nav button').filter({ hasText: name });
    await entry.click();
    await expect(card(page, plan.documents.bicycle)).toBeVisible();
    await button(page, 'Edit collection').click();
    const editor = dialog(page, 'Edit collection');
    const field = editor.getByLabel('Name', { exact: true });
    await field.fill('Unsaved name');
    const trigger = button(editor, 'Delete collection');
    const confirm = dialog(page, 'Delete collection?');
    await trigger.click();
    await expect(confirm).toContainText('All documents will stay in your library');
    await expect(button(confirm, 'Cancel')).toBeFocused();
    expect(await confirm.evaluate(node => node.matches(':popover-open') &&
      node.getBoundingClientRect().bottom < node.previousElementSibling!.getBoundingClientRect().top)).toBe(true);
    await button(confirm, 'Cancel').click();
    await expect(field).toHaveValue('Unsaved name');
    await trigger.click();
    const [removed] = await Promise.all([
      page.waitForResponse('**' + collection), button(confirm, 'Delete').click(),
    ]);
    expect(removed.status()).toBe(204);
    await expect(editor).toBeHidden();
    await expect(entry).toHaveCount(0);
    await expect(button(page, 'All documents ' + plan.count)).toBeVisible();
    await expect(card(page, plan.documents.bicycle)).toBeVisible();
  } finally {
    expect([204, 404]).toContain((await request.delete(collection)).status());
  }
});
