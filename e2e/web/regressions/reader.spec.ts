import type { Locator, Page } from '@playwright/test';
import { expect, test, type Library } from './fixtures.js';
import { externalLink, padding } from './pdf.js';
import { crop, uploadPdf } from './reader.js';
import { button, card } from '../ui.js';

const pages = 24;
const sheet = (page: Page, n: number) => page.locator(`.pdf-page[data-page="${n}"]`);
const text = (page: Page, n: number) => page.locator(`.ocr-page[data-page="${n}"]`);
const rail = (page: Page) => page.getByLabel('Page thumbnails', { exact: true });
const thumb = (page: Page, n: number) => button(page, `Go to page ${n}`);

async function openMixed(page: Page, library: Library) {
  const id = await uploadPdf(library, {
    pages, mixed: true, figures: [[1, 0], [17, 0]],
    text(n) {
      if (n === 3) return '';
      let body = `## Receipt ${n}\n\n🧾 Cafe\u0301 · 京都`;
      if (n === 1 || n === 17) body += `\n\n![Stamp ${n}](${crop(n)})`;
      if (n === 7) body += '\n\n|Units|Cost|\n|---|---|' + '\n|35|12|'.repeat(48);
      return body;
    },
  });
  await page.goto('/');
  await card(page, id).click();
  await expect(page.locator('.ocr-page')).toHaveCount(pages);
  return id;
}

async function aligned(page: Page) {
  // Each pair must share both edges, even if its table is taller than the scan.
  await expect.poll(() => page.locator('.reader-pages').evaluate(view => {
    const scrolls = (el: Element) => el.scrollHeight > el.clientHeight + 1 &&
      ['auto', 'scroll'].includes(getComputedStyle(el).overflowY);
    if (!scrolls(view) || Array.from(view.querySelectorAll('*')).some(scrolls)) return 'nested scrollbar';
    const sheets = Array.from(view.querySelectorAll<HTMLElement>('.pdf-page'));
    for (const [i, pdf] of sheets.entries()) {
      const ocr = view.querySelector(`.ocr-page[data-page="${i + 1}"]`);
      if (!ocr || pdf.dataset.page !== String(i + 1)) return `missing sheet ${i + 1}`;
      const a = pdf.getBoundingClientRect(), b = ocr.getBoundingClientRect();
      if (a.right > b.left + 1 || Math.abs(a.top - b.top) > 1 || Math.abs(a.bottom - b.bottom) > 1)
        return `misaligned sheet ${i + 1}`;
    }
    return sheets.length;
  })).toBe(pages);
}

async function current(page: Page, n: number) {
  await expect(thumb(page, n)).toHaveAttribute('aria-current', 'page');
  await expect(thumb(page, n)).toBeInViewport();
  await expect(sheet(page, n)).toBeInViewport();
  await expect(text(page, n)).toBeInViewport();
}

async function rendered(page: Page, n: number) {
  await expect(sheet(page, n).locator('.pdf-surface canvas')).toBeInViewport();
  await expect(sheet(page, n).locator('.textLayer')).toHaveText(`Selectable sheet ${n}`);
  expect(await page.locator('.pdf-page canvas').count()).toBeLessThanOrEqual(12);
  expect(await page.locator('.pdf-page .textLayer:has(span)').count()).toBeLessThanOrEqual(12);
}

function paintedWidth(sheet: Locator) {
  return sheet.locator('canvas').evaluate((canvas: HTMLCanvasElement) => {
    const [r, g, b, a] = canvas.getContext('2d')!
      .getImageData(canvas.width * .1, canvas.height * .075, 1, 1).data;
    return a > 240 && g > r + 50 && b > r + 20 ? canvas.width : 0;
  });
}

