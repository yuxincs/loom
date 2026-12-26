import { expect, type Locator } from '@playwright/test';

// A single browser DataTransfer spans the full native drag sequence.
export async function drag(target: Locator, ...files: { name: string; buffer: Buffer }[]) {
  const transfer = await target.evaluateHandle((_, payload) => {
    const data = new DataTransfer();
    for (const { name, content } of payload) {
      const bytes = Uint8Array.from(atob(content), c => c.charCodeAt(0));
      const type = name.endsWith('.pdf') ? 'application/pdf' :
        name.endsWith('.png') ? 'image/png' : 'image/jpeg';
      data.items.add(new File([bytes], name, { type }));
    }
    if (!payload.length) data.setData('text/uri-list', 'https://example.invalid');
    return data;
  }, files.map(({ name, buffer }) => ({ name, content: buffer.toString('base64') })));
  const send = (type: string) => target.evaluate((node, { type, dataTransfer }) =>
    !node.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, dataTransfer })),
    { type, dataTransfer: transfer });
  await send('dragenter');
  expect(await send('dragover')).toBe(files.length > 0);
  return async (event: 'drop' | 'dragleave') => {
    try {
      return await send(event);
    } finally {
      await transfer.dispose();
    }
  };
}
