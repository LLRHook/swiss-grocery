import test from 'node:test';
import assert from 'node:assert/strict';
import demo from './demo.json' with { type: 'json' };
import { validateReceipt } from './receipt.ts';
import { stopCost, buildTrips, priceTrips, tripText } from './trip.ts';

function basket(rows) {
  const stores = new Map();
  const lines = rows.map((row, i) => {
    const offers = [];
    row.forEach((cents, s) => {
      if (cents === null) return;
      const market = stores.get(s) ?? { store_id: s + 1, store: 'Shop ' + (s + 1), priced: 0, subtotal_cents: 0 };
      market.subtotal_cents += cents;
      market.priced++;
      stores.set(s, market);
      offers.push({ store_id: s + 1, store: market.store, unit_cents: cents, line_cents: cents });
    });
    offers.sort((a, b) => a.unit_cents - b.unit_cents || a.store_id - b.store_id);
    return { item_id: i + 1, product_id: 1, name: 'Apples', unit: 'each', quantity: 1, price_unit: 'each', charged_quantity: 1, offers };
  });
  const priced = lines.filter(line => line.offers.length > 0);
  const total = priced.reduce((sum, line) => sum + line.offers[0].line_cents, 0);
  const comparisons = [...stores.values()].map(s => ({
    ...s, extra_cents: s.priced === priced.length ? s.subtotal_cents - total : null,
  }));
  return validateReceipt({
    list_id: 1, name: 'Trial', currency: 'CHF', priced: priced.length, subtotal_cents: priced.length ? total : null,
    stores: comparisons, lines,
  }, 1);
}

test('CHF input accepts decimal comma and never rounds an ambiguous fee', () => {
  for (const [s, expected] of [['0', 0], [' 0,6 ', 60], ['.25', 25], ['999999.99', 99999999]]) {
    assert.equal(stopCost(s), expected);
  }
  for (const s of ['', ' ', '.', '0,', '1,000', 'NaN', '-0.01', '1e2', '1,002.55', '1000000']) {
    assert.equal(stopCost(s), null);
  }
  for (const n of [-1, 1.1, NaN, Infinity, 100000000]) {
    assert.throws(() => priceTrips(buildTrips(demo), n));
  }
});

test('at 60 cents one stop wins a tie without dropping the two pear lines', () => {
  const book = buildTrips(demo);
  const free = priceTrips(book, 0);
  assert.equal(free.oneStopAt, 60);
  assert.equal(free.best.goods, 682);
  assert.equal(free.best.travel, 0);
  assert.deepEqual(free.best.stops.map(s => [s.id, s.subtotal, s.items.map(i => i.line.item_id)]),
    [[101, 202, [1, 3]], [102, 480, [2]]]);
  assert.deepEqual(free.options.map(r => r.goods), [742, 682]);
  assert.equal(priceTrips(book, 59).best.total, 741);
  assert.equal(priceTrips(book, 60).best.stops.length, 1);
  assert.equal(priceTrips(book, 200).best.total, 742);
  assert.equal(priceTrips(book, 50).best.stops, free.best.stops);
});