test('mixed sheets and Unicode OCR scroll together, including tables and zoomed scans', async ({ page, library }) => {
  const id = await openMixed(page, library);
  const view = page.locator('.reader-pages');
  await expect(page.locator('.reader .switch')).toHaveCount(0);
  await expect(page.getByLabel(/^(Previous|Next) page$/)).toHaveCount(0);
  await expect(page.locator('.ocr-page').getByText(/^Page \d+$/)).toHaveCount(0);
  expect(await page.locator('.ocr-page').evaluateAll(nodes => nodes.map(n => n.ariaLabel)))
    .toEqual(Array.from({ length: pages }, (_, i) => `OCR page ${i + 1}`));
  await expect(text(page, 3)).toContainText('No text on this page.');
  await expect(text(page, 4).locator('h2')).toHaveText('Receipt 4');
  await expect(text(page, pages)).toContainText('🧾 Cafe\u0301 · 京都');
  const rows = text(page, 7).locator('tbody tr');
  await expect(rows).toHaveCount(48);
  for (const n of [1, 17])
    await expect(text(page, n).getByAltText(`Stamp ${n}`))
      .toHaveAttribute('src', new RegExp(`^/api/v1/documents/${id}/images/[0-9]+$`));

  await current(page, 1);
  await rendered(page, 1);
  await aligned(page);
  await sheet(page, 1).hover();
  const distance = await sheet(page, 1).evaluate(el => el.clientHeight);
  await page.mouse.wheel(0, distance);
  await current(page, 2);
  await text(page, 2).hover();
  await page.mouse.wheel(0, -distance);
  await current(page, 1);
  await rows.last().evaluate(el => el.scrollIntoView({ block: 'center' }));
  await current(page, 7);
  await expect.poll(() => sheet(page, 8).locator('.paper').evaluate(el =>
    !!el.querySelector('canvas') && el.clientWidth > el.clientHeight)).toBe(true);
  await aligned(page);

  await thumb(page, 17).click();
  await current(page, 17);
  const width = () => paintedWidth(sheet(page, 17));
  await expect.poll(width).toBeGreaterThan(0);
  const before = await width();
  const left = () => text(page, 17).evaluate(el => el.getBoundingClientRect().x);
  const fixed = await left();
  await button(page, 'Zoom in').click();
  await expect.poll(width).toBeGreaterThan(before);
  await expect.poll(() => view.evaluate(el =>
    el.scrollLeft > 0 && el.scrollLeft + el.clientWidth < el.scrollWidth)).toBe(true);
  for (const edge of ['left', 'right']) {
    await view.evaluate((el, side) => { el.scrollLeft = side === 'left' ? 0 : el.scrollWidth; }, edge);
    expect(Math.abs(await left() - fixed)).toBeLessThan(1);
  }
  await aligned(page);
  await button(page, 'Zoom out').click();
  await current(page, 17);
  await button(page, 'Hide thumbnails').click();
  await expect(rail(page)).toBeHidden();
  await expect(sheet(page, 17)).toBeInViewport();
  await button(page, 'Show thumbnails').click();
  await current(page, 17);
  await expect(sheet(page, 1).locator('canvas, .textLayer span')).toHaveCount(0);
  await button(page, 'Zoom in').click();
  await view.evaluate(el => { el.scrollTop = el.scrollHeight; });
  await current(page, pages);
  await rendered(page, pages);
});

test('reader keeps the active page across split, single-pane and mobile layouts', async ({ page, library }) => {
  await openMixed(page, library);
  await thumb(page, 17).click();
  await current(page, 17);
  await page.setViewportSize({ width: 1024, height: 800 });
  await expect(page.locator('.ocr-page:visible')).toHaveCount(0);
  await button(page, 'OCR text').click();
  await expect(page.locator('.pdf-page:visible')).toHaveCount(0);
  await expect(text(page, 17)).toBeInViewport();
  await text(page, 10).evaluate(el => el.scrollIntoView({ block: 'center' }));
  // The rail is hidden in text mode but still tracks the active sheet.
  await expect(page.locator('.pdf-thumbnails [aria-current="page"]')).toHaveText('10');
  await button(page, 'Original').click();
  await expect(sheet(page, 10)).toBeInViewport();
  await page.setViewportSize({ width: 1280, height: 900 });
  await current(page, 10);
  await aligned(page);

  await page.setViewportSize({ width: 390, height: 844 });
  await button(page, 'Show thumbnails').click();
  await expect(rail(page)).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(rail(page)).toBeHidden();
  await button(page, 'Show thumbnails').click();
  await thumb(page, 9).click();
  await expect(rail(page)).toBeHidden();
  await expect(sheet(page, 9)).toBeInViewport();
  await button(page, 'OCR text').click();
  await expect(text(page, 9)).toBeInViewport();
  await button(page, 'Original').click();
  // At low zoom both last sheets are visible. Preserve the explicit choice.
  await button(page, 'Zoom out').click();
  await button(page, 'Zoom out').click();
  for (const n of [pages, pages - 1]) {
    await button(page, 'Show thumbnails').click();
    await thumb(page, n).click();
    await expect(rail(page)).toBeHidden();
    await expect(page.locator('.pdf-location span')).toHaveText(`${n} of ${pages}`);
    await expect(sheet(page, n)).toBeInViewport();
  }
});

