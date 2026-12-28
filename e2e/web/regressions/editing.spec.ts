import { readFileSync } from 'node:fs';
import type { Locator } from '@playwright/test';
import { expect, plan, test } from './fixtures.js';
import { pdf } from './pdf.js';
import { uploadPdf } from './reader.js';
import { button, card, dialog, expectImage, expectProcessed, reader, readerId } from '../ui.js';

const docs = '/api/v1/documents';
const binder = { pages: 3, label: 'Binder', text: (n: number) => '## Sheet ' + n };

async function draft(viewer: Locator, order: number[]) {
  const pages = viewer.locator('.pdf-page');
  await expect(pages).toHaveCount(order.length);
  for (const [i, source] of order.entries()) {
    await expect(pages.nth(i)).toHaveAttribute('data-source-page', String(source));
  }
  await expect(viewer.locator('.ocr-page h2')).toHaveText(order.map(n => 'Sheet ' + n));
}

test('Page edits keep PDF and OCR together across undo, cancellation, a failed save and retry', async ({ page, library, request }) => {
  const id = await uploadPdf(library, binder);
  const before = await library.waitReady(id);
  const path = docs + '/' + id;
  const edits: unknown[] = [];
  await page.route('**' + path + '/pages', async route => {
    edits.push(route.request().postDataJSON());
    if (edits.length === 1)
      return route.fulfill({ status: 503, json: { detail: 'Title generation failed' } });
    await route.continue();
  });
  await page.goto('/');
  const viewer = reader(page);
  const go = (n: number) => button(viewer, 'Go to page ' + n);
  const save = button(viewer, 'Save');
  const cancel = button(viewer, 'Cancel');
  await card(page, id).click();
  await draft(viewer, [1, 2, 3]);
  await expect(viewer.getByLabel('Download modified')).toHaveCount(0);
  await expect(viewer.locator('.textLayer').first()).toHaveText('Binder 1');
  const drops = await page.evaluateHandle(() => {
    const seen: string[] = [];
    new MutationObserver(records => {
      for (const record of records) for (const node of record.addedNodes) {
        if (node instanceof Element && node.matches('.file-drop')) seen.push(node.className);
      }
    }).observe(document.body, { childList: true, subtree: true });
    return seen;
  });
  await go(1).dragTo(go(2));
  await draft(viewer, [2, 1, 3]);
  await expect(viewer.locator('.textLayer').nth(1)).toHaveText('Binder 1');
  await go(2).press('Alt+ArrowDown');
  await draft(viewer, [2, 3, 1]);
  await go(3).press('Delete');
  await draft(viewer, [2, 3]);
  await go(2).press('Control+z');
  await draft(viewer, [2, 3, 1]);
  await cancel.click();
  await button(viewer, 'Edit pages').click();
  await expect(save).toBeDisabled();
  await go(2).dragTo(go(1));
  await draft(viewer, [2, 1, 3]);
  expect(await drops.jsonValue()).toEqual([]);
  await button(viewer, 'Undo').click();
  await draft(viewer, [1, 2, 3]);
  await button(viewer, 'Remove page 3').click();
  await button(viewer, 'Remove page 2').click();
  await draft(viewer, [1]);
  await expect(button(viewer, 'Remove page 1')).toBeDisabled();
  await cancel.click();
  await draft(viewer, [1, 2, 3]);
  expect(edits).toHaveLength(0);

  await button(viewer, 'Edit pages').click();
  await button(viewer, 'Move page 2 up').click();
  await button(viewer, 'Remove page 3').click();
  await save.click();
  await expect(viewer.getByRole('alert')).toHaveText('Title generation failed');
  await draft(viewer, [2, 1]);
  expect((await library.waitReady(id)).revision).toBe(before.revision);
  const resume = library.hold('embedding');
  const [saved, file, cover] = await Promise.all([
    page.waitForResponse('**' + path + '/pages'),
    page.waitForRequest('**' + path + '/file?*'),
    page.waitForRequest(req => {
      const url = new URL(req.url());
      return url.pathname === path + '/thumbnail' && url.searchParams.get('page') === '1' &&
        url.searchParams.get('revision') !== before.revision;
    }),
    save.click(),
  ]);
  expect(saved.status()).toBe(200);
  const doc = await saved.json();
  expect(doc.revision).not.toBe(before.revision);
  const edit = { revision: before.revision, pages: [2, 1] };
  expect(edits).toEqual([edit, edit]);
  for (const req of [file, cover]) expect(new URL(req.url()).searchParams.get('revision')).toBe(doc.revision);
  await expect(viewer.locator('.title h2')).toHaveText(doc.title);
  await expect(viewer.locator('.ocr-page h2')).toHaveText(['Sheet 2', 'Sheet 1']);
  await expect(viewer.locator('.textLayer')).toHaveText(['Binder 2', 'Binder 1']);
  await expectImage(viewer.locator('.pdf-thumb img').first());
  for (const variant of ['original', 'modified']) {
    const link = viewer.getByLabel('Download ' + variant);
    await expect(link).toHaveAttribute('download', '');
    const [download] = await Promise.all([page.waitForEvent('download'), link.click()]);
    const response = await request.get(path + '/file?variant=' + variant, { failOnStatusCode: true });
    const bytes = readFileSync(await download.path());
    expect(bytes.equals(await response.body())).toBe(true);
    expect(bytes.equals(pdf(binder))).toBe(variant === 'original');
  }
  await expect(viewer.locator('header .status')).toHaveText('Indexing for search');
  await button(viewer, 'Close reader').click();
  await expect(card(page, id).locator('.status')).toHaveText('Indexing for search');
  const settled = page.waitForResponse(async response => {
    const url = new URL(response.url());
    if (url.pathname !== docs || !url.searchParams.get('ids')?.split(',').includes(String(id))) return false;
    const { documents } = await response.json();
    return documents.some((d: { id: number; processing_stage?: string }) => d.id === id && !d.processing_stage);
  });
  await page.getByLabel('Search documents').fill('bicycle');
  // The loading state also hides the edited card. Releasing both embeddings
  // there can put it back in the results before the offscreen status poll.
  await expect(card(page, plan.documents.bicycle).locator('mark').first()).toHaveText(/bicycle/i);
  await expect(card(page, id)).toHaveCount(0);
  resume();
  await settled;
  await button(page, 'Clear search').click();
  await expect(card(page, id)).toBeVisible();
  await expect(card(page, id).locator('.status')).toHaveCount(0);
});

