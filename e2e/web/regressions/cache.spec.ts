import type { Page } from '@playwright/test';
import { expect, test } from './fixtures.js';
import { padding, pdf } from './pdf.js';
import { uploadPdf } from './reader.js';
import { button, card, expectImage, reader } from '../ui.js';

// Routing disables Chromium's own HTTP cache. Count browser requests only,
// so API calls simulating another client do not affect the assertions.
test.beforeEach(async ({ page }) => {
  await page.route('**/api/v1/documents/**', route => route.continue());
});

function observe(page: Page) {
  const requests: URL[] = [];
  page.on('request', req => {
    const url = new URL(req.url());
    if (url.pathname.startsWith('/api/v1/documents/')) requests.push(url);
  });
  return (id: number) => {
    const path = `/api/v1/documents/${id}`;
    const files = requests.filter(url => url.pathname === path + '/file');
    const details = requests.filter(url => url.pathname === path);
    const thumbnails = requests.filter(url => url.pathname === path + '/thumbnail');
    return {
      counts: { details: details.length, files: files.length },
      files, thumbnails,
    };
  };
}

async function readable(page: Page, label: string, text = `OCR ${label} 1`) {
  await expect(reader(page).locator('.ocr-page').first()).toContainText(text);
  const first = page.locator('.pdf-page[data-page="1"]');
  await expect(first.locator('canvas')).toBeInViewport();
  await expect(first.locator('.textLayer')).toHaveText(`${label} 1`);
}

async function close(page: Page) {
  await button(page, 'Close reader').click();
  await expect(reader(page)).toBeHidden();
}

test('fresh summaries invalidate changed OCR independently of PDF and cover revisions', async ({ page, library, request }) => {
  const label = 'Statement';
  const bytes = pdf({ pages: 1, label });
  const id = await uploadPdf(library, { pages: 1, label });
  const log = observe(page);
  await page.clock.setFixedTime('2026-03-01T00:00:00Z');
  const cover = card(page, id).locator('.preview img');
  const sort = page.getByLabel('Sort documents');

  async function publish(title: string, corrected: boolean) {
    await library.register(bytes, {
      markdown: `# ${title}`, pages: 1,
      page_corrections: corrected ? [{ page: 1, clockwise: 90, deskew: -1.5, confidence: 0.99 }] : [],
    });
    const response = await request.post(`/api/v1/documents/${id}/reprocess`);
    expect(response.status()).toBe(202);
    const updated = await library.waitReady(id);
    expect(updated.title).toBe(title);
    return updated.revision;
  }

  async function visit(text: string, details: number, files: number, corrected = false) {
    await card(page, id).click();
    await readable(page, label, text);
    if (corrected) {
      const surface = reader(page).locator('.pdf-surface');
      await expect(surface).toHaveAttribute('style', /rotate\(88\.5deg\)/);
      await button(page, 'Original orientation').click();
      await expect(surface).toHaveAttribute('style', /rotate\(0deg\)/);
    }
    await close(page);
    expect(log(id).counts).toEqual({ details, files });
  }

  await page.goto('/');
  await expectImage(cover);
  await button(page, 'List view').click();
  await expect(cover).toHaveCount(0);
  await button(page, 'Grid view').click();
  await expectImage(cover);
  expect(log(id).thumbnails).toHaveLength(1);
  await button(page, 'List view').click();
  await visit('OCR Statement 1', 1, 1);
  await visit('OCR Statement 1', 1, 1);

  const first = await publish('Corrected transcript', false);
  await sort.selectOption('oldest');
  await expect(card(page, id).locator('strong')).toHaveText('Corrected transcript');
  await visit('Corrected transcript', 2, 1);
  const second = await publish('Rotated statement', true);
  expect(second).not.toBe(first);
  await sort.selectOption('title');
  await expect(card(page, id).locator('strong')).toHaveText('Rotated statement');
  await button(page, 'Grid view').click();
  await expectImage(cover);
  await button(page, 'List view').click();
  await visit('Rotated statement', 3, 2, true);
  await visit('Rotated statement', 3, 2, true);
  for (const urls of [log(id).thumbnails, log(id).files])
    expect(urls.map(url => url.searchParams.get('revision'))).toEqual([first, second]);

  await page.reload();
  await visit('Rotated statement', 4, 3, true);
  // The list stays open while another client publishes a newer transcript.
  expect(await publish('Updated statement', true)).toBe(second);
  await page.clock.setFixedTime('2026-03-01T00:05:01Z');
  await visit('Updated statement', 5, 3, true);
  await visit('Updated statement', 5, 3, true);
});

