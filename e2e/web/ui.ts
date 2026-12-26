import { expect, type Locator, type Page } from '@playwright/test';

export function button(scope: Page | Locator, name: string) {
  return scope.getByRole('button', { name, exact: true });
}

export function dialog(page: Page, name: string) {
  return page.getByRole('dialog', { name, exact: true });
}

export function card(page: Page, id: number) {
  return page.locator(`.item[data-id="${id}"] .document`);
}

export function reader(page: Page) {
  return dialog(page, 'Document reader');
}

export async function expectReading(page: Page, id: number) {
  await expect(reader(page).getByLabel('Download original')).toHaveAttribute(
    'href', new RegExp(`/api/v1/documents/${id}/file(?:[?]|$)`),
  );
}

export async function readerId(page: Page) {
  const link = reader(page).getByLabel('Download original');
  const href = await link.getAttribute('href');
  const id = Number(href?.match(/\/api\/v1\/documents\/(\d+)\/file/)?.[1]);
  expect(id, 'Expected a document download link in the reader').toBeGreaterThan(0);
  return id;
}

export async function expectProcessed(page: Page) {
  await expect(button(reader(page), 'Reprocess')).toBeEnabled();
  await expect(reader(page).locator('header .status')).toHaveCount(0);
}

export async function expectImage(image: Locator) {
  await image.scrollIntoViewIfNeeded();
  await expect(image).toBeVisible();
  await expect.poll(() => image.evaluate(img => (img as HTMLImageElement).naturalWidth)).toBeGreaterThan(0);
}

export async function requestReprocess(page: Page) {
  const id = await readerId(page);
  const [response] = await Promise.all([
    page.waitForResponse(r => r.request().method() === 'POST' &&
      new URL(r.url()).pathname === `/api/v1/documents/${id}/reprocess`),
    button(reader(page), 'Reprocess').click(),
  ]);
  expect(response.status()).toBe(202);
  expect(new URL(response.url()).searchParams.get('revision')).toBeTruthy();
}

export async function uploadForm(page: Page) {
  await button(page, 'Upload document').click();
  const form = dialog(page, 'Upload document');
  return {
    form,
    picker: form.getByLabel('Document file'),
    title: form.getByPlaceholder('Suggest a title automatically'),
    submit: button(form, 'Upload'),
  };
}
