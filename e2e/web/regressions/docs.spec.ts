import { readdirSync, readFileSync } from 'node:fs';
import { join, relative } from 'node:path';
import { build } from '../harness.js';
import { expect, test } from './fixtures.js';

test('The server bundles every public asset, including lazy PDF resources', async ({ request }) => {
  for (const [dir, prefix] of [['frontend/dist', '/'], ['api/dist', '/docs/']] as const) {
    const source = join(build, dir);
    for (const file of readdirSync(source, { recursive: true, withFileTypes: true })) {
      if (!file.isFile()) continue;
      const path = join(file.parentPath, file.name);
      const url = prefix + relative(source, path);
      const response = await request.get(url);
      expect(response.status(), url).toBe(200);
      expect((await response.body()).equals(readFileSync(path)), url).toBe(true);
      await response.dispose();
    }
  }
});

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