test('retry only the failed side and reuse both successful responses', async ({ page, library }) => {
  const log = observe(page);
  const detail = await uploadPdf(library, { pages: 1, label: 'Transcript' });
  const file = await uploadPdf(library, { pages: 1, label: 'Paper' });
  for (const path of [`${detail}`, `${file}/file?*`])
    await page.route(`**/api/v1/documents/${path}`, route =>
      route.fulfill({ status: 503, json: { detail: 'Try again' } }), { times: 1 });

  await page.goto('/');
  for (const id of [detail, file]) {
    const missingText = id === detail;
    for (const retry of [true, false]) {
      await card(page, id).click();
      if (retry) {
        if (missingText) await expect(reader(page).locator('.textLayer')).toHaveText('Transcript 1');
        else await expect(reader(page).locator('.ocr-page')).toContainText('OCR Paper 1');
        await button(page, missingText ? 'Retry loading text' : 'Retry page 1').click();
      }
      await readable(page, missingText ? 'Transcript' : 'Paper');
      await close(page);
      expect(log(id).counts).toEqual(missingText ? { details: 2, files: 1 } : { details: 1, files: 2 });
    }
  }
});

test('a large PDF reuses byte ranges and evicts the least recently viewed thumbnail', async ({ page, library }) => {
  const label = 'Journal';
  const id = await uploadPdf(library, { pages: 48, label, padding });
  const log = observe(page);
  const path = `/api/v1/documents/${id}`;
  const ranges: string[] = [];
  page.on('response', response => {
    if (new URL(response.url()).pathname === path + '/file')
      ranges.push(response.headers()['content-range']);
  });
  // Keep the genuine JPEG and pad beyond its end marker. Only two of the
  // three 6 MiB responses can fit in the 16 MiB thumbnail cache.
  await page.route(`**${path}/thumbnail?*`, async route => {
    const params = new URL(route.request().url()).searchParams;
    if (params.get('width') !== '212' || !['1', '24', '48'].includes(params.get('page')!))
      return route.continue();
    const response = await route.fetch();
    expect(response.ok()).toBe(true);
    const bytes = await response.body();
    const body = Buffer.alloc(6 * 1024 ** 2);
    bytes.copy(body);
    await route.fulfill({ contentType: 'image/jpeg', body });
  });

  async function rail(n: number, expected: number) {
    const image = (index: number) => reader(page).locator(`.pdf-thumb-row[data-source-page="${index}"] img`);
    await expectImage(image(n));
    const calls = log(id).thumbnails.filter(({ searchParams: p }) =>
      p.get('width') === '212' && Number(p.get('page')) === n);
    expect(calls).toHaveLength(expected);
    await expect(image(n === 1 ? 48 : 1)).not.toHaveAttribute('src');
  }

  await page.goto('/');
  await card(page, id).click();
  await readable(page, label);
  await rail(1, 1);
  await rail(24, 1);
  await rail(1, 1);
  await rail(48, 1);
  await rail(1, 1);
  await rail(24, 2);
  await close(page);

  const calls = ranges.length;
  expect(calls).toBeGreaterThanOrEqual(2);
  const spans = ranges.map(header => {
    expect(header).toMatch(/^bytes \d+-\d+\/\d+$/);
    return header.match(/\d+/g)!.map(Number);
  });
  expect(spans[0][0]).toBe(0);
  expect(spans.some(([, end, size]) => end === size - 1)).toBe(true);
  expect(spans.reduce((n, [start, end]) => n + end - start + 1, 0)).toBeLessThan(padding);

  await card(page, id).click();
  await readable(page, label);
  await rail(1, 1);
  await close(page);
  expect(log(id).counts).toEqual({ files: calls, details: 1 });
  for (const url of log(id).thumbnails) expect(['440', '212']).toContain(url.searchParams.get('width'));
});

test('reader promotes hits and evicts both halves of the oldest of 17 documents', async ({ page, library }) => {
  const ids: number[] = [];
  const label = (n: number) => `Issue ${n}`;
  for (let n = 0; n < 17; n++) {
    const bytes = pdf({ pages: 1, label: label(n) });
    await library.register(bytes, { pages: 1, markdown: `OCR ${label(n)} 1` });
    ids.push(await library.upload(bytes, label(n)));
  }
  for (const id of ids) await library.waitReady(id);
  const log = observe(page);
  await page.setViewportSize({ width: 1280, height: 2200 });
  await page.goto('/');
  await button(page, 'List view').click();
  async function visit(index: number, calls = 1) {
    const id = ids[index];
    await card(page, id).click();
    await readable(page, label(index));
    await close(page);
    expect(log(id).counts).toEqual({ details: calls, files: calls });
  }
  for (let n = 0; n < 16; n++) await visit(n);
  await visit(0);
  await visit(16);
  await visit(0);
  await visit(1, 2);
});