test('Merge retries keep their key, preserve chosen sources and clear deleted sources from stars', async ({ page, library }) => {
  const a = await uploadPdf(library, binder);
  const b = await uploadPdf(library, { pages: 1, label: 'Attachment', text: () => '## Cover' });
  const inputs = await Promise.all([b, a].map(async id => ({ id, revision: (await library.waitReady(id)).revision })));
  const paused = pdf({ pages: 1, label: 'Missing' });
  await library.register(paused, { pages: 1, markdown: 'Missing' });
  const resume = library.hold('ocr');
  const pending = await library.upload(paused, 'Missing');
  const merges: { key: string; body: unknown }[] = [];
  let reject!: () => void;
  const blocked = new Promise<void>(resolve => { reject = resolve; });
  let combined: number | undefined;
  await page.route('**' + docs + '/merge', async route => {
    const req = route.request();
    merges.push({ key: req.headers()['idempotency-key'], body: req.postDataJSON() });
    if (merges.length === 1) {
      await blocked;
      return route.fulfill({ status: 503, json: { detail: 'Please retry' } });
    }
    if (merges.length === 2) {
      // The transaction completes, but the browser never gets the acknowledgement.
      const saved = await route.fetch();
      combined = (await saved.json()).id;
      return route.abort('connectionreset');
    }
    return route.continue();
  });

  await page.goto('/');
  const viewer = reader(page);
  await card(page, a).click();
  await button(viewer, 'Merge documents').click();
  const picker = dialog(page, 'Merge documents');
  const order = picker.getByRole('list', { name: 'Merge order' });
  const available = picker.getByRole('list', { name: 'Available documents' });
  const remove = picker.getByRole('checkbox', { name: 'Delete source documents' });
  const submit = button(picker, 'Merge into PDF');
  await expect(remove).toBeChecked();
  await expect(order.locator('li')).toHaveCount(1);
  await expect(submit).toBeDisabled();
  await expect(available.locator('[data-id="' + pending + '"]')).toBeDisabled();
  resume();
  await library.waitReady(pending);
  const [search] = await Promise.all([
    page.waitForRequest('**' + docs + '/search'),
    picker.getByRole('searchbox').fill('  attachment  '),
  ]);
  expect(search.postDataJSON()).toMatchObject({ q: 'attachment', sort: 'recent' });
  expect(search.postDataJSON().semantic ?? false).toBe(false);
  await expect(available.getByRole('checkbox')).toHaveCount(1);
  await available.getByRole('checkbox', { name: 'Attachment' }).click();
  await button(order, 'Move Attachment up').click();
  await expect(order.locator('li').first()).toHaveAttribute('data-id', String(b));
  await Promise.all([page.waitForRequest('**' + docs + '/merge'), submit.click()]);
  try {
    await expect(remove).toBeDisabled();
  } finally {
    reject();
  }
  await expect(picker.getByRole('alert')).toHaveText('Please retry');
  await remove.uncheck();
  await expect(picker.getByRole('alert')).toBeHidden();
  await submit.click();
  await expect(picker.getByRole('alert')).toBeVisible();
  const [replay] = await Promise.all([page.waitForResponse('**' + docs + '/merge'), submit.click()]);
  expect(replay.status()).toBe(200);
  await expect(picker).toBeHidden();
  await expectProcessed(page);
  const retained = await readerId(page);
  expect(retained).toBe(combined);
  expect(merges[0].body).toEqual({ sources: inputs, delete_sources: true });
  expect(merges[1].body).toEqual({ sources: inputs, delete_sources: false });
  expect(merges[0].key).toBeTruthy();
  expect(merges[1].key).toBeTruthy();
  expect(merges[0].key).not.toBe(merges[1].key);
  expect(merges[1]).toEqual(merges[2]);
  await expect(viewer.locator('.textLayer').first()).toHaveText('Attachment 1');
  const headings = ['Cover', 'Sheet 1', 'Sheet 2', 'Sheet 3'];
  await expect(viewer.locator('.ocr-page h2')).toHaveText(headings);
  await button(viewer, 'Close reader').click();

  await page.setViewportSize({ width: 390, height: 760 });
  await button(page, 'Merge documents').click();
  await expect(remove).toBeChecked();
  await expect(remove).toBeInViewport();
  await expect(submit).toBeDisabled();
  expect(await picker.evaluate(node => node.scrollWidth <= node.clientWidth)).toBe(true);
  await button(picker, 'Cancel').click();
  await card(page, retained).click();
  await button(viewer, 'Show thumbnails').click();
  await button(viewer, 'Edit pages').click();
  await button(viewer, 'Move page 2 up').click();
  await button(viewer, 'Remove page 4').click();
  await button(viewer, 'Hide thumbnails').click();
  await button(viewer, 'OCR text').click();
  await expect(viewer.locator('.ocr-page h2')).toHaveText(['Sheet 1', 'Cover', 'Sheet 2']);
  await button(viewer, 'Cancel').click();
  await expect(viewer.locator('.ocr-page h2')).toHaveText(headings);
  await button(viewer, 'Close reader').click();

  await page.setViewportSize({ width: 1280, height: 900 });
  for (const id of [a, b, retained]) {
    await button(page.locator('.item[data-id="' + id + '"]'), 'Add to starred').click();
  }
  await card(page, a).click();
  await button(viewer, 'Merge documents').click();
  await expect(remove).toBeChecked();
  await available.getByRole('checkbox', { name: 'Attachment' }).click();
  await submit.click();
  await expect(picker).toBeHidden();
  await expectProcessed(page);
  const final = await readerId(page);
  expect(merges).toHaveLength(4);
  expect(merges[3].body).toEqual({ sources: inputs.reverse(), delete_sources: true });
  expect(merges[3].key).toBeTruthy();
  expect(merges[3].key).not.toBe(merges[2].key);
  await expect(viewer.locator('.textLayer').first()).toHaveText('Binder 1');
  await button(viewer, 'Close reader').click();
  await expect(card(page, final)).toBeVisible();
  await expect(card(page, a)).toHaveCount(0);
  await expect(card(page, b)).toHaveCount(0);
  expect(await page.evaluate(() => JSON.parse(localStorage.getItem('loom.stars')!))).toEqual([retained]);
  await button(page, 'Starred 1').click();
  await expect(page.locator('.item .document')).toHaveCount(1);
  await expect(card(page, retained)).toBeVisible();
  await button(page, 'Merge documents').click();
  await expect(available.locator('[data-id="' + final + '"]')).toBeVisible();
  for (const id of [a, b]) await expect(available.locator('[data-id="' + id + '"]')).toHaveCount(0);
  await button(picker, 'Cancel').click();
});
