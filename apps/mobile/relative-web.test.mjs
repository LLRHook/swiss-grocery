import test from 'node:test';
import assert from 'node:assert/strict';
import { localAssets } from './relative-web.mjs';

test('export works below any directory and repeated runs keep the same paths', () => {
  const source = '<link href="/favicon.ico"><script src="/_expo/static/js/web/a.js"></script>';
  const output = localAssets(source);
  assert.equal(output, '<link href="./favicon.ico"><script src="./_expo/static/js/web/a.js"></script>');
  assert.equal(localAssets(output), output);
});

test('missing the expected executable bundle stops an offline export', () => {
  assert.throws(() => localAssets('<link href="/favicon.ico">'), /Expo web bundle/);
});
