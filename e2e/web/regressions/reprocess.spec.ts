import { test, expect } from './fixtures.js';
import { pdf } from './pdf.js';
import { button, card, expectProcessed, expectReading, reader, requestReprocess } from '../ui.js';

test('A failed reprocess preserves the published PDF until its replacement is ready', async ({ page, library }) => {
  const bytes = pdf({ pages: 1, label: 'Woodland Cinema' });
  const title = 'My custom title';
  const previous = { pages: 1, markdown: '# Cinema\n\nTotal 18.9S' };
  await library.register(bytes, previous);
  const id = await library.upload(bytes, title);
  const { revision } = await library.waitReady(id);

  await page.goto('/');
  await card(page, id).click();
  await expectReading(page, id);
  const viewer = reader(page);
  const action = button(viewer, 'Reprocess');
  const failure = viewer.getByText('Reprocessing failed', { exact: true });
  const original = viewer.getByLabel('Download original');
  const modified = viewer.getByLabel('Download modified');
  const file = `/api/v1/documents/${id}/file`;
  await expect(action).toHaveAttribute('title', 'Reprocess document and replace its title');

  async function readable(name: string, text: string) {
    await expect(viewer.locator('.title h2')).toHaveText(name);
    await expect(viewer.locator('.ocr-page')).toContainText(text);
    await expect(viewer.locator('.pdf-surface canvas')).toBeInViewport();
    await expect(viewer.locator('.textLayer')).toHaveText('Woodland Cinema 1');
  }

  async function unchanged() {
    await readable(title, 'Total 18.9S');
    await expect(original).toHaveAttribute('href', `${file}?revision=${revision}`);
    await expect(modified).toHaveCount(0);
  }

  async function queue() {
    const release = library.hold('ocr');
    await requestReprocess(page);
    await expect(viewer.locator('header .status:not(.failed)')).toBeVisible();
    await expect(action).toBeDisabled();
    await expect(failure).toBeHidden();
    await unchanged();
    release();
  }

  await unchanged();
  // A boundary past the end of the OCR text exercises Core's real rejection path.
  await library.register(bytes, { ...previous, page_ranges: [{ page: 1, start: 0, end: 99999 }] });
  await queue();
  await expect(failure).toBeVisible();
  await unchanged();

  const replacement = 'Woodland Cinema receipt';
  await library.register(bytes, {
    pages: 1, markdown: `# ${replacement}\n\nTotal 18.95`,
    page_corrections: [{ page: 1, clockwise: 90, deskew: 0, confidence: 0.99 }],
  });
  const [response] = await Promise.all([
    page.waitForResponse(r => {
      const url = new URL(r.url());
      return url.pathname === file && url.searchParams.get('revision') !== revision;
    }),
    queue(),
  ]);
  expect(response.ok()).toBe(true);
  await expectProcessed(page);
  await readable(replacement, 'Total 18.95');
  const updated = new URL(response.url()).searchParams.get('revision');
  expect(updated).toBeTruthy();
  await expect(original).toHaveAttribute('href', `${file}?revision=${updated}&variant=original`);
  await expect(modified).toHaveAttribute('href', `${file}?revision=${updated}&variant=modified`);
  await button(viewer, 'Close reader').click();
  await expect(card(page, id).locator('strong')).toHaveText(replacement);
});
