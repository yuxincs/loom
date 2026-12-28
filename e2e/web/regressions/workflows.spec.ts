import { expect, test } from './fixtures.js';
import { pdf } from './pdf.js';
import { button, dialog, reader, uploadForm } from '../ui.js';

const base = '/api/v1/workflows';

test('Manage upload webhooks, retry failures and confirm removal without exposing an endpoint', async ({ page, library, request }) => {
  async function upload(label: string) {
    const buffer = pdf({ pages: 1, label });
    await library.register(buffer, { pages: 1, markdown: '# ' + label });
    const { picker, title, submit } = await uploadForm(page);
    await picker.setInputFiles({ name: 'report.pdf', mimeType: 'application/pdf', buffer });
    await title.fill(label);
    await submit.click();
    await expect(reader(page)).toBeVisible();
  }

  await page.goto('/');
  // Only the server's configuration changes are simulated. All writes and
  // webhook deliveries use the real library and the harness's local receivers.
  await page.route('**' + base, route => route.fulfill({
    json: { webhook_targets: [], workflows: [] },
  }), { times: 1 });
  await button(page, 'Workflows').click();
  const list = dialog(page, 'Workflows');
  await expect(list.getByRole('status')).toContainText('LOOM_WEBHOOKS');
  await expect(button(list, 'New workflow')).toHaveCount(0);
  await button(list, 'Refresh workflows').click();
  await button(list, 'New workflow').click();
  const create = dialog(page, 'New workflow');
  await expect(button(create, 'Create')).toBeDisabled();
  await create.getByLabel('Name').fill('  Alerts  ');
  await create.getByLabel('Destination').selectOption('archive');
  const [created] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname === base && r.request().method() === 'POST'),
    button(create, 'Create').click(),
  ]);
  expect(created.status()).toBe(201);
  const { id } = await created.json();
  let deleted = false;
  try {
    const enabled = list.getByRole('switch', { name: 'Enable Alerts' });
    await expect(enabled).toBeChecked();
    await button(list, 'Close').click();

    // The archive rejects each event once. Delivery must begin before OCR
    // finishes and retry with the original event ID.
    const release = library.hold('ocr');
    try {
      await upload('Archive report');
      await expect(reader(page).locator('header .status')).toHaveText('Running OCR');
      await button(reader(page), 'Close reader').click();
      await button(page, 'Workflows').click();
      await expect(list).toContainText('1 failed');
    } finally {
      release();
    }
    const retry = button(list, 'Retry failed deliveries for Alerts');
    await enabled.click();
    await expect(enabled).not.toBeChecked();
    await expect(retry).toHaveCount(0);
    await enabled.click();
    await retry.click();
    await expect(list).toContainText('Last sent');
    await expect(list).not.toContainText('1 failed');

    await page.route('**' + base, async route => {
      const response = await route.fetch();
      const data = await response.json();
      data.workflows[0].available = false;
      await route.fulfill({ json: data });
    }, { times: 1 });
    await button(list, 'Refresh workflows').click();
    await expect(enabled).toBeDisabled();
    await expect(list).toContainText('Destination unavailable');
    await page.setViewportSize({ width: 360, height: 600 });
    await button(list, 'Edit Alerts').click();
    const edit = dialog(page, 'Edit workflow');
    await expect(edit.getByRole('status')).toContainText('discards pending and failed deliveries');
    await edit.getByLabel('Name').fill('Reports');
    await edit.getByLabel('Destination').selectOption('inbox');
    await button(edit, 'Save').click();
    await expect(list).toContainText('inbox');
    await expect(list).not.toContainText('Last sent');
    await button(list, 'Close').click();

    // The inbox receiver accepts the first delivery at the new destination.
    await upload('Inbox report');
    await button(reader(page), 'Close reader').click();
    await button(page, 'Open navigation').click();
    await button(page, 'Workflows').click();
    await expect(list).toContainText('Last sent');
    await button(list, 'Edit Reports').click();
    await button(edit, 'Delete workflow').click();
    const confirm = dialog(page, 'Delete workflow?');
    await expect(confirm).toContainText('discard its pending and failed deliveries');
    await button(confirm, 'Delete').click();
    await expect(list).toContainText('Send a webhook when a document is uploaded.');
    await expect(list.getByRole('switch')).toHaveCount(0);
    deleted = true;
  } finally {
    // The library fixture separately removes both uploaded PDFs.
    if (!deleted) expect([204, 404]).toContain((await request.delete(base + '/' + id)).status());
  }
});
