import { once } from 'node:events';
import { createServer } from 'node:http';
import type { Page } from '@playwright/test';
import { expect, test as baseTest, type Library } from './fixtures.js';
import { pdf } from './pdf.js';
import { button, dialog, reader, uploadForm } from '../ui.js';

const base = '/api/v1/workflows';

type Receiver = {
  host: string;
  calls: { id: string; route?: string; signed: boolean }[];
  rejectNext: boolean;
};

const test = baseTest.extend<{ receiver: Receiver }>({
  receiver: async ({}, use) => {
    const receiver: Receiver = { host: '', calls: [], rejectNext: false };
    const server = createServer((req, res) => {
      req.resume();
      receiver.calls.push({
        id: String(req.headers['x-loom-delivery'] ?? ''),
        route: req.url,
        signed: !!req.headers['x-loom-signature'],
      });
      res.writeHead(receiver.rejectNext ? 400 : 204).end();
      receiver.rejectNext = false;
    });
    server.listen(0, '127.0.0.1');
    await once(server, 'listening');
    try {
      const address = server.address();
      if (!address || typeof address === 'string') throw new Error('Expected a TCP receiver');
      receiver.host = '127.0.0.1:' + address.port;
      await use(receiver);
    } finally {
      server.close();
    }
  },
});

async function upload(page: Page, library: Library, label: string) {
  const buffer = pdf({ pages: 1, label });
  await library.register(buffer, { pages: 1, markdown: '# ' + label });
  const { picker, title, submit } = await uploadForm(page);
  await picker.setInputFiles({ name: 'report.pdf', mimeType: 'application/pdf', buffer });
  await title.fill(label);
  await submit.click();
  await expect(reader(page)).toBeVisible();
}

