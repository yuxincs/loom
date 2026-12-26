import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import type { Page } from '@playwright/test';
import { expect, test } from './fixtures.js';
import { plan, root } from './harness.js';
import {
  button, card, dialog, expectImage, expectProcessed, expectReading,
  reader, readerId, requestReprocess, uploadForm,
} from './ui.js';

const scan = join(root, 'scan.png');
const seedIds = Object.values(plan.documents);

function documentId(alias: string) {
  const id = plan.documents[alias];
  if (!Number.isSafeInteger(id) || id < 1) throw new Error(`Unknown document: ${alias}`);
  return id;
}

async function expectLibrary(page: Page) {
  await expect(page.locator('.result-title h1')).toHaveText(`All documents ${seedIds.length}`);
  for (const id of seedIds) await expect(card(page, id)).toBeVisible();
}

async function collect(page: Page, name: string) {
  await button(reader(page), 'Manage collections').click();
  const choices = dialog(page, 'Collections');
  await button(choices, 'New collection').click();
  const editor = dialog(page, 'New collection');
  await editor.getByLabel('Name', { exact: true }).fill(name);
  await button(editor, 'Create and add').click();
  await expect(choices.getByRole('checkbox', { name, exact: true })).toBeChecked();
  await button(choices, 'Done').click();
  await expect(choices).toBeHidden();
}

async function merge(page: Page, ids: number[]) {
  await button(page, 'Merge documents').click();
  const picker = dialog(page, 'Merge documents');
  for (const id of ids) await picker.locator(`.merge-picker [data-id="${id}"]`).click();
  const selected = picker.getByRole('list', { name: 'Merge order' }).getByRole('listitem');
  await expect(selected).toHaveCount(ids.length);
  for (const [index, id] of ids.entries()) {
    await expect(selected.nth(index)).toHaveAttribute('data-id', String(id));
  }
  const removeSources = picker.getByRole('checkbox', { name: 'Delete source documents' });
  await expect(removeSources).toBeChecked();
  await removeSources.uncheck();
  await expect(removeSources).not.toBeChecked();
  await button(picker, 'Merge into PDF').click();
}

async function editPages(page: Page, order: number[]) {
  const viewer = reader(page);
  await button(viewer, 'Edit pages').click();
  const rows = viewer.locator('.pdf-thumb-row');
  const draft = Array.from({ length: await rows.count() }, (_, index) => index + 1);
  expect(order.length).toBeGreaterThan(0);
  expect(new Set(order).size).toEqual(order.length);
  for (const [target, source] of order.entries()) {
    const from = draft.indexOf(source);
    expect(from, `No page ${source} in draft`).toBeGreaterThanOrEqual(target);
    for (let position = from; position > target; position--) {
      await button(viewer, `Move page ${position + 1} up`).click();
    }
    draft.splice(from, 1);
    draft.splice(target, 0, source);
  }
  for (let count = draft.length; count > order.length; count--) {
    await button(viewer, `Remove page ${count}`).click();
  }
  await expect(rows).toHaveCount(order.length);
  for (const [index, source] of order.entries()) {
    await expect(rows.nth(index)).toHaveAttribute('data-source-page', String(source));
  }
  await button(viewer, 'Save').click();
  await expect(viewer.locator('.pdf-edit-bar')).toBeHidden();
  await expect(viewer.locator('.pdf-page')).toHaveCount(order.length);
  await expect(viewer.getByLabel('Download modified')).toBeVisible();
  await expectProcessed(page);
}

async function deleteCopy(page: Page, id: number) {
  expect(seedIds).not.toContain(id);
  await expectReading(page, id);
  const remove = button(reader(page), 'Delete document');
  const confirm = dialog(page, 'Delete document?');
  await remove.click();
  await button(confirm, 'Cancel').click();
  await expect(confirm).toBeHidden();
  await expectReading(page, id);
  await remove.click();
  const [response] = await Promise.all([
    page.waitForResponse(r => r.request().method() === 'DELETE' &&
      new URL(r.url()).pathname === `/api/v1/documents/${id}`),
    button(confirm, 'Delete').click(),
  ]);
  expect(response.status()).toBe(204);
  await expect(reader(page)).toBeHidden();
  await expectLibrary(page);
  await expect(card(page, id)).toHaveCount(0);
}

