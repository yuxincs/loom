import type { Library } from './fixtures.js';
import { pdf, type PdfOptions } from './pdf.js';

// Synthetic 3-by-2 raster used both as an OCR crop and an embedded image.
export const png = 'iVBORw0KGgoAAAANSUhEUgAAAAMAAAACCAIAAAASFvFNAAAAEElEQVR4nGP4b7wKghjgLABxogspfQoBgQAAAABJRU5ErkJggg==';
export function crop(page: number, order = 0) {
  return `imgs/input_page_${String(page).padStart(3, '0')}/${String(order).padStart(3, '0')}_img_in_image_box_0_0_120_80.png`;
}

type Upload = PdfOptions & {
  text?: (page: number) => string;
  figures?: [page: number, order: number][];
};

// Register just the recognition result. Upload, storage, indexing, image
// resolution, thumbnails and byte-range reads use the actual server.
export async function uploadPdf(library: Library, options: Upload) {
  const { pages, label = 'Selectable sheet', text, figures = [] } = options;
  const bytes = pdf(options);
  let markdown = '';
  let end = 0;
  const page_ranges = Array.from({ length: pages }, (_, index) => {
    const page = index + 1;
    const part = text ? text(page).trim() : `OCR ${label} ${page}`;
    const separator = markdown && part ? '\n\n' : '';
    const start = end + separator.length;
    end = start + [...part].length; // Scalar offsets, including non-BMP text.
    markdown += separator + part;
    return { page, start, end };
  });
  await library.register(bytes, {
    pages, markdown, page_ranges,
    figures: figures.map(([page, order]) => ({ page, order, png: [...Buffer.from(png, 'base64')] })),
  });
  const id = await library.upload(bytes, label);
  await library.waitReady(id);
  return id;
}
