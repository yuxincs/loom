import { expect, test } from './fixtures.js';
import { plan } from './harness.js';
import { card, reader } from './ui.js';

test('windowed grid and list preserve the reading position and reset on search', async ({ page, request }) => {
  const total = 1207;
  const middle = (total + 1) / 2;
  const id = plan.documents.bicycle;
  const response = await request.get(`/api/v1/documents?ids=${id}`);
  const { documents: [receipt] } = await response.json();
  const title = (n: number) => n === middle ? receipt.title : `Catalog ${String(n).padStart(4, '0')}`;
  const offsets = new Set<number>();

  // Pad only the unfiltered library. The central receipt, its PDF, search
  // and the starred filter still come from the isolated backend.
  await page.route('**/api/v1/documents?*', async route => {
    const params = new URL(route.request().url()).searchParams;
    if (params.has('ids')) return route.continue();
    const offset = Number(params.get('offset'));
    const limit = Number(params.get('limit'));
    expect(limit).toBeGreaterThan(0);
    expect(limit).toBeLessThanOrEqual(100);
    offsets.add(offset);
    const documents = Array.from({ length: Math.min(limit, total - offset) }, (_, i) => {
      const n = offset + i + 1;
      return n === middle ? receipt : {
        ...receipt, id: 10_000 + n, title: title(n), original: false, snippet: '',
      };
    });
    await route.fulfill({ json: { documents, total, indexed: total, indexed_chunks: total, total_chunks: total } });
  });

  async function visible(n: number) {
    const item = page.locator(`.item[aria-posinset="${n}"][aria-setsize="${total}"]`);
    await expect(item.locator('.document strong')).toHaveText(title(n));
    await expect(item).toBeInViewport({ ratio: 0.95 });
    const titles = await page.locator('.item .document strong').allTextContents();
    expect(new Set(titles).size).toBe(titles.length);
    expect(titles.length).toBeLessThan(80);
  }

  await page.goto('/');
  await visible(1);
  await expect(page.getByLabel(/^(Previous|Next) results$/)).toHaveCount(0);
  for (const mode of ['Grid', 'List']) {
    await page.getByLabel(`${mode} view`).click();
    await expect(page.locator(`.${mode.toLowerCase()} .document`).first()).toBeVisible();
    await page.evaluate(() => window.scrollTo(0, (document.documentElement.scrollHeight - innerHeight) / 2));
    await card(page, id).scrollIntoViewIfNeeded();
    await visible(middle);
    const before = await page.evaluate(() => scrollY);
    await card(page, id).click();
    await expect(page.locator('.ocr-page')).toContainText('Serial VIOLET-71');
    if (mode === 'List') await reader(page).getByLabel('Add to starred').click();
    await page.getByLabel('Close reader').click();
    await visible(middle);
    expect(Math.abs(await page.evaluate(() => scrollY) - before)).toBeLessThan(5);

    await page.evaluate(() => window.scrollTo(0, document.documentElement.scrollHeight));
    await visible(total);
    await page.getByLabel('Search documents').fill('VIOLET-71');
    await expect(card(page, id).locator('mark').first()).toBeVisible();
    expect(await page.evaluate(() => scrollY)).toBe(0);
    await page.getByLabel('Clear search').click();
    await visible(1);
  }
  expect(Math.max(...offsets)).toBeGreaterThanOrEqual(total - 100);
  expect(offsets.size).toBeLessThan(Math.ceil(total / 100));

  await page.locator('nav').getByRole('button', { name: /^Starred/ }).click();
  await expect(page.locator('.item .document strong')).toHaveText([receipt.title]);
  await page.getByLabel('Remove from starred').click();
  await expect(page.getByText('Star documents to find them here.')).toBeVisible();
  await page.getByText('View all documents').click();
  await page.getByLabel('Grid view').click();
  await visible(1);
  await page.setViewportSize({ width: 390, height: 844 });
  await expect.poll(() => page.locator('.item').first().evaluate(el => el.clientWidth)).toBeGreaterThan(320);
  await page.evaluate(() => window.scrollTo(0, document.documentElement.scrollHeight));
  await visible(total);
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
});