for (const { name, steps } of plan.scenarios) {
  test(name, async ({ page }) => {
    await page.goto('/');
    await expectLibrary(page);
    const viewer = reader(page);
    const title = viewer.locator('.title h2');
    let selectedPage: number | undefined;
    let copy: { id: number; title: string } | undefined;

    function created() {
      if (!copy) throw new Error('This step needs a copy created in the current scenario');
      return copy;
    }

    for (const step of steps) {
      await test.step(step.action, async () => {
        switch (step.action) {
          case 'search': {
            await page.getByLabel('Search documents').fill(step.query);
            const result = card(page, documentId(step.document));
            await expect(result.locator('p')).toContainText(step.snippet);
            await expect(result.locator('mark').first()).toHaveText(step.query, { ignoreCase: true });
            await expect(page.getByLabel('Semantic search')).toHaveCount(0);
            break;
          }
          case 'open': {
            const id = documentId(step.document);
            await card(page, id).click();
            await expectReading(page, id);
            selectedPage = undefined;
            break;
          }
          case 'page': {
            const target = button(viewer, `Go to page ${step.number}`);
            await target.click();
            await expect(target).toHaveAttribute('aria-current', 'page');
            await expect(viewer.locator(`.pdf-page[data-page="${step.number}"] canvas`)).toBeInViewport();
            selectedPage = step.number;
            break;
          }
          case 'read': {
            const toggle = button(viewer, 'OCR text');
            if (await toggle.isVisible()) await toggle.click();
            const text = selectedPage
              ? viewer.locator(`article.ocr-page[data-page="${selectedPage}"]`)
              : viewer.locator('article.ocr-page').filter({ hasText: step.text }).first();
            await expect(text).toContainText(step.text);
            if (step.image) await expectImage(text.getByAltText(step.image, { exact: true }));
            break;
          }
          case 'collect':
            await collect(page, step.name);
            break;
          case 'relaunch':
            await page.reload();
            await expectLibrary(page);
            break;
          case 'checkCollection':
            await page.locator('aside nav').getByText(step.name, { exact: true }).click();
            await expect(page.locator('.result-title h1')).toHaveText(`${step.name} 1`);
            await expect(card(page, documentId(step.document))).toBeVisible();
            break;
          case 'deleteCollection': {
            await expect(page.locator('.result-title h1')).toContainText(step.name);
            await button(page, 'Edit collection').click();
            await button(dialog(page, 'Edit collection'), 'Delete collection').click();
            const prompt = dialog(page, 'Delete collection?');
            await expect(prompt).toContainText(step.name);
            await button(prompt, 'Delete').click();
            await expectLibrary(page);
            await expect(page.locator('aside nav').getByText(step.name, { exact: true })).toHaveCount(0);
            break;
          }
          case 'reprocess':
            await requestReprocess(page);
            await expectProcessed(page);
            break;
          case 'upload':
          case 'repeatUpload': {
            const form = await uploadForm(page);
            await form.picker.setInputFiles(scan);
            await form.title.fill(step.title);
            await form.submit.click();
            if (step.action === 'repeatUpload') {
              await page.locator('.transfer-open').filter({ hasText: 'Already in Loom' }).click();
              await expectReading(page, created().id);
              await expect(title).toHaveText(created().title);
              break;
            }
            await expectImage(viewer.locator('.paper img'));
            await expectProcessed(page);
            await expect(title).toHaveText(step.title);
            copy = { id: await readerId(page), title: step.title };
            expect(seedIds).not.toContain(copy.id);
            // The uploaded scan is sideways. Verify that the preview uses
            // its correction, while the original can still be inspected.
            const orientation = button(viewer, 'Original orientation');
            const portrait = () => viewer.locator('.paper img').evaluate(node => {
              const img = node as HTMLImageElement;
              return img.naturalWidth ? img.naturalWidth < img.naturalHeight : null;
            });
            await expect.poll(portrait).toBe(true);
            await orientation.click();
            await expect.poll(portrait).toBe(false);
            await orientation.click();
            await expect.poll(portrait).toBe(true);
            const [download] = await Promise.all([
              page.waitForEvent('download'),
              viewer.getByLabel('Download original').click(),
            ]);
            expect(readFileSync(await download.path()).equals(readFileSync(scan))).toBe(true);
            break;
          }
          case 'checkDuplicate': {
            await button(viewer, 'View duplicates').click();
            await dialog(page, 'Duplicates').getByRole('button', { name: /Matching OCR text/ }).click();
            await expectReading(page, documentId(step.document));
            await button(viewer, 'Close reader').click();
            await expect(viewer).toBeHidden();
            break;
          }
          case 'merge':
            await merge(page, step.documents.map(documentId));
            await expectProcessed(page);
            await expect(title).toHaveText(step.title);
            copy = { id: await readerId(page), title: step.title };
            expect(seedIds).not.toContain(copy.id);
            break;
          case 'editPages':
            await expectReading(page, created().id);
            await editPages(page, step.order);
            await expectReading(page, created().id);
            await expect(title).toHaveText(step.title);
            selectedPage = undefined;
            break;
          case 'deleteCreated':
            await deleteCopy(page, created().id);
            copy = undefined;
            break;
          default:
            throw new Error(`Unsupported web step: ${JSON.stringify(step)}`);
        }
      });
    }
    expect(copy, 'Unremoved document copy').toBeUndefined();
  });
}

test('Public docs only expose the versioned client API', async ({ page }) => {
  for (const url of ['/docs/', '/docs/?service=ai']) {
    await page.goto(url);
    const operations = page.locator('.opblock');
    await expect(operations.first()).toBeVisible();
    await expect(operations.locator('[data-path^="/api/v1/"]')).toHaveCount(await operations.count());
  }
  // Chrome refuses to navigate to an empty 404. Inspect its status from
  // the public documentation page using the same browser origin.
  expect(await page.evaluate(async () => (await fetch('/docs/ai.json')).status)).toBe(404);
});