test('long PDFs render a bounded window, allow text selection and filter link actions', async ({ page, library }) => {
  const count = 96;
  const jump = count / 2;
  const id = await uploadPdf(library, { pages: count, mixed: true, jump, padding });
  await page.goto('/');
  await card(page, id).click();
  await expect(page.locator('.pdf-page')).toHaveCount(count);
  await rendered(page, 1);
  const first = sheet(page, 1);
  const heading = first.locator('.textLayer').getByText('Selectable sheet 1', { exact: true });
  await expect(heading).toBeInViewport();
  const box = (await heading.boundingBox())!;
  const y = box.y + box.height / 2;
  await page.mouse.move(box.x + 1, y);
  await page.mouse.down();
  await page.mouse.move(box.x + box.width - 1, y, { steps: 8 });
  await page.mouse.up();
  expect(await page.evaluate(() => window.getSelection()?.toString())).toContain('sheet');
  await page.evaluate(() => window.getSelection()?.removeAllRanges());

  const links = first.locator('.pdf-links a');
  await expect(links).toHaveCount(2);
  const external = first.getByRole('link', { name: externalLink });
  await expect(external).toHaveAttribute('href', externalLink);
  await expect(external).toHaveAttribute('target', '_blank');
  await expect(external).toHaveAttribute('rel', /\b(noopener|noreferrer)\b/);
  const internal = first.getByRole('link', { name: `Go to page ${jump}` });
  await expect(internal).toHaveAttribute('href', `#page=${jump}`);
  await internal.click();
  await rendered(page, jump);
  await expect(page.locator('.pdf-location span')).toHaveText(`${jump} of ${count}`);
  await expect(first.locator('canvas, .textLayer span')).toHaveCount(0);
  await thumb(page, count).click();
  await rendered(page, count);
  await expect(sheet(page, jump).locator('canvas')).toHaveCount(0);
});

test('legacy transcripts pair only complete standalone page markers with physical sheets', async ({ page, library }) => {
  const id = await uploadPdf(library, { pages, mixed: true });
  const marker = '\n\n<!-- page-break -->\n\n';
  const blanks = [1, 3, 4, pages];
  const content = Array.from({ length: pages }, (_, i) =>
    blanks.includes(i + 1) ? '' : `## Sheet ${i + 1}`).join(marker).trim();
  // A modern server refuses malformed page maps. Substitute just this field
  // and the legacy transcript, retaining the actual file and document details.
  let legacy: object = { content: 'Legacy OCR', page_ranges: [] };
  await page.route(`**/api/v1/documents/${id}`, async route => {
    const response = await route.fetch();
    await route.fulfill({ response, json: { ...await response.json(), ...legacy, detail_revision: undefined } });
  });
  await page.goto('/');
  await card(page, id).click();
  const ocr = page.locator('.ocr-page');
  await expect(ocr).toHaveText('Legacy OCR');
  await button(page, 'Close reader').click();
  legacy = { content, page_ranges: [] };
  await card(page, id).click();
  for (const n of blanks) await expect(text(page, n)).toContainText('No text on this page.');
  await expect(text(page, 5).locator('h2')).toHaveText('Sheet 5');
  await aligned(page);
  for (const malformed of [
    { content: content.replace(marker, '\n\n'), page_ranges: [] },
    { content: content.replace(marker, ' <!-- page-break --> '), page_ranges: [] },
    { content, page_ranges: [{ page: 1, start: 0, end: 1 }] },
  ]) {
    await button(page, 'Close reader').click();
    legacy = malformed;
    await card(page, id).click();
    await expect(ocr).toHaveCount(1);
    await expect(ocr).toContainText(/\bSheet 2\b/);
    await expect(ocr).toContainText(`Sheet ${pages - 1}`);
  }
  await button(page, 'Close reader').click();
  legacy = { content: '', page_ranges: Array.from({ length: pages }, (_, i) => ({ page: i + 1, start: 0, end: 0 })) };
  await card(page, id).click();
  await expect(ocr.locator('.ocr-placeholder')).toHaveText(Array(pages).fill('No text on this page.'));
  await aligned(page);
});
