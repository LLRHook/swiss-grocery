import assert from 'node:assert/strict';
import { test } from 'node:test';
import demo from './demo.json' with { type: 'json' };
import { listID, money, receiptText, sourceTime, validateReceipt, viewReceipt } from './receipt.ts';

test('mixed receipt uses rounded server cents and distinguishes missing products', () => {
  const view = viewReceipt(validateReceipt(demo, 1), null);
  assert.equal(view.label, 'Partial subtotal');
  assert.equal(view.amount, 'CHF 6.82');
  assert.equal(view.coverage, '3 of 5 priced · 2 missing');
  assert.deepEqual(view.lines.map(l => l.amount), ['CHF 0.58', 'CHF 4.80', 'CHF 1.44', null, null]);
  assert.equal(view.lines[3].detail, 'No in-stock CHF offer');
  assert.equal(view.lines[4].detail, 'No linked product');
  assert.equal(view.lines[0].source, '2025-04-12 08:30:00 UTC');
  assert.equal(view.lines[1].source, 'Unknown');
  assert.equal(view.lines[3].source, 'Unknown');
});

test('recipe amounts show the packs charged and unconvertible units say so', () => {
  const receipt = {
    list_id: 1, name: 'Recipe', currency: 'CHF', priced: 1, subtotal_cents: 270,
    stores: [{ store_id: 1, store: 'Birch', priced: 1, subtotal_cents: 270, extra_cents: 0 }],
    lines: [
      { item_id: 1, product_id: 1, name: 'Flour', quantity: 600, unit: 'g', price_unit: '500 g pack', charged_quantity: 2,
        offers: [{ store_id: 1, store: 'Birch', unit_cents: 135, line_cents: 270 }] },
      { item_id: 2, product_id: 2, name: 'Cheese', quantity: 200, unit: 'g', unit_mismatch: true, offers: [] },
    ],
  };
  const view = viewReceipt(validateReceipt(receipt, 1), null);
  assert.equal(view.lines[0].detail, 'Birch · 2 × CHF 1.35 per 500 g pack');
  assert.equal(view.lines[1].detail, 'Not priced: cannot convert g to packs');
  assert.equal(view.label, 'Partial subtotal');
  // A receipt from an API that never converted units is refused, not displayed.
  delete receipt.lines[0].price_unit;
  assert.throws(() => validateReceipt(receipt, 1));
});

test('selected store drives the receipt and shared text, including missing lines', () => {
  const cedar = viewReceipt(demo, 102);
  assert.equal(cedar.lines[0].amount, 'CHF 1.01');
  assert.equal(cedar.lines[0].source, 'Unknown');
  assert.equal(cedar.amount, 'CHF 8.32');
  const text = receiptText(demo, 103, true);
  assert.match(text, /Fictional example\nSaturday market\nPine\n1 of 5 priced · 4 missing/);
  assert.match(text, /Pears × 0.5 kg — Missing\nUnavailable at this store/);
  assert.match(text, /Partial subtotal · CHF 5.00/);
  assert.doesNotMatch(text, /Birch|Cedar|CHF 6.82/);
  assert.match(receiptText(demo, null, false), /^Local list #1/);
});

test('unknown observations stay unknown and cents never round a second time', () => {
  for (const stamp of [undefined, null, '', 'not a time', '2023-02-29T12:00:00Z']) {
    assert.equal(sourceTime(stamp), 'Unknown');
  }
  assert.equal(money(0), 'CHF 0.00');
  assert.equal(money(5), 'CHF 0.05');
  assert.equal(money(Number.MAX_SAFE_INTEGER), 'CHF 90071992547409.91');
});

test('no price differs from zero, fully priced and empty baskets', () => {
  const missing = { ...demo, lines: demo.lines.slice(3), stores: [], priced: 0, subtotal_cents: null };
  assert.equal(viewReceipt(validateReceipt(missing, 1), null).amount, null);
  assert.equal(viewReceipt(missing, null).label, 'No prices available');
  assert.equal(viewReceipt({ ...missing, lines: [] }, null).label, 'Nothing left to buy');
  const complete = { ...demo, lines: demo.lines.slice(0, 3) };
  assert.equal(viewReceipt(complete, null).label, 'Basket total');
  assert.equal(viewReceipt(complete, 103).label, 'Partial subtotal');
});

test('invalid IDs and incorrect or non-comparable totals fail closed', () => {
  assert.equal(listID(' 001 '), 1);
  for (const raw of ['0', '-1', '1.1', '1e2', '2147483648', '']) assert.equal(listID(raw), null);
  assert.throws(() => validateReceipt(demo, 2));
  assert.throws(() => validateReceipt({ ...demo, currency: 'EUR' }, 1));
  assert.throws(() => validateReceipt({ ...demo, subtotal_cents: 681 }, 1));
  assert.throws(() => validateReceipt({ ...demo, stores: [] }, 1));
  const repeated = structuredClone(demo);
  repeated.lines[0].offers.push(repeated.lines[0].offers[0]);
  assert.throws(() => validateReceipt(repeated, 1));
  const wrong = structuredClone(demo);
  wrong.stores[2].extra_cents = -182;
  assert.throws(() => validateReceipt(wrong, 1));
});
