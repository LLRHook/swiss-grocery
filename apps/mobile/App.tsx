import { useMemo, useState } from 'react';
import {
  Alert, Platform, Pressable, ScrollView, Share,
  StyleSheet, Text, TextInput, View,
} from 'react-native';

import { SafeAreaProvider, SafeAreaView } from 'react-native-safe-area-context';
import { StatusBar } from 'expo-status-bar';
import demo from './demo.json';
import { TripPlanner } from './TripPlanner';
import { listID, money, receiptText, validateReceipt, viewReceipt, type Receipt } from './receipt';

// A downloaded copy can only display the bundled example.
const offlineDemo = Platform.OS === 'web' && globalThis.location?.protocol === 'file:';
const host = Platform.OS === 'android' ? '10.0.2.2' : '127.0.0.1';
const api = `http://${host}:8080/api/v1`;

export default function App() {
  return <SafeAreaProvider><Basket /></SafeAreaProvider>;
}

function Basket() {
  const [receipt, setReceipt] = useState<Receipt>(demo);
  const [example, setExample] = useState(true);
  const [selected, setSelected] = useState<number | null>(null);
  const [input, setInput] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [planning, setPlanning] = useState(false);
  const [fee, setFee] = useState('0.00');
  const view = useMemo(() => viewReceipt(receipt, selected), [receipt, selected]);

  function show(next: Receipt, isDemo: boolean) {
    setReceipt(next);
    setExample(isDemo);
    setSelected(null);
    setPlanning(false);
    setFee('0.00');
    setError('');
  }

  async function openList() {
    if (busy || offlineDemo) return;
    const id = listID(input);
    if (id === null) {
      setError('Enter a positive list number.');
      return;
    }
    setBusy(true);
    setError('');
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), 8000);
    try {
      const response = await fetch(`${api}/lists/${id}/receipt`, { signal: controller.signal });
      if (response.status === 404) {
        setError(`List #${id} was not found. Showing the previous basket.`);
        return;
      }
      if (!response.ok) throw new Error();
      show(validateReceipt(await response.json(), id), false);
    } catch {
      setError(`Could not load list #${id}. Check the local API on port 8080. Showing the previous basket.`);
    } finally {
      clearTimeout(timer);
      setBusy(false);
    }
  }

  async function share(message: string, name: 'basket' | 'trip') {
    try {
      if (Platform.OS === 'web') {
        const url = URL.createObjectURL(new Blob([message + '\n'], { type: 'text/plain;charset=utf-8' }));
        const link = document.createElement('a');
        link.href = url;
        link.download = (example ? 'example-' : '') + name + '.txt';
        document.body.append(link);
        try {
          link.click();
        } finally {
          link.remove();
          setTimeout(() => URL.revokeObjectURL(url), 1000);
        }
        return;
      }
      await Share.share({ message });
    } catch {
      if (Platform.OS === 'web') {
        setError('Unable to download this list. Your basket is still available here.');
        return;
      }
      Alert.alert('Unable to open sharing', 'Your basket is still available here.');
    }
  }

  const choices = planning ? [] : [
    { store_id: null, store: 'Lowest per item', priced: receipt.priced, subtotal_cents: receipt.subtotal_cents, extra_cents: null },
    ...receipt.stores,
  ];

  return (
    <SafeAreaView style={s.safe} role={Platform.OS === 'web' ? 'main' : undefined}>
      <StatusBar style="dark" />
      <ScrollView keyboardShouldPersistTaps="handled" contentContainerStyle={s.page}>
        <View style={[s.row, { flexWrap: 'wrap' }]}>
          <Text style={s.brand}><Text style={s.cross}>✚ </Text> SWISS GROCERY</Text>
          {!example && <Pressable accessibilityRole="button" disabled={busy} onPress={() => show(demo, true)}>
            <Text style={s.link}>Show example</Text>
          </Pressable>}
        </View>
        {!offlineDemo && <View style={s.row}>
          <TextInput accessibilityLabel="Local list number" placeholder="Local list number"
            placeholderTextColor="#62716b" style={s.field} keyboardType="number-pad"
            editable={!busy} value={input} onChangeText={setInput} onSubmitEditing={openList} />
          <Pressable style={s.button} accessibilityRole="button" onPress={openList} disabled={busy}>
            <Text style={s.buttonText}>{busy ? 'Loading…' : 'Open list'}</Text>
          </Pressable>
        </View>}
        {!!error && <Text accessibilityRole="alert" style={s.warning}>{error}</Text>}

        {receipt.priced > 0 && <View style={s.modes}>
          {['Compare prices', 'Plan stops'].map((label, index) => {
            const active = planning === (index === 1);
            return (
              <Pressable key={label} accessibilityRole="button"
                {...(Platform.OS === 'web' ? { 'aria-pressed': active } : { accessibilityState: { selected: active } })}
                style={[s.mode, active && s.chosen]} onPress={() => setPlanning(index === 1)}>
                <Text style={active ? s.pale : s.strong}>{label}</Text>
              </Pressable>
            );
          })}
        </View>}
        {planning ? (
          <TripPlanner receipt={receipt} example={example} fee={fee} setFee={setFee}
            share={text => share(text, 'trip')} />
        ) : <>
          <View style={s.hero}>
            <Text style={s.eyebrow}>{example ? 'FICTIONAL EXAMPLE' : `LOCAL LIST #${receipt.list_id}`}</Text>
            <Text accessibilityRole="header" aria-level={1} style={s.title}>{receipt.name}</Text>
            <Text style={s.pale}>{view.title} · {view.label}</Text>
            {view.amount && <Text style={s.total}>{view.amount}</Text>}
            <Text style={s.pale}>{view.coverage}</Text>
          </View>

          {receipt.stores.length > 0 && <>
            <Text accessibilityRole="header" aria-level={2} style={s.section}>Compare stores</Text>
            <Text style={s.note}>Differences use the same {receipt.priced} priced {receipt.priced === 1 ? 'line' : 'lines'}. Select a row to see its receipt.</Text>
            <View accessibilityRole="radiogroup" accessibilityLabel="Price comparison">
              {choices.map(choice => {
                const active = selected === choice.store_id;
                const comparison = choice.store_id === null ? 'Across stores' :
                  choice.extra_cents === null ? 'Fewer items' :
                  choice.extra_cents === 0 ? 'Same price' : `+ ${money(choice.extra_cents)}`;
                return (
                  <Pressable key={choice.store_id ?? 'mix'} accessibilityRole="radio"
                    accessibilityLabel={`${choice.store}, ${choice.priced} of ${receipt.lines.length} priced, ${money(choice.subtotal_cents!)}, ${comparison}`}
                    aria-checked={active} onPress={() => setSelected(choice.store_id)}
                    style={[s.choice, active && s.active]}>
                    <View style={[s.circle, active && s.checked]} />
                    <View style={s.grow}>
                      <Text style={s.strong}>{choice.store}</Text>
                      <Text style={s.note}>{choice.priced} of {receipt.lines.length} priced</Text>
                    </View>
                    <View style={s.right}>
                      <Text style={s.price}>{money(choice.subtotal_cents!)}</Text>
                      <Text style={s.note}>{comparison}</Text>
                    </View>
                  </Pressable>
                );
              })}
            </View>
          </>}

          <Text accessibilityRole="header" aria-level={2} style={s.section}>Receipt · {view.title}</Text>
          <Text style={s.note}>In-stock CHF offers only. Missing items are excluded. Older source times may reflect import time.</Text>
          {view.lines.map(line => (
            <View key={line.id} style={s.line}>
              <View style={s.row}>
                <Text style={[s.strong, s.grow]}>{line.name} × {line.quantity}</Text>
                <Text style={line.amount ? s.price : s.warning}>{line.amount ?? 'Missing'}</Text>
              </View>
              <Text style={s.note}>{line.detail}</Text>
              <Text style={s.note}>Source time · {line.source}</Text>
            </View>
          ))}
          <View style={s.row}>
            <Text style={[s.strong, s.grow]}>{view.label}</Text>
            <Text style={s.price}>{view.amount}</Text>
          </View>
          {view.lines.length > 0 && <Pressable accessibilityRole="button" style={s.button} onPress={() => share(receiptText(receipt, selected, example), 'basket')}>
            <Text style={s.buttonText}>{Platform.OS === 'web' ? 'Download receipt' : 'Share receipt'}</Text>
          </Pressable>}
        </>}
      </ScrollView>
    </SafeAreaView>
  );
}

