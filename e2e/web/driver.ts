import type { Page } from '@playwright/test';
import { expect, test } from './test.js';
import { checkedIds, drive, uploadPath, type Input } from './harness.js';
import {
  button, card, dialog, expectImage, expectProcessed, expectReading,
  reader, readerId, requestReprocess, uploadForm,
} from './ui.js';

async function count(page: Page, label = 'All documents') {
  const heading = page.locator('.result-title h1');
  await expect(heading).toContainText(label);
  await expect(heading.locator('span')).toHaveText(/^\d+$/);
  return Number(await heading.locator('span').innerText());
}

async function listing(page: Page, label: string) {
  const total = await count(page, label);
  const cards = page.locator('.item[data-id]');
  // The small shared corpus fits in the initial virtual window.
  await expect(cards).toHaveCount(total);
  const documents = await cards.evaluateAll(items => items.map(item => Number(item.getAttribute('data-id'))));
  return { documents, count: total };
}

async function collect(page: Page, name: string) {
  await button(reader(page), 'Manage collections').click();
  const choices = dialog(page, 'Collections');
  await button(choices, 'New collection').click();
  const editor = dialog(page, 'New collection');
  await editor.getByLabel('Name', { exact: true }).fill(name);
  await button(editor, 'Create and add').click();
  const choice = choices.getByRole('checkbox', { name, exact: true });
  await expect(choice).toBeChecked();
  const collection = (await choice.innerText()).trim();
  await button(choices, 'Done').click();
  await expect(choices).toBeHidden();
  return { collection };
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
  await expectReading(page, id);
  const remove = button(reader(page), 'Delete document');
  const confirm = dialog(page, 'Delete document?');
  await remove.click();
  await button(confirm, 'Delete').click();
  await expect(reader(page)).toBeHidden();
  await page.locator('aside nav').getByRole('button', { name: /^All documents/ }).click();
  await expect(card(page, id)).toHaveCount(0);
}

async function current(page: Page) {
  return {
    document: await readerId(page),
    title: await reader(page).locator('.title h2').innerText(),
  };
}

async function read(page: Page) {
  const viewer = reader(page);
  const toggle = button(viewer, 'OCR text');
  if (await toggle.isVisible()) await toggle.click();
  const active = viewer.locator('.pdf-thumb-row:has([aria-current="page"])');
  const selected = await active.count() ? await active.getAttribute('data-page') : null;
  const content = selected
    ? viewer.locator(`article.ocr-page[data-page="${selected}"] .ocr-markdown`)
    : viewer.locator('article.ocr-page .ocr-markdown');
  await expect(content.first()).toBeVisible();
  const images: string[] = [];
  for (const image of await content.locator('img').all()) {
    await expectImage(image);
    images.push(await image.getAttribute('alt') ?? '');
  }
  return { text: (await content.allInnerTexts()).join('\n'), images };
}

async function inspectScan(page: Page) {
  const viewer = reader(page);
  await button(viewer, 'Original').click();
  const preview = viewer.locator('.paper img');
  const toggle = button(viewer, 'Original orientation');
  async function observe(original: boolean) {
    await expect(toggle).toHaveAttribute('aria-pressed', String(original));
    await expectImage(preview);
    return preview.evaluate(node => {
      const { naturalWidth: w, naturalHeight: h } = node as HTMLImageElement;
      if (w === h) return 'square';
      return w < h ? 'portrait' : 'landscape';
    });
  }
  const orientation = await observe(false);
  await toggle.click();
  const originalOrientation = await observe(true);
  await toggle.click();
  expect(await observe(false)).toBe(orientation);
  return { orientation, originalOrientation };
}

