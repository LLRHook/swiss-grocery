import { memo, useMemo } from 'react';
import { Platform, Pressable, StyleSheet, Text, TextInput, View } from 'react-native';

import { money, sourceTime, type Receipt } from './receipt';
import { buildTrips, priceTrips, stopCost, tripText, type Trip } from './trip';

type Props = {
  receipt: Receipt;
  example: boolean;
  fee: string;
  setFee: (value: string) => void;
  share: (text: string) => void;
};

const stops = (n: number) => n + (n === 1 ? ' stop' : ' stops');

export function TripPlanner({ receipt, example, fee, setFee, share }: Props) {
  const book = useMemo(() => buildTrips(receipt), [receipt]);
  const cents = stopCost(fee);
  const plan = cents === null ? null : priceTrips(book, cents);
  const best = plan?.best;
  const missing = receipt.lines.length - receipt.priced;
  return (
    <>
      <Text style={s.label}>{example ? 'FICTIONAL EXAMPLE' : 'LOCAL LIST #' + receipt.list_id} · {receipt.name}</Text>
      <Text accessibilityRole="header" aria-level={1} style={s.title}>Worth another stop?</Text>
      <Text style={s.note}>
        Compare the same {receipt.priced} priced {receipt.priced === 1 ? 'line' : 'lines'} each time.
        {' '}The first store adds no trip cost. Enter the same extra cost for each store after that.
      </Text>
      {book.fallback ? <Text style={s.warning}>{book.fallback}</Text> : <>
        <View style={s.input}>
          <Text style={[s.strong, s.grow]}>Extra stop · CHF</Text>
          <TextInput accessibilityLabel="Cost per additional stop in Swiss francs"
            value={fee} onChangeText={setFee} selectTextOnFocus keyboardType="decimal-pad" style={s.field} />
        </View>
        <View style={s.presets}>
          {['0.00', '0.50', '1.00'].map(amount =>
            <Pressable accessibilityRole="button" accessibilityLabel={'Set extra stop cost to CHF ' + amount} key={amount}
              style={s.preset} onPress={() => setFee(amount)}>
              <Text style={s.strong}>{amount}</Text>
            </Pressable>)}
        </View>
        {cents === null && <Text accessibilityRole="alert" style={s.warning}>
          Enter 0 to 999999.99, with at most two decimal places. Use zero for a free stop.
        </Text>}
        {best && plan && <>
          <View style={s.hero} accessibilityLiveRegion="polite">
            <Text style={s.accent}>{missing ? 'PARTIAL TRIP ESTIMATE' : 'TRIP ESTIMATE'} · {stops(best.stops.length)}</Text>
            <Text style={s.amount}>{money(best.total)}</Text>
            <Text style={s.light}>{best.stops.map(stop => stop.store).join(' + ')}</Text>
            <Text style={s.light}>Goods {money(best.goods)} · Extra stops {money(best.travel)}</Text>
            <Text style={s.light}>{receipt.priced} of {receipt.lines.length} priced · {missing} missing</Text>
            {plan.single && plan.single.total > best.total &&
              <Text style={s.accent}>Save {money(plan.single.total - best.total)} versus one store</Text>}
          </View>

          <Text accessibilityRole="header" aria-level={2} style={s.heading}>Compare trips</Text>
          <Text style={s.note}>{plan.oneStopAt === null
            ? 'No single store carries all priced items. The shortest option needs ' + stops(plan.options[0].stops.length) + '.'
            : plan.oneStopAt === 0 ? 'Adding a store cannot make these goods cheaper.'
            : 'One store wins at ' + money(plan.oneStopAt) + ' or more per extra stop. Ties favor fewer stops.'}</Text>
          <Text style={s.note}>Only trips that improve the goods total are shown. Prices below include extra stops.</Text>
          {plan.options.map(option => (
            <View key={option.stops.length} style={[s.option, best === option && s.selected]}>
              <View style={s.grow}>
                <Text style={s.strong}>{stops(option.stops.length)}{best === option ? ' · Best total' : ''}</Text>
                <Text style={s.note}>{option.stops.map(stop => stop.store).join(' + ')}</Text>
              </View>
              <Text style={s.price}>{money(option.total)}</Text>
            </View>
          ))}

          <Pressable accessibilityRole="button" style={s.button} onPress={() => share(tripText(receipt, best, example))}>
            <Text style={s.buttonText}>{Platform.OS === 'web' ? 'Download shopping list' : 'Share shopping list'}</Text>
          </Pressable>
          <ShoppingList stops={best.stops} receipt={receipt} />
        </>}
      </>}
    </>
  );
}

