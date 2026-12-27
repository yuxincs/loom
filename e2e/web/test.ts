// Common browser checks also run for the shared adapter.
import { test as base, expect, type Request } from '@playwright/test';

const docs = '/api/v1/documents';

// A query belongs in a JSON request body, never in URL history or access logs.
function checkRequest(request: Request) {
  const url = new URL(request.url());
  if (url.pathname === docs + '/search') {
    expect(request.method()).toBe('POST');
    expect(url.search).toBe('');
    expect(request.headers()['content-type'].split(';')[0]).toBe('application/json');
    const { q, limit, offset, semantic = false, duplicates = false, collection = 0, ids = '' } = request.postDataJSON();
    expect(q).toBeTruthy();
    expect(q.trim()).toBe(q);
    expect([offset, limit, collection].every(Number.isSafeInteger)).toBe(true);
    expect(typeof semantic).toBe('boolean');
    expect(typeof duplicates).toBe('boolean');
    expect(typeof ids).toBe('string');
  } else if (url.pathname === docs && request.method() === 'GET') {
    expect(url.searchParams.has('q') || url.searchParams.has('semantic')).toBe(false);
  }
}

export const test = base.extend({
  page: async ({ page }, use) => {
    const documents: Request[] = [];
    page.on('request', request => {
      const url = new URL(request.url());
      if (url.pathname === docs + '/search' || (url.pathname === docs && request.method() === 'GET'))
        documents.push(request);
    });
    await use(page);
    expect(await page.pageErrors()).toEqual([]);
    for (const request of documents) checkRequest(request);
  },
});
export { expect };
