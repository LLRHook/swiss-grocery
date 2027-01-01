import { money, sourceTime, type Offer, type Receipt } from './receipt.ts';

type Line = Receipt['lines'][number];
type Stop = { id: number; store: string; subtotal: number; items: { line: Line; offer: Offer }[] };
type Route = { goods: number; stops: Stop[] };
type TripBook = { routes: Route[]; fallback?: string };
export type Trip = Route & { perStop: number; travel: number; total: number };

const maxStores = 12;
const maxWork = 2_500_000;
const maxFee = 99_999_999;

export function stopCost(input: string): number | null {
  const s = input.trim();
  if (!/^(?:\d{1,6}(?:[.,]\d{1,2})?|[.,]\d{1,2})$/.test(s)) return null;
  const [francs, cents = ''] = s.split(/[.,]/);
  return Number(francs) * 100 + Number(cents.padEnd(2, '0'));
}

// A set of stores is comparable only if it covers every priced line.
// For each line compute the cheapest offer in every set once, adding a
// single store to an already solved subset. Unavailable stays Infinity.
// This uses O(2^stores) scratch space, independent of basket length.
export function buildTrips(receipt: Receipt): TripBook {
  if (!receipt.priced) return { routes: [], fallback: 'No priced lines to plan yet.' };
  const count = receipt.stores.length;
  if (count > maxStores || receipt.priced * (1 << count) > maxWork) {
    return { routes: [], fallback: 'This basket is too large for the on-device trip planner. Compare individual stores instead.' };
  }
  const stores = [...receipt.stores].sort((a, b) => a.store_id - b.store_id);
  const bits = new Map(stores.map((store, i) => [store.store_id, 1 << i]));
  const size = 1 << count;
  const subtotal = new Float64Array(size);
  const cost = new Float64Array(size);
  const length = new Uint8Array(size);
  for (let mask = 1; mask < size; mask++) length[mask] = length[mask & (mask - 1)] + 1;

  let bound = maxFee * count;
  for (const line of receipt.lines) {
    if (!line.offers.length) continue;
    let largest = 0;
    cost.fill(Infinity);
    for (const offer of line.offers) {
      const bit = bits.get(offer.store_id);
      if (!bit) throw new Error('Unknown store');
      largest = Math.max(largest, Math.abs(offer.line_cents));
      cost[bit] = offer.line_cents;
    }
    // Preserve exact integer cents through additions and comparisons.
    bound += largest;
    if (!Number.isSafeInteger(bound) || !Number.isSafeInteger(2 * bound)) {
      return { routes: [], fallback: 'Amounts too large for an exact trip comparison.' };
    }
    for (let mask = 1; mask < size; mask++) {
      const rest = mask & (mask - 1);
      if (rest) cost[mask] = Math.min(cost[rest], cost[mask ^ rest]);
      subtotal[mask] += cost[mask];
    }
  }

  // One cheapest set per stop count. Scanning masks in the order of
  // sorted store IDs makes ties repeatable even if offers arrive shuffled.
  const winners = new Uint16Array(count + 1);
  for (let mask = 1; mask < size; mask++) {
    if (!Number.isFinite(subtotal[mask])) continue;
    const n = length[mask];
    if (!winners[n] || subtotal[mask] < subtotal[winners[n]]) winners[n] = mask;
  }
  const routes: Route[] = [];
  let cheapest = Infinity;
  for (const mask of winners) {
    // An extra stop that does not lower the goods total can never win.
    if (!mask || subtotal[mask] >= cheapest) continue;
    cheapest = subtotal[mask];
    const groups = new Map<number, Stop>();
    for (const [i, store] of stores.entries()) {
      if (mask & (1 << i)) {
        groups.set(store.store_id, { id: store.store_id, store: store.store, subtotal: 0, items: [] });
      }
    }
    for (const line of receipt.lines) {
      let pick: Offer | undefined;
      for (const o of line.offers) {
        if (!groups.has(o.store_id)) continue;
        if (!pick || o.line_cents < pick.line_cents ||
            (o.line_cents === pick.line_cents && (o.unit_cents < pick.unit_cents ||
              (o.unit_cents === pick.unit_cents && o.store_id < pick.store_id)))) pick = o;
      }
      if (pick) {
        const stop = groups.get(pick.store_id)!;
        stop.items.push({ line, offer: pick });
        stop.subtotal += pick.line_cents;
      }
    }
    routes.push({ goods: cheapest, stops: [...groups.values()] });
  }
  return { routes };
}

// Only the retained routes depend on the fee. Prefer fewer stops on a tie.
export function priceTrips(book: TripBook, fee: number) {
  if (!Number.isSafeInteger(fee) || fee < 0 || fee > maxFee) throw new Error('Invalid stop cost');
  const options: Trip[] = [];
  let best: Trip | undefined;
  let threshold = 0;
  for (const route of book.routes) {
    const extra = route.stops.length - 1;
    const travel = fee * extra;
    const option = { ...route, perStop: fee, travel, total: route.goods + travel };
    options.push(option);
    if (!best || option.total < best.total) best = option;
    if (extra) threshold = Math.max(threshold, Math.ceil((book.routes[0].goods - route.goods) / extra));
  }
  const single = options[0]?.stops.length === 1 ? options[0] : undefined;
  return { best, options, single, oneStopAt: single ? threshold : null };
}

export function tripText(receipt: Receipt, trip: Trip, example: boolean) {
  const missing = receipt.lines.filter(line => !line.offers.length);
  const result = [
    example ? 'Fictional example' : 'Local list #' + receipt.list_id,
    receipt.name,
    receipt.priced + ' of ' + receipt.lines.length + ' priced · ' + missing.length + ' missing',
    money(trip.perStop) + ' per additional stop · First stop included',
  ];
  for (const stop of trip.stops) {
    result.push('', stop.store + ' · ' + money(stop.subtotal));
    for (const { line, offer } of stop.items) {
      const quantity = [line.quantity, line.unit].filter(Boolean).join(' ');
      result.push('[ ] ' + line.name + ' × ' + quantity + ' · ' + money(offer.line_cents),
        '    ' + money(offer.unit_cents) + ' per ' + (line.unit || 'item') + ' · ' + sourceTime(offer.last_scraped_at));
    }
  }
  if (missing.length) {
    result.push('', 'Missing · Excluded from the estimate');
    for (const line of missing) {
      result.push('[ ] ' + line.name + ' × ' + [line.quantity, line.unit].filter(Boolean).join(' ') +
        (line.product_id === null ? ' · No linked product' : ' · No in-stock CHF offer'));
    }
  }
  result.push('', 'Goods · ' + money(trip.goods), 'Additional stops · ' + money(trip.travel),
    (missing.length ? 'Partial trip estimate · ' : 'Trip estimate · ') + money(trip.total));
  return result.join('\n');
}
