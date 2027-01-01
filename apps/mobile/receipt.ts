export type Offer = {
  store_id: number;
  store: string;
  unit_cents: number;
  line_cents: number;
  last_scraped_at?: string | null;
};

type Line = {
  item_id: number;
  product_id: number | null;
  name: string;
  quantity: number;
  unit: string;
  // What one unit_cents buys and how many of those the line is charged for.
  price_unit?: string;
  charged_quantity?: number;
  unit_mismatch?: boolean;
  offers: Offer[];
};

type Comparison = {
  store_id: number;
  store: string;
  priced: number;
  subtotal_cents: number;
  extra_cents: number | null;
};

export type Receipt = {
  list_id: number;
  name: string;
  currency: string;
  lines: Line[];
  priced: number;
  subtotal_cents: number | null;
  stores: Comparison[];
};

export function money(cents: number) {
  const digits = String(Math.abs(cents)).padStart(3, '0');
  return `CHF ${cents < 0 ? '-' : ''}${digits.slice(0, -2)}.${digits.slice(-2)}`;
}

export function sourceTime(stamp?: string | null) {
  if (!stamp || !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z$/.test(stamp)) return 'Unknown';
  const date = new Date(stamp);
  if (!Number.isFinite(date.valueOf()) || date.toISOString().slice(0, 19) !== stamp.slice(0, 19)) return 'Unknown';
  return stamp.slice(0, 19).replace('T', ' ') + ' UTC';
}

export function listID(input: string) {
  const id = Number(input.trim());
  return /^\d+$/.test(input.trim()) && id > 0 && id <= 2147483647 ? id : null;
}

// Reject incompatible local API responses before presenting a subtotal.
export function validateReceipt(value: Receipt, id: number) {
  if (value?.list_id !== id || value.currency !== 'CHF' || typeof value.name !== 'string' ||
      !Array.isArray(value.lines) || !Array.isArray(value.stores)) {
    throw new Error('Invalid basket');
  }
  const stores = new Map<number, { name: string; count: number; total: number; lastItem: number }>();
  let previous = 0, priced = 0, total = 0;
  for (const line of value.lines) {
    if (!Number.isInteger(line.item_id) || line.item_id <= previous || typeof line.name !== 'string' ||
        typeof line.unit !== 'string' || !Number.isFinite(line.quantity) || !Array.isArray(line.offers) ||
        (line.product_id === null ? line.offers.length > 0 : !Number.isInteger(line.product_id))) {
      throw new Error('Invalid line');
    }
    // An API without pack conversion would charge one pack per gram.
    if (line.offers.length && (!line.price_unit || !(line.charged_quantity! > 0))) throw new Error('Unconverted line');
    previous = line.item_id;
    for (const [index, offer] of line.offers.entries()) {
      const store = stores.get(offer.store_id) ?? { name: offer.store, count: 0, total: 0, lastItem: 0 };
      if (typeof offer.store !== 'string' || !Number.isInteger(offer.store_id) ||
          !Number.isSafeInteger(offer.unit_cents) || !Number.isSafeInteger(offer.line_cents) ||
          store.lastItem === line.item_id || store.name !== offer.store ||
          offer.unit_cents < line.offers[0].unit_cents) {
        throw new Error('Invalid offer');
      }
      if (index === 0) {
        priced++;
        total += offer.line_cents;
      }
      store.count++;
      store.total += offer.line_cents;
      store.lastItem = line.item_id;
      stores.set(offer.store_id, store);
    }
  }
  if (priced !== value.priced || !Number.isSafeInteger(total) || value.subtotal_cents !== (priced ? total : null)) {
    throw new Error('Inconsistent subtotal');
  }
  for (const s of value.stores) {
    const store = stores.get(s.store_id);
    if (!store || store.name !== s.store || store.count !== s.priced ||
        !Number.isSafeInteger(store.total) || store.total !== s.subtotal_cents ||
        s.extra_cents !== (s.priced === priced ? store.total - total : null)) {
      throw new Error('Inconsistent comparison');
    }
    stores.delete(s.store_id);
  }
  if (stores.size) throw new Error('Missing store');
  return value;
}

// "CHF 2.40 per 500 g pack", led by the pack count when it differs from the list amount.
export function priceBasis(line: Line, offer: Offer) {
  const count = line.charged_quantity === line.quantity ? '' : `${line.charged_quantity} × `;
  return `${count}${money(offer.unit_cents)} per ${line.price_unit}`;
}

export function missingReason(line: Line) {
  if (line.product_id === null) return 'No linked product';
  return line.unit_mismatch ? `Not priced: cannot convert ${line.unit} to packs` : 'No in-stock CHF offer';
}

function selectOffer(line: Line, storeID: number | null) {
  return storeID === null ? line.offers[0] : line.offers.find(o => o.store_id === storeID);
}

export function viewReceipt(receipt: Receipt, storeID: number | null) {
  const store = receipt.stores.find(s => s.store_id === storeID);
  const priced = store?.priced ?? receipt.priced;
  const subtotal = store?.subtotal_cents ?? receipt.subtotal_cents;
  const total = receipt.lines.length;
  const lines = receipt.lines.map(line => {
    const offer = selectOffer(line, store?.store_id ?? null);
    const missing = line.offers.length ? 'Unavailable at this store' : missingReason(line);
    return {
      id: line.item_id,
      name: line.name,
      quantity: [line.quantity, line.unit].filter(Boolean).join(' '),
      amount: offer ? money(offer.line_cents) : null,
      detail: offer ? `${offer.store} · ${priceBasis(line, offer)}` : missing,
      source: sourceTime(offer?.last_scraped_at),
    };
  });
  return {
    title: store?.store ?? 'Lowest per item',
    coverage: `${priced} of ${total} priced · ${total - priced} missing`,
    label: total === 0 ? 'Nothing left to buy' : priced === 0 ? 'No prices available' :
      priced === total ? 'Basket total' : 'Partial subtotal',
    amount: subtotal === null ? null : money(subtotal),
    lines,
  };
}

export function receiptText(receipt: Receipt, storeID: number | null, demo: boolean) {
  const view = viewReceipt(receipt, storeID);
  return [
    demo ? 'Fictional example' : `Local list #${receipt.list_id}`,
    receipt.name, view.title, view.coverage,
    ...view.lines.map(line =>
      `${line.name} × ${line.quantity} — ${line.amount ?? 'Missing'}\n${line.detail} · Source time: ${line.source}`),
    [view.label, view.amount].filter(Boolean).join(' · '),
    'In-stock CHF offers only. Missing items excluded.',
  ].join('\n');
}
