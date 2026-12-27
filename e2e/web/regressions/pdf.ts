// Real uploads with selectable text, mixed paper sizes and a raster test mark.
// All objects use ASCII, so string lengths give the byte offsets in the xref.
export const externalLink = 'https://example.invalid/reference';
export const padding = 2 * 1024 ** 2;

export type PdfOptions = {
  pages: number;
  label?: string;
  mixed?: boolean;
  jump?: number;
  padding?: number;
};

export function pdf({ pages, label = 'Selectable sheet', mixed, jump, padding }: PdfOptions) {
  if (!/^[\x20-\x7e]+$/.test(label)) throw new Error('Fixture labels must be ASCII');
  const sheets = Array.from({ length: pages }, (_, i) => 4 + 2 * i);
  const objects = [
    '<< /Type /Catalog /Pages 2 0 R >>',
    `<< /Type /Pages /Count ${pages} /Kids [${sheets.map(n => `${n} 0 R`).join(' ')}] >>`,
    '<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>',
  ];
  const links = jump ? [
    `/Dest [${sheets[jump - 1]} 0 R /Fit]`,
    ...[externalLink, 'javascript:blocked', 'data:text/plain,blocked', 'file:///blocked']
      .map(uri => `/A << /S /URI /URI (${uri}) >>`),
  ] : [];
  const refs = links.map((_, i) => `${4 + 2 * pages + i} 0 R`);
  for (const [index, object] of sheets.entries()) {
    const page = index + 1;
    const [w, h] = mixed && page % 4 === 0 ? [800, 600] : [600, 800];
    const annotations = page === 1 && links.length ? `/Annots [${refs.join(' ')}]` : '';
    objects.push(`<< /Type /Page /Parent 2 0 R /MediaBox [0 0 ${w} ${h}]
      /Resources << /Font << /F1 3 0 R >> >> /Contents ${object + 1} 0 R ${annotations} >>`);
    const text = label.replace(/[\\()]/g, '\\$&');
    let stream = `q 0.1 0.6 0.4 rg 30 ${h - 90} 60 60 re f Q
BT /F1 24 Tf 120 ${h - 70} Td (${text} ${page}) Tj ET
`;
    // Keep padding in a distant page's length-delimited stream. Opening the
    // first page should only require the initial and cross-reference ranges.
    if (padding && page === Math.floor(pages / 3)) stream += `% ${'x'.repeat(padding)}\n`;
    objects.push(`<< /Length ${stream.length} >>\nstream\n${stream}endstream`);
  }
  links.forEach((action, i) => {
    const y = 640 - 45 * i;
    objects.push(`<< /Type /Annot /Subtype /Link /Rect [120 ${y} 340 ${y + 30}]
      /Border [0 0 0] ${action} >>`);
  });
  let body = '%PDF-1.4\n';
  const size = objects.length + 1;
  let xref = `xref\n0 ${size}\n0000000000 65535 f \n`;
  objects.forEach((object, i) => {
    xref += `${String(body.length).padStart(10, '0')} 00000 n \n`;
    body += `${i + 1} 0 obj\n${object}\nendobj\n`;
  });
  return Buffer.from(`${body}${xref}trailer\n<< /Size ${size} /Root 1 0 R >>\nstartxref\n${body.length}\n%%EOF\n`);
}