// Changing the fee usually leaves the allocation unchanged. Reuse those rows.
const ShoppingList = memo(function ShoppingList({ stops, receipt }: { stops: Trip['stops']; receipt: Receipt }) {
  return (
    <>
      <Text accessibilityRole="header" aria-level={2} style={s.heading}>Shopping list</Text>
      <Text style={s.note}>In-stock CHF offers only. Older source times may reflect import time.</Text>
      {stops.map(stop => (
        <View key={stop.id} style={s.group}>
          <View style={s.row}>
            <Text accessibilityRole="header" aria-level={3} style={[s.heading, s.grow]}>{stop.store}</Text>
            <Text style={s.price}>{money(stop.subtotal)}</Text>
          </View>
          {stop.items.map(({ line, offer }) => (
            <View style={s.line} key={line.item_id}>
              <View style={s.row}>
                <Text style={[s.strong, s.grow]}>{line.name} × {[line.quantity, line.unit].filter(Boolean).join(' ')}</Text>
                <Text style={s.price}>{money(offer.line_cents)}</Text>
              </View>
              <Text style={s.note}>{money(offer.unit_cents)} per {line.unit || 'item'}</Text>
              <Text style={s.note}>Source time · {sourceTime(offer.last_scraped_at)}</Text>
            </View>
          ))}
        </View>
      ))}
      {receipt.lines.length > receipt.priced && <View style={s.missing}>
        <Text accessibilityRole="header" aria-level={2} style={s.heading}>Missing · Excluded</Text>
        {receipt.lines.filter(line => !line.offers.length).map(line =>
          <Text style={s.note} key={line.item_id}>
            {line.name} × {[line.quantity, line.unit].filter(Boolean).join(' ')}
            {line.product_id === null ? ' · No linked product' : ' · No in-stock CHF offer'}
          </Text>)}
      </View>}
    </>
  );
});

const ink = '#153d33';
const s = StyleSheet.create({
  grow: { flex: 1, minWidth: 0 },
  label: { color: '#52655c', fontSize: 13, fontWeight: '700', marginTop: 6 },
  title: { color: ink, fontSize: 27, fontWeight: '800' },
  heading: { fontWeight: '700', fontSize: 21, color: ink },
  input: { flexDirection: 'row', alignItems: 'center', gap: 8, flexWrap: 'wrap' },
  field: { minWidth: 136, width: '45%', padding: 12, fontSize: 18, fontWeight: '700', color: ink,
    backgroundColor: 'white', borderColor: '#74867a', borderWidth: 1, borderRadius: 12, textAlign: 'right' },
  presets: { flexDirection: 'row', gap: 8 },
  preset: { flex: 1, paddingVertical: 12, alignItems: 'center', borderRadius: 12, backgroundColor: '#e7eddf' },
  strong: { color: ink, fontSize: 16, fontWeight: '600' },
  warning: { color: '#954224', fontSize: 15, fontWeight: '600' },
  hero: { backgroundColor: ink, borderRadius: 20, padding: 18, gap: 5, marginBottom: 8 },
  accent: { color: '#d6ee99', fontSize: 14, fontWeight: '700' },
  light: { color: '#f0f7e6', fontSize: 15 },
  amount: { color: '#fff', fontSize: 32, fontVariant: ['tabular-nums'], fontWeight: '700' },
  note: { color: '#465f55', fontSize: 15, lineHeight: 21 },
  price: { color: ink, fontSize: 16, fontVariant: ['tabular-nums'], fontWeight: '700', flexShrink: 1 },
  option: { flexDirection: 'row', alignItems: 'center', gap: 10, padding: 13, borderColor: '#ced8cf',
    borderWidth: 1, borderRadius: 14 },
  selected: { backgroundColor: '#e7f1d7', borderColor: ink },
  row: { flexDirection: 'row', alignItems: 'center', justifyContent: 'space-between', gap: 8 },
  group: { backgroundColor: '#fff', padding: 16, borderRadius: 16, gap: 8 },
  line: { paddingTop: 10, borderTopWidth: 1, borderColor: '#e1e6df', gap: 4 },
  missing: { backgroundColor: '#f8eddf', padding: 16, borderRadius: 16, gap: 8 },
  button: { padding: 15, backgroundColor: ink, borderRadius: 13, alignItems: 'center', marginBottom: 10 },
  buttonText: { color: '#fff', fontSize: 16, fontWeight: '700' },
});
