import { randomUUID } from 'node:crypto';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import type * as Core from '../../../api/generated/core.js';
import { origin, root } from '../harness.js';
import { expect, plan, test } from './fixtures.js';
import { pdf } from './pdf.js';

// Check invalid inputs at compile time without making any requests.
type Reject<T extends false> = T;
type InvalidInputs = [
  Reject<{ id: string } extends Parameters<typeof Core.getDocument>[0] ? true : false>,
  Reject<{ sources: Core.MergeSource[] } extends Core.MergeDocumentsParams ? true : false>,
  Reject<{ type: 'webhook' } extends Core.WebhookActionInput ? true : false>,
  Reject<{ type: 'webhook'; url: string; target: string } extends Core.WebhookActionInput ? true : false>,
];

test('The generated TypeScript client uploads, reads and deletes a document', async ({ library }) => {
  const module = pathToFileURL(join(root, 'library', 'api', 'generated', 'core.js'));
  const client: typeof Core = await import(module.href);
  const options = { baseUrl: new URL(origin) };
  const title = 'Juniper Observatory receipt';
  const bytes = pdf({ pages: 1, label: title });
  await library.register(bytes, { pages: 1, markdown: '# Juniper Observatory\n\nTicket 5937' });
  const file = new File([new Uint8Array(bytes)], 'receipt.pdf', { type: 'application/pdf' });
  const upload = { file, title, 'Idempotency-Key': randomUUID() };
  const { id }: Core.DocumentDetail = await client.addDocument(upload, options);
  expect(Object.values(plan.documents)).not.toContain(id);
  const replay = await client.addDocument(upload, options);
  expect(replay.id).toBe(id);
  expect(replay.upload_duplicate).not.toBe(true);

  await library.waitReady(id);
  const doc = await client.getDocument({ id }, options);
  expect(doc.title).toBe(title);
  expect(doc.content).toContain('Ticket 5937');
  const page: Core.DocumentPage = await client.listDocuments({ ids: String(id) }, options);
  expect(page.documents.map(item => item.id)).toEqual([id]);
  const results = await client.searchDocuments({ q: 'Juniper Observatory', limit: 1 }, options);
  expect(results.documents.map(item => item.id)).toEqual([id]);
  const header: Blob = await client.downloadDocument({ id, variant: 'original', Range: 'bytes=0-7' }, options);
  expect(await header.text()).toBe('%PDF-1.4');
  await expect(client.deleteDocument({ id }, options)).resolves.toBeUndefined();
  await expect(client.getDocument({ id }, options)).rejects.toThrow('Document not found');
});
