// SPDX-License-Identifier: Apache-2.0

import { useEffect, useState } from "react";
import { ScrollView, StyleSheet, Text, View } from "react-native";
import { runSuite, type Row } from "./run";

const colors: Record<Row["state"], string> = {
  waiting: "#888",
  running: "#06c",
  passed: "#080",
  failed: "#c00",
};

export default function App() {
  const [rows, setRows] = useState<Row[]>([]);
  const [summary, setSummary] = useState("starting");
  useEffect(() => {
    runSuite((r, s) => {
      setRows(r);
      setSummary(s);
    }).catch((e: unknown) => setSummary(`the suite stopped: ${String(e)}`));
  }, []);
  return (
    <View style={styles.screen}>
      <Text testID="summary" style={styles.summary}>
        {summary}
      </Text>
      <ScrollView>
        {rows.map((r) => (
          <View key={r.name} style={styles.row}>
            <Text style={{ color: colors[r.state] }}>
              {r.state.toUpperCase()} {r.name}
            </Text>
            {r.detail ? <Text style={styles.detail}>{r.detail}</Text> : null}
          </View>
        ))}
      </ScrollView>
    </View>
  );
}

const styles = StyleSheet.create({
  screen: { flex: 1, paddingTop: 60, paddingHorizontal: 12, backgroundColor: "#fff" },
  summary: { fontSize: 18, fontWeight: "600", marginBottom: 12 },
  row: { marginBottom: 8 },
  detail: { fontSize: 11, color: "#444" },
});