test('shopping list includes missing rows, the extra cost, rounded prices and source times', () => {
  const best = priceTrips(buildTrips(demo), 50).best;
  const text = tripText(demo, best, true);
  assert.match(text, /^Fictional example\nSaturday market\n3 of 5 priced/);
  assert.match(text, /Birch · CHF 2\.02/);
  assert.match(text, /Pears × 0\.5 kg · CHF 0\.58/);
  assert.match(text, /Pears × 1\.25 kg · CHF 1\.44/);
  assert.match(text, /2025-04-12 08:30:00 UTC/);
  assert.match(text, /Oats × 2 pack · CHF 4\.80/);
  assert.match(text, /Flour × 1 bag · No in-stock CHF offer/);
  assert.match(text, /Flowers × 1 · No linked product/);
  assert.match(text, /Additional stops · CHF 0\.50\nPartial trip estimate · CHF 7\.32$/);
  assert.equal(text.match(/\[ \]/g).length, 5);
  assert.doesNotMatch(text, /Pine/);
  assert.match(tripText(demo, best, false), /^Local list #1/);
});

test('shopping list shows packs to buy and lines whose unit cannot be converted', () => {
  const receipt = basket([[270], [null]]);
  Object.assign(receipt.lines[0], { name: 'Flour', quantity: 600, unit: 'g', price_unit: '500 g pack', charged_quantity: 2 });
  receipt.lines[0].offers[0].unit_cents = 135;
  Object.assign(receipt.lines[1], { name: 'Sugar', quantity: 2, unit: 'tbsp', unit_mismatch: true });
  const text = tripText(receipt, priceTrips(buildTrips(receipt), 0).best, false);
  assert.match(text, /Flour × 600 g · CHF 2\.70\n    2 × CHF 1\.35 per 500 g pack/);
  assert.match(text, /Sugar × 2 tbsp · Not priced: cannot convert tbsp to packs/);
});

test('no single store can price the basket', () => {
  const book = buildTrips(basket([[0,null], [null,5], [null,null]]));
  const plan = priceTrips(book, 100);
  assert.equal(plan.best.total, 105);
  assert.equal(plan.best.stops.length, 2);
  assert.equal(plan.single, undefined);
  assert.equal(plan.oneStopAt, null);
});

test('three-way savings set the single-stop threshold with exact ceiling division', () => {
  const receipt = basket([[10, null, null], [60, 10, null], [61, null, 10]]);
  const book = buildTrips(receipt);
  assert.deepEqual(book.routes.map(r => r.goods), [131, 80, 30]);
  assert.equal(priceTrips(book, 49).best.stops.length, 3);
  assert.equal(priceTrips(book, 50).best.stops.length, 2);
  assert.equal(priceTrips(book, 51).best.stops.length, 1);
  assert.equal(priceTrips(book, 0).oneStopAt, 51);
});

test('equal prices choose consistently even when rows arrive reversed', () => {
  const a = basket([[100,100],[50,50]]);
  const b = structuredClone(a);
  b.stores.reverse();
  for (const item of b.lines) item.offers.reverse();
  const one = priceTrips(buildTrips(a), 0);
  assert.deepEqual(one.best.stops.map(s => s.id), [1]);
  assert.equal(one.oneStopAt, 0);
  assert.deepEqual(priceTrips(buildTrips(b), 0).best.stops.map(s => s.id), [1]);
});

test('unknown lines never become a zero-price trip and an explicit zero is valid', () => {
  for (const lines of [[], [[null]], [[null], [null]]]) {
    const book = buildTrips(basket(lines));
    assert.ok(book.fallback);
    assert.equal(priceTrips(book, 0).best, undefined);
  }
  assert.equal(priceTrips(buildTrips(basket([[0]])), 10).best.total, 0);
});

test('large inputs keep the original comparison available without an exponential allocation', () => {
  assert.match(buildTrips(basket([Array(13).fill(1)])).fallback, /large/);
  assert.match(buildTrips(basket(Array(611).fill(Array(12).fill(1)))).fallback, /large/);
  assert.equal(priceTrips(buildTrips(basket([Array(12).fill(1)])), 0).best.total, 1);
  assert.match(buildTrips(basket([[Number.MAX_SAFE_INTEGER]])).fallback, /exact/);
});

// Independently assign each item to every store with a valid offer. Compare
// all possible assignments, including those that revisit the same shop.
function bruteForce(receipt, fee) {
  const lines = receipt.lines.filter(l => l.offers.length);
  const stops = new Set();
  let best;
  function visit(i, goods) {
    if (i === lines.length) {
      const n = stops.size;
      const total = goods + fee * (n - 1);
      if (!best || total < best.total || (total === best.total && n < best.n)) best = { total, n };
      return;
    }
    for (const offer of lines[i].offers) {
      const existed = stops.has(offer.store_id);
      stops.add(offer.store_id);
      visit(i + 1, goods + offer.line_cents);
      if (!existed) stops.delete(offer.store_id);
    }
  }
  if (lines.length) visit(0, 0);
  return best;
}

test('1,200 deterministic baskets match exhaustive item assignments at six stop costs', () => {
  let seed = 317;
  const next = () => (seed = (Math.imul(1664525, seed) + 1013904223) >>> 0) / 2 ** 32;
  for (let trial = 0; trial < 1200; trial++) {
    const width = trial % 5 + 1;
    const rows = Array.from({ length: Math.floor(next() * 6) + 1 }, () =>
      Array.from({ length: width }, () => next() < 0.34 ? null : Math.floor(next() * 60)));
    const receipt = basket(rows);
    const book = buildTrips(receipt);
    for (const fee of [0, 1, 5, 12, 25, 150]) {
      const expected = bruteForce(receipt, fee);
      const { best, oneStopAt } = priceTrips(book, fee);
      assert.equal(best?.total, expected?.total);
      assert.equal(best?.stops.length, expected?.n);
      if (!best) continue;
      if (oneStopAt !== null) assert.equal(best.stops.length === 1, fee >= oneStopAt);
      const lines = best.stops.flatMap(s => s.items);
      assert.equal(lines.length, receipt.priced);
      assert.equal(new Set(lines.map(i => i.line.item_id)).size, lines.length);
      assert.equal(lines.reduce((acc, i) => acc + i.offer.line_cents, 0), best.goods);
      for (const s of best.stops) assert.ok(s.items.length && s.items.every(i => i.offer.store_id === s.id));
    }
  }
});