test('Configure a private webhook and replace its URL in the browser', async ({ page, library, request, receiver }) => {
  const { host, calls } = receiver;
  let id: number | undefined;
  try {
    const url = 'http://' + host + '/private-route';
    const key = 'synthetic-key';
    await page.goto('/');
    await button(page, 'Workflows').click();
    const list = dialog(page, 'Workflows');
    await button(list, 'New workflow').click();
    const create = dialog(page, 'New workflow');
    await expect(create.getByRole('combobox')).toHaveCount(0);
    await create.getByLabel('Name').fill('Upload alerts');
    await expect(button(create, 'Create')).toBeDisabled();
    await create.getByLabel('Webhook URL').fill(url + '#fragment');
    await create.getByLabel('Signing secret').fill(key);
    await button(create, 'Create').click();
    await expect(create.getByRole('alert')).toBeVisible();
    await expect(create.getByRole('alert')).not.toContainText(/private-route|synthetic-key/);
    await create.getByLabel('Webhook URL').fill(url);
    const [created] = await Promise.all([
      page.waitForResponse(r => new URL(r.url()).pathname === base && r.request().method() === 'POST'),
      button(create, 'Create').click(),
    ]);
    expect(created.status()).toBe(201);
    const result = await created.json();
    id = result.id;
    await expect(list).toContainText(host + ' · Signed');
    await expect(list).not.toContainText(result.action.target);
    await expect(list).not.toContainText(/private-route|synthetic-key/);
    expect(await page.evaluate(() => JSON.stringify([localStorage, sessionStorage]))).not.toMatch(/private-route|synthetic-key/);

    async function deliver(route: string, signed: boolean) {
      await button(list, 'Close').click();
      await upload(page, library, 'Report ' + route + ' ' + signed);
      await button(reader(page), 'Close reader').click();
      await button(page, 'Workflows').click();
      await expect.poll(() => calls).toEqual([{ id: expect.any(String), route, signed }]);
      calls.length = 0;
      await expect(list).toContainText('Last sent');
    }
    await deliver('/private-route', true);
    const edit = dialog(page, 'Edit workflow');
    const open = button(list, 'Edit Upload alerts');
    await open.click();
    await expect(edit).toContainText(host);
    await expect(edit.getByLabel('Signing secret')).toHaveValue('');
    await expect(edit.getByLabel('Webhook URL')).toHaveCount(0);
    await button(edit, 'Replace URL').click();
    await edit.getByLabel('Webhook URL').fill('http://' + host + '/unwanted');
    await edit.getByLabel('Signing secret').fill('temporary');
    await button(edit, 'Keep saved URL').click();
    await expect(edit.getByLabel('Signing secret')).toHaveValue('');
    await expect(edit.getByLabel('Webhook URL')).toHaveCount(0);
    await edit.getByLabel('Signing secret').fill(key + '-rotated');
    const [rotated] = await Promise.all([
      page.waitForResponse(r => new URL(r.url()).pathname === base + '/' + id && r.request().method() === 'PUT'),
      button(edit, 'Save').click(),
    ]);
    expect(rotated.request().postDataJSON().action).toEqual({ ...result.action, secret: key + '-rotated' });
    await open.click();
    await button(edit, 'Remove signing').click();
    await expect(edit.getByRole('status')).toContainText('Signing will be removed');
    await button(edit, 'Save').click();
    await expect(list).not.toContainText('Signed');
    await deliver('/private-route', false);

    // Never carry a secret over to a different receiver.
    await page.setViewportSize({ width: 360, height: 600 });
    await open.click();
    await edit.getByLabel('Signing secret').fill(key);
    await button(edit, 'Replace URL').click();
    await expect(edit.getByLabel('Signing secret')).toHaveValue('');
    await expect(edit.getByRole('status')).toContainText('discards pending and failed deliveries');
    await expect(button(edit, 'Save')).toBeDisabled();
    expect(await edit.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
    await edit.getByLabel('Webhook URL').fill('http://' + host + '/replacement');
    await button(edit, 'Save').click();
    await expect(list).not.toContainText('Last sent');
    await page.setViewportSize({ width: 1280, height: 900 });
    await deliver('/replacement', false);
    await open.click();
    await button(edit, 'Delete workflow').click();
    await button(dialog(page, 'Delete workflow?'), 'Delete').click();
    await expect(list.getByRole('switch')).toHaveCount(0);
    await expect(button(list, 'New workflow')).toBeVisible();
    id = undefined;
  } finally {
    if (id) expect([204, 404]).toContain((await request.delete(base + '/' + id)).status());
  }
});

test('Retry a failed upload webhook, reconnect an old rule and confirm removal', async ({ page, library, request, receiver }) => {
  const { host, calls } = receiver;
  await page.goto('/');
  await button(page, 'Workflows').click();
  const list = dialog(page, 'Workflows');
  await button(list, 'New workflow').click();
  const create = dialog(page, 'New workflow');
  await expect(button(create, 'Create')).toBeDisabled();
  await create.getByLabel('Name').fill('  Alerts  ');
  await create.getByLabel('Webhook URL').fill('http://' + host + '/archive');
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

    // Delivery must begin before OCR finishes and retry with the original ID.
    receiver.rejectNext = true;
    const release = library.hold('ocr');
    try {
      await upload(page, library, 'Archive report');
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
    expect(calls).toHaveLength(2);
    expect(calls[0].id).toBeTruthy();
    expect(calls[0].route).toEqual('/archive');
    expect(calls[1]).toEqual(calls[0]);

    // Only the pre-upgrade and missing-key states need a simulated read.
    // Reconnecting and all deliveries still go through the real backend.
    const edit = dialog(page, 'Edit workflow');
    async function openUnavailable(legacy: boolean) {
      await page.route('**' + base, async route => {
        const data = await (await route.fetch()).json();
        data.workflows[0].available = false;
        if (legacy) delete data.workflows[0].webhook;
        await route.fulfill({ json: data });
      }, { times: 1 });
      const refresh = button(list, 'Refresh workflows');
      await refresh.click();
      await expect(refresh).toBeEnabled();
      await expect(enabled).toBeDisabled();
      await expect(list).toContainText('Destination unavailable');
      await button(list, 'Edit Alerts').click();
    }
    await openUnavailable(false);
    await expect(edit.getByRole('status')).toContainText('webhook.key');
    await expect(button(edit, 'Save')).toBeDisabled();
    await button(edit, 'Cancel').click();

    await page.setViewportSize({ width: 360, height: 600 });
    await openUnavailable(true);
    await expect(edit.getByRole('status')).toContainText('Re-enter the original URL');
    await expect(button(edit, 'Save')).toBeDisabled();
    await edit.getByLabel('Name').fill('Reports');
    await edit.getByLabel('Webhook URL').fill('http://' + host + '/inbox');
    await button(edit, 'Save').click();
    await expect(list).toContainText(host);
    await expect(list).not.toContainText('/inbox');
    await expect(list).not.toContainText('Last sent');
    await button(list, 'Close').click();

    // The inbox receiver accepts the first delivery at the new destination.
    await upload(page, library, 'Inbox report');
    await button(reader(page), 'Close reader').click();
    await button(page, 'Open navigation').click();
    await button(page, 'Workflows').click();
    await expect(list).toContainText('Last sent');
    expect(calls).toHaveLength(3);
    expect(calls[2].route).toEqual('/inbox');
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
