import { expect, plan, test } from './fixtures.js';
import { origin } from '../harness.js';
import { crop, png, uploadPdf } from './reader.js';
import { button, card, expectImage } from '../ui.js';

test.use({ viewport: { width: 390, height: 844 } });

const beacon = (url: URL) => url.origin !== origin || url.pathname === '/beacon';

test.beforeEach(async ({ page }) => {
  await page.route(beacon, route => route.abort());
});

test.afterEach(async ({ page }) => {
  expect((await page.requests()).map(req => new URL(req.url())).filter(beacon)).toEqual([]);
  expect(await page.evaluate(() => Reflect.has(window, 'untrusted'))).toBe(false);
});

test('mobile search highlights literal punctuation and renders only safe OCR markup', async ({ page, library }) => {
  const unexpected: string[] = [];
  await page.route('**/api/v1/documents/*/images/*', route => {
    unexpected.push(route.request().url());
    return route.abort();
  });
  const id = await uploadPdf(library, {
    pages: 1, label: 'C++ report',
    text: () => `# Project report

**C++** project notes. This long paragraph must remain readable on narrow
screens, even if library cards only show two lines of their own text.
The remainder should wrap and never disappear below an ellipsis.

- [x] Completed
- [ ] Still open

| Project | Amount |
| --- | ---: |
| C++ | 12 |

<table style="position:fixed;inset:0" class="reader">
<tr><th colspan="6">Annual costs</th></tr>
<tr><td>Q1</td><td>Q2</td><td>Q3</td><td>Q4</td><td>Year</td><td>C++</td></tr>
</table>

~~~html
<script>literal code</script>
~~~

[Readable label](javascript:alert%281%29)

![Image description](https://example.invalid/beacon)
![Other document](/api/v1/documents/${plan.documents.january}/images/1)
![Dangerous image](data:image/svg+xml;base64,PHN2Zz4=)
![Local file](file:///blocked.png)
![No protocol](//example.invalid/beacon)
<img src="javascript:alert(1)" srcset="/beacon 1x" onload="window.untrusted = true">

<style>body{display:none}</style>
<script>window.untrusted = true</script>
<iframe src="https://example.invalid/beacon"></iframe>
<img src="/beacon" onerror="window.untrusted = true">
<form><input type="text"><button>Submit</button></form>`,
  });
  await page.goto('/');
  await page.getByLabel('Search documents').fill('C++');
  await expect(card(page, id).locator('strong mark')).toHaveText('C++');
  await card(page, id).click();
  await button(page, 'OCR text').click();
  const ocr = page.locator('article .ocr-markdown');
  await expect(ocr.locator('h1')).toHaveText('Project report');
  await expect(ocr.locator('strong')).toHaveCSS('display', 'inline');
  await expect(ocr.locator('p').first()).toHaveCSS('overflow', 'visible');
  await expect(ocr.locator('li')).toHaveText(['☑ Completed', '☐ Still open']);
  await expect(ocr.locator('mark')).toHaveText(['C++', 'C++', 'C++']);
  await expect(ocr.locator('table')).toHaveCount(2);
  await expect(ocr.locator('thead th').last()).toHaveCSS('text-align', 'right');
  await expect(ocr.locator('th[colspan="6"]')).toHaveText('Annual costs');
  await expect(ocr.locator('pre code')).toHaveText('<script>literal code</script>');
  await expect(ocr).toContainText('Readable label');
  await expect(ocr).toContainText('Image description');
  await expect(ocr.locator('script,style,iframe,img,input,form,button,a,[src],[href],.reader')).toHaveCount(0);
  await expect(ocr.locator('table').last()).toHaveCSS('position', 'static');
  expect(await ocr.locator('.ocr-table').last().evaluate(el => el.scrollWidth > el.clientWidth)).toBe(true);
  expect(await ocr.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
  expect(unexpected).toEqual([]);
});

test('controlled image URLs, duplicate crop names, inline PNGs and missing assets', async ({ page, library }) => {
  const id = await uploadPdf(library, {
    pages: 1, label: 'Figures', figures: [[1, 0], [1, 1], [1, 2], [1, 3]],
    text: () => `![Figure one](${crop(1)})

<table><tr><td><img src="${crop(1, 1)}" alt="Seal" style="position:fixed"
 srcset="/beacon 2x" onload="window.untrusted = true"></td></tr></table>

![Figure two](${crop(1, 2)})

![Embedded](data:image/png;base64,${png})

![Missing figure](${crop(1, 3)})`,
  });
  const path = `/api/v1/documents/${id}`;
  // Legacy OCR sections could reuse a crop name. Current ingestion requires
  // unique names, so alias only that metadata and keep the actual image IDs.
  const images: number[] = [];
  await page.route(`**${path}`, async route => {
    const response = await route.fetch();
    const doc = await response.json();
    const [first, , third] = doc.images;
    first.width = 900;
    first.height = 600;
    doc.content = doc.content.replace(third.src, first.src);
    third.src = first.src;
    for (const image of doc.images) images.push(image.id);
    await route.fulfill({ response, json: doc });
  });
  const loaded: number[] = [];
  await page.route(`**${path}/images/*`, async route => {
    const asset = Number(route.request().url().split('/').at(-1));
    loaded.push(asset);
    if (asset === images[3]) return route.fulfill({ status: 404 });
    await route.continue();
  });
  await page.goto('/');
  await card(page, id).click();
  await button(page, 'OCR text').click();
  const ocr = page.locator('article .ocr-markdown');
  await expect(ocr).toContainText('Missing figure');
  await expect(ocr.locator('img')).toHaveCount(4);
  await expect(ocr.locator('table img')).toHaveAttribute('alt', 'Seal');
  await expect(ocr.locator('img[style],img[onload],img[srcset]')).toHaveCount(0);
  const first = ocr.getByAltText('Figure one');
  await expect(first).toHaveAttribute('src', `${path}/images/${images[0]}`);
  await expect(ocr.getByAltText('Figure two')).toHaveAttribute('src', `${path}/images/${images[2]}`);
  await expect.poll(() => ocr.locator('img').evaluateAll(nodes =>
    nodes.every(img => img instanceof HTMLImageElement && img.naturalWidth === 3 &&
      img.naturalHeight === 2 && img.loading === 'lazy'))).toBe(true);
  expect(loaded.sort()).toEqual([...images].sort());
  expect(await ocr.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
  const box = (await first.boundingBox())!;
  expect(box.width).toBeLessThan(390);
  expect(box.width / box.height).toBeCloseTo(1.5, 1);
});

test('image-only OCR, incomplete code fences and the wide image switch', async ({ page, library }) => {
  const image = `![image](${crop(1)})`;
  const missing = await uploadPdf(library, {
    pages: 1, label: 'Unresolved',
    text: () => '![image](crops/001.jpg)\n\n![](https://example.invalid/beacon)',
  });
  const only = await uploadPdf(library, {
    pages: 1, label: 'Illustration', figures: [[1, 0]], text: () => image,
  });
  const fence = await uploadPdf(library, {
    pages: 1, label: 'Fences', figures: [[1, 0]],
    text: () => `~~~text\n${image}\n~~~\n\n~~~json\nunfinished\n\n${image}`,
  });
  const ocr = page.locator('article .ocr-markdown');
  async function show(id: number) {
    await card(page, id).click();
    await button(page, 'OCR text').click();
  }
  await page.goto('/');
  await show(missing);
  await expect(ocr).toHaveText('No OCR text available.');
  await expect(ocr.locator('img')).toHaveCount(0);
  await button(page, 'Close reader').click();
  await show(only);
  await expectImage(ocr.locator('img'));
  await expect(ocr).toHaveText('');
  await button(page, 'Close reader').click();
  await show(fence);
  await expect(ocr.locator('pre code')).toHaveText([image, 'unfinished']);
  await expectImage(ocr.locator('img'));
  await page.setViewportSize({ width: 1100, height: 768 });
  await expect(page.getByRole('region', { name: 'PDF pages' })).toBeVisible();
  await expect(page.locator('.pdf-page .textLayer')).toHaveText('Fences 1');
  await expect(ocr).toBeVisible();
  await expect(page.locator('.reader .switch')).toHaveCount(0);
  await button(page, 'Close reader').click();
  await card(page, plan.documents.january).click();
  await expectImage(page.locator('.reader .paper img'));
  await button(page, 'OCR text').click();
  await expect(ocr).toBeVisible();
  await expect(page.locator('.reader .paper img')).toHaveCount(0);
});