// The Go runner supplies one action at a time and evaluates the observations.
// Only the current library's protected IDs and any newly created copy persist.
function createWebDriver(page: Page) {
  const viewer = reader(page);
  const sidebar = page.locator('aside nav');
  let ids: Record<string, number> | undefined;
  let created: number | undefined;

  function documentId(alias: string) {
    if (alias === '$created') return copyId();
    const id = ids?.[alias];
    if (!id || !Number.isSafeInteger(id)) throw new Error(`Unknown document: ${alias}`);
    return id;
  }

  async function closeReader() {
    if (await viewer.isVisible()) {
      await button(viewer, 'Close reader').click();
      await expect(viewer).toBeHidden();
    }
  }

  function copyId() {
    if (!ids || !created || Object.values(ids).includes(created)) {
      throw new Error('This step needs a new document copy');
    }
    return created;
  }

  return async (input: Input) => {
    switch (input.action) {
      case 'start':
        ids = Object.keys(input.ids).length ? checkedIds(input.ids) : undefined;
        created = undefined;
        await page.goto('/');
        return { count: await count(page) };
      case 'search': {
        await closeReader();
        const search = page.getByLabel('Search documents');
        const heading = page.locator('.result-title h1');
        if (await search.inputValue()) {
          await button(page, 'Clear search').click();
          await expect(heading).not.toContainText('Search results');
        }
        await search.fill(input.query);
        await expect(heading).toContainText('Search results');
        const items = page.locator('.item');
        const text = await items.first().locator('.document p').innerText();
        const hits = await items.evaluateAll(rows => rows.slice(0, 2).map(row => Number(row.getAttribute('data-id'))));
        return { document: hits[0], text, hits };
      }
      case 'open':
        await closeReader();
        await card(page, documentId(input.document)).click();
        return current(page);
      case 'page': {
        const target = button(viewer, `Go to page ${input.number}`);
        await target.click();
        await expect(target).toHaveAttribute('aria-current', 'page');
        await expect(viewer.locator(`.pdf-page[data-page="${input.number}"] canvas`)).toBeInViewport();
        const position = await viewer.locator('.pdf-location span').innerText();
        return { page: Number.parseInt(position, 10) };
      }
      case 'read':
        return read(page);
      case 'collect':
        return collect(page, input.name);
      case 'createCollection': {
        await button(sidebar, 'New collection').click();
        const editor = dialog(page, 'New collection');
        await editor.getByLabel('Name', { exact: true }).fill(input.name);
        await editor.getByLabel('Description').fill(input.description);
        await button(editor, 'Create').click();
        await expect(editor).toBeHidden();
        const selected = sidebar.locator('button[aria-current="page"]');
        const collection = await selected.locator('b').innerText();
        await expect(selected).not.toHaveAttribute('aria-description', 'Matching documents');
        return { collection };
      }
      case 'relaunch':
        await page.reload();
        return { count: await count(page) };
      case 'checkCollection':
        await sidebar.getByText(input.name, { exact: true }).click();
        await expect(page.locator('.result-title .matching')).toHaveCount(0);
        return listing(page, input.name);
      case 'deleteCollection': {
        await expect(page.locator('.result-title h1')).toContainText(input.name);
        await button(page, 'Edit collection').click();
        await button(dialog(page, 'Edit collection'), 'Delete collection').click();
        const prompt = dialog(page, 'Delete collection?');
        await expect(prompt).toContainText(input.name);
        await button(prompt, 'Delete').click();
        await expect(sidebar.getByText(input.name, { exact: true })).toHaveCount(0);
        return { count: await count(page) };
      }
      case 'reprocess':
        await requestReprocess(page);
        await expectProcessed(page);
        return current(page);
      case 'upload': {
        await closeReader();
        const form = await uploadForm(page);
        await form.picker.setInputFiles(uploadPath(input.file));
        await form.title.fill(input.title);
        await form.submit.click();
        const notice = page.locator('.transfer-open').filter({ hasText: 'Already in Loom' });
        await expect(viewer.or(notice)).toBeVisible();
        const duplicate = await notice.isVisible();
        if (duplicate) await notice.click();
        await expectProcessed(page);
        const selected = await current(page);
        if (ids && !duplicate) created = selected.document;
        return { ...selected, duplicate };
      }
      case 'inspectScan':
        return inspectScan(page);
      case 'checkDuplicate': {
        const previous = await readerId(page);
        await button(viewer, 'View duplicates').click();
        await dialog(page, 'Duplicates').locator('.duplicate-options button').first().click();
        await expect.poll(() => readerId(page)).not.toBe(previous);
        const document = await readerId(page);
        await button(viewer, 'Close reader').click();
        await expect(viewer).toBeHidden();
        return { document };
      }
      case 'duplicates':
        await sidebar.getByRole('button', { name: /^Duplicates/ }).click();
        return listing(page, 'Duplicates');
      case 'merge': {
        await merge(page, input.documents.map(documentId));
        await expectProcessed(page);
        const selected = await current(page);
        created = selected.document;
        return selected;
      }
      case 'editPages':
        await expectReading(page, copyId());
        await editPages(page, input.order);
        return current(page);
      case 'deleteCreated':
        await deleteCopy(page, copyId());
        created = undefined;
        return { count: await count(page) };
      default:
        throw new Error(`Unsupported web action: ${(input as Input).action}`);
    }
  };
}

test('Loom scenario driver', async ({ page }) => {
  test.setTimeout(10 * 60_000);
  const perform = createWebDriver(page);
  await drive((scenario, input) =>
    test.step(`${scenario} / ${input.action}`, () => perform(input), { timeout: 45_000 }));
});
