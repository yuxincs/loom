// Additional synthetic scans for browser-only stress and failure cases.
// The harness runs one spec at a time against this worker's library.
import { test as base, expect, type APIRequestContext, type Request } from '@playwright/test';
import { createHash } from 'node:crypto';
import { readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { plan, root } from './harness.js';

type RecordData = { pages: number; markdown: string; [field: string]: unknown };
type DocumentDetail = { id: number; revision: string; title: string; status: string; processing_stage?: string };
const fixtures = join(root, 'fixtures.json');
const docs = '/api/v1/documents';
const originals = new Set(Object.values(plan.documents));

function publish(data: string) {
  const pending = fixtures + '.new';
  writeFileSync(pending, data);
  renameSync(pending, fixtures);
}

export class Library {
  private readonly initial = readFileSync(fixtures, 'utf8');
  private readonly seeds = JSON.parse(this.initial);
  private readonly records: Record<string, RecordData> = { ...this.seeds };
  private readonly holds = new Set<string>();

  constructor(private readonly request: APIRequestContext) {}

  async register(bytes: Buffer, record: RecordData) {
    const key = createHash('sha256').update(bytes).digest('hex');
    if (key in this.seeds) throw new Error('Cannot replace a shared OCR fixture');
    this.records[key] = { ...record, block: true };
    publish(JSON.stringify(this.records));
  }

  // Hold the real job until the test has observed the state in the browser.
  hold(stage: 'ocr' | 'embedding' | 'matching'): () => void {
    const path = join(root, 'hold-' + stage);
    writeFileSync(path, '', { flag: 'wx' });
    this.holds.add(path);
    return () => {
      rmSync(path, { force: true });
      this.holds.delete(path);
    };
  }

  async upload(bytes: Buffer, title: string, filename = 'file.pdf'): Promise<number> {
    const mimeType = filename.endsWith('.pdf') ? 'application/pdf' :
      filename.endsWith('.png') ? 'image/png' : 'image/jpeg';
    const response = await this.request.post(docs, {
      multipart: { title, file: { name: filename, mimeType, buffer: bytes } },
    });
    expect(response.status()).toBe(201);
    return (await response.json()).id;
  }

  async waitReady(id: number): Promise<DocumentDetail> {
    let doc: DocumentDetail;
    await expect.poll(async () => {
      const response = await this.request.get(docs + '/' + id, { failOnStatusCode: true });
      doc = await response.json();
      return doc.processing_stage ?? doc.status;
    }, { message: 'Wait for document ' + id + ' to finish processing', timeout: 30_000 }).toBe('ready');
    return doc!;
  }

  async remove(id: number) {
    if (!Number.isSafeInteger(id) || id < 1 || originals.has(id))
      throw new Error('Refusing to delete a shared fixture or unknown document');
    const response = await this.request.delete(docs + '/' + id);
    expect([204, 404]).toContain(response.status());
  }

  async cleanup() {
    for (const path of this.holds) rmSync(path, { force: true });
    try {
      // Pick up uploads made through the browser even if a UI assertion failed.
      const found = new Set<number>();
      for (;;) {
        const response = await this.request.get(docs + '?limit=100', { failOnStatusCode: true });
        const { documents, total } = await response.json();
        for (const { id } of documents) {
          if (originals.has(id)) found.add(id);
          else await this.remove(id);
        }
        if (total <= documents.length) break;
      }
      expect(found).toEqual(originals);
    } finally {
      publish(this.initial);
    }
  }
}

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

export const test = base.extend<{ library: Library }>({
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
  library: async ({ request }, use) => {
    const library = new Library(request);
    try {
      await use(library);
    } finally {
      await library.cleanup();
    }
  },
});
export { expect };
