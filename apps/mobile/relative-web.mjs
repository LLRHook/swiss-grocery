// Use relative paths for an unhosted, read-only browser demonstration.
import { readFileSync, writeFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

export function localAssets(html) {
  const result = html.replace(/\b(src|href)="\/(?!\/)/g, '$1="./');
  if (!result.includes('src="./_expo/static/js/web/')) {
    throw new Error('Expected an Expo web bundle. Check its paths before sharing.');
  }
  return result;
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const page = new URL('./dist/index.html', import.meta.url);
  const html = localAssets(readFileSync(page, 'utf8'));
  writeFileSync(page, html);
}
