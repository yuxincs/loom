import { expect, test } from './fixtures.js';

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
