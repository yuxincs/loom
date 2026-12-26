import type { Request } from '@playwright/test';
import { expect, test } from './fixtures.js';
import { plan } from './harness.js';
import { uploadPdf } from './reader.js';
import { button, card, dialog } from './ui.js';

const metrics = '/api/v1/metrics';
const search = '/api/v1/documents/search';
const labels = ['OCR', 'Metadata generation', 'Embedding', 'Reranking', 'Search'];
const percentiles = ['P25', 'P50', 'P75', 'P90', 'P99'];

test('Only completed searches record latency, including cached and empty results', async ({ page, request, library }) => {
  // Create real progress for the refresh bar without changing a shared scan.
  const id = await uploadPdf(library, { pages: 1, label: 'Latency report' });
  expect((await request.post('/api/v1/documents/' + id + '/reprocess')).status()).toBe(202);
  await library.waitReady(id);
  const initial = await (await request.get(metrics)).json();
  const before = initial.metrics.find((row: { name: string }) => row.name === 'search').count;

  const samples: Request[] = [];
  const queries: Request[] = [];
  page.on('request', req => {
    const { pathname } = new URL(req.url());
    if (pathname === metrics + '/search') samples.push(req);
    if (pathname === search) queries.push(req);
  });
  await page.goto('/');
  await expect(card(page, id)).toBeVisible();
  const input = page.getByLabel('Search documents');
  await expect(page.getByLabel('Semantic search')).toHaveCount(0);
  await input.fill('bicycle');
  await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')));
  await expect(card(page, plan.documents.bicycle).locator('mark').first()).toHaveText(/bicycle/i);
  expect(samples).toHaveLength(0);

  async function measure(term: string, count: number) {
    const [response] = await Promise.all([
      page.waitForResponse('**' + metrics + '/search'),
      input.fill(term),
    ]);
    expect(response.status()).toBe(204);
    expect(samples).toHaveLength(count);
    const req = response.request();
    expect(req.method()).toBe('POST');
    expect(new URL(req.url()).search).toBe('');
    const body = req.postDataJSON();
    expect(Object.keys(body)).toEqual(['duration_ms']);
    // Includes the 220 ms debounce, even for a cached result.
    expect(body.duration_ms).toBeGreaterThanOrEqual(205);
    expect(body.duration_ms).toBeLessThan(10_000);
  }

  const meter = card(page, plan.documents.january).locator('mark').first();
  await measure('meter', 1);
  await expect(meter).toHaveText(/meter/i);
  await button(page, 'List view').click();
  await page.route('**' + search, route =>
    route.fulfill({ status: 503, json: { detail: 'Unavailable' } }), { times: 1 });
  await input.fill('broken');
  await expect(page.getByRole('alert')).toContainText('Unavailable');
  expect(samples).toHaveLength(1);

  // An empty starred filter guarantees no results even with semantic search.
  await button(page, 'Clear search').click();
  await button(page, 'Starred 0').click();
  await expect(page.locator('main .empty')).toContainText('Star documents');
  let release!: () => void;
  const delayed = new Promise<void>(resolve => { release = resolve; });
  await page.route('**' + search, async route => {
    await delayed;
    await route.continue();
  }, { times: 1 });
  const [stale] = await Promise.all([page.waitForRequest('**' + search), input.fill('  stale  ')]);
  expect(stale.postDataJSON().q).toBe('stale');
  try {
    await measure('empty', 2);
  } finally {
    release();
  }
  await expect(page.locator('main .empty')).toContainText('No documents found.');
  await button(page, 'View all documents').click();
  await expect(card(page, id)).toBeVisible();
  await measure('meter', 3);
  await expect(meter).toHaveText(/meter/i);
  await expect(page.locator('.indexed')).toHaveCount(0);
  expect(queries.filter(q => q.postDataJSON().q === 'meter')).toHaveLength(1);
  for (const req of queries) {
    expect(req.postDataJSON()).toMatchObject({ semantic: true, sort: 'relevance' });
  }

  const panel = dialog(page, 'Development metrics');
  const rows = panel.locator('tbody tr');
  async function showMetrics() {
    const [response] = await Promise.all([
      page.waitForResponse('**' + metrics), button(page, 'Development metrics').click(),
    ]);
    const report = await response.json();
    const { applied, staged, total } = report.refresh;
    expect(applied).toBeGreaterThan(0);
    await expect(panel.getByRole('progressbar')).toHaveAttribute('max', String(total));
    await expect(panel.getByRole('progressbar')).toHaveAttribute('value', String(applied + staged));
    await expect(panel.locator('tbody th')).toHaveText(labels);
    expect(await panel.evaluate(node => node.clientHeight <= node.firstElementChild!.clientHeight + 2)).toBe(true);
    return report;
  }
  const report = await showMetrics();
  await expect(panel.locator('thead th')).toHaveText(['Operation', 'Samples', ...percentiles]);
  for (const [index, metric] of report.metrics.entries()) {
    const row = rows.nth(index);
    if (metric.name !== 'rerank') expect(metric.count).toBeGreaterThan(0);
    if (metric.name === 'search') expect(metric.count).toBe(before + 3);
    await expect(row.locator('.sample-count')).toHaveText(metric.count.toLocaleString('en-US'));
    for (const name of percentiles) {
      const value = metric[name.toLowerCase()];
      const cell = row.locator('[data-percentile="' + name + '"]');
      if (value == null) await expect(cell).toHaveText('—');
      else if (value > 0 && value < 0.0001) await expect(cell).toHaveText('<0.0001');
      else {
        const shown = Number((await cell.innerText()).replaceAll(',', ''));
        const decimals = value < 0.1 ? 4 : value < 100 ? 2 : value < 1000 ? 1 : 0;
        expect(Math.abs(shown - value)).toBeLessThanOrEqual(0.50001 * 10 ** -decimals);
      }
    }
  }
  const [refresh] = await Promise.all([
    page.waitForResponse('**' + metrics), button(panel, 'Refresh metrics').click(),
  ]);
  expect(refresh.ok()).toBe(true);
  await page.keyboard.press('Escape');
  await expect(panel).toHaveCount(0);
  await expect(input).toHaveValue('meter');

  await page.setViewportSize({ width: 360, height: 740 });
  await button(page, 'Open navigation').click();
  await showMetrics();
  expect(await panel.evaluate(node => node.scrollWidth <= node.clientWidth)).toBe(true);
  expect(await panel.locator('td').evaluateAll(cells => cells.every(c => c.scrollWidth <= c.clientWidth))).toBe(true);
  await button(panel, 'Close metrics').click();
  await expect(panel).toBeHidden();
  expect(samples).toHaveLength(3);
});