const ink = '#153d33';
const s = StyleSheet.create({
  safe: { flex: 1, backgroundColor: '#f8f8f2' },
  page: { padding: 20, paddingBottom: 54, gap: 12, width: '100%', maxWidth: 620, alignSelf: 'center' },
  row: { flexDirection: 'row', alignItems: 'center', justifyContent: 'space-between', gap: 10 },
  modes: { flexDirection: 'row', padding: 4, backgroundColor: '#e7eddf', borderRadius: 15 },
  mode: { flex: 1, minHeight: 44, alignItems: 'center', justifyContent: 'center', borderRadius: 12, paddingHorizontal: 4 },
  chosen: { backgroundColor: ink },
  grow: { flex: 1 },
  brand: { color: ink, fontWeight: '800', fontSize: 13, letterSpacing: 1.3, paddingVertical: 8 },
  cross: { color: '#c24330', fontSize: 18 },
  link: { color: ink, textDecorationLine: 'underline', paddingVertical: 12 },
  field: { flex: 1, minWidth: 0, borderWidth: 1, borderColor: '#9fafa5', borderRadius: 12, color: ink, padding: 12, fontSize: 16 },
  button: { backgroundColor: ink, paddingHorizontal: 16, paddingVertical: 14, borderRadius: 12, alignItems: 'center' },
  buttonText: { fontWeight: '700', color: '#fff', fontSize: 16 },
  hero: { backgroundColor: ink, borderRadius: 20, padding: 20, gap: 6 },
  eyebrow: { fontWeight: '700', letterSpacing: 1.4, fontSize: 12, color: '#d6ee99' },
  title: { fontSize: 26, fontWeight: '700', color: '#fff', marginBottom: 8 },
  pale: { color: '#e3eee6', fontSize: 15 },
  total: { color: '#fff', fontSize: 34, fontWeight: '700', fontVariant: ['tabular-nums'] },
  section: { color: ink, fontSize: 22, fontWeight: '700', marginTop: 10 },
  note: { color: '#52655c', fontSize: 14, lineHeight: 20 },
  warning: { color: '#97401c', fontWeight: '600' },
  choice: { flexDirection: 'row', gap: 10, alignItems: 'center', padding: 12, borderWidth: 1, borderColor: '#d7dfd5', borderRadius: 14, marginBottom: 6 },
  active: { backgroundColor: '#e7f1d7', borderColor: ink },
  circle: { width: 16, height: 16, borderRadius: 8, borderWidth: 1, borderColor: '#788a7c' },
  checked: { borderWidth: 5, borderColor: ink },
  right: { alignItems: 'flex-end' },
  strong: { fontSize: 16, fontWeight: '600', color: ink },
  price: { fontSize: 16, fontWeight: '700', fontVariant: ['tabular-nums'], color: ink },
  line: { paddingVertical: 10, gap: 3, borderBottomWidth: 1, borderColor: '#d7dfd5' },
});
