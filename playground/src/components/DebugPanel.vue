<script setup lang="ts">
// Debug: 時間の内訳、階層ごとのウォーターフォール（取得と Batch）、SQL、取得計画、警告。
import { computed, ref } from 'vue'

const props = defineProps<{ debug: any | null; available: boolean }>()
const view = ref<'levels' | 'sql' | 'plan'>('levels')
const total = computed(() => props.debug?.timingMs?.total || 1)
const maxLevel = computed(() => Math.max(1, ...((props.debug?.levels ?? []) as any[]).map(l => l.ms)))
const sqlCount = computed(() => (props.debug?.sql ?? []).length)
const fmt = (n: number) => (n < 10 ? n.toFixed(2) : n.toFixed(1))
function formatSQL(s: string) {
  return s.replace(/ (FROM|WHERE|AND|ORDER BY|LIMIT|GROUP BY) /g, '\n  $1 ').replace(/ \(SELECT /g, ' (\n    SELECT ')
}
</script>

<template>
  <div class="debug">
    <div v-if="!available" class="empty">サーバーでデバッグが無効です（Config.DebugEnabled）。開発環境だけで有効にしてください。</div>
    <div v-else-if="!debug" class="empty">実行するとここに計画・SQL・時間が出ます（ヘッダーに X-Gqllite-Debug: 1 を付けて送ります）。</div>
    <template v-else>
      <div class="timing">
        <div v-for="phase in ['parse', 'plan', 'execute', 'assemble']" :key="phase" class="phase"
             :style="{ flex: Math.max(debug.timingMs[phase] || 0, total * 0.04) }" :class="phase">
          {{ phase }} {{ fmt(debug.timingMs[phase] || 0) }}ms
        </div>
      </div>
      <div class="summary">
        total {{ fmt(debug.timingMs.total) }}ms · depth {{ debug.depth }} · aliases {{ debug.aliases }} · cost {{ debug.cost ?? '-' }} ·
        {{ debug.levels.length }} levels · {{ sqlCount }} SQL ·
        {{ debug.levels.reduce((n: number, l: any) => n + l.batches.length, 0) }} batch calls
      </div>
      <div v-if="debug.warnings.length" class="warnings">
        <div v-for="w in debug.warnings" :key="w">⚠ {{ w }}</div>
      </div>
      <div class="tabs">
        <button :class="{ on: view === 'levels' }" @click="view = 'levels'">Levels</button>
        <button :class="{ on: view === 'sql' }" @click="view = 'sql'">SQL ({{ sqlCount }})</button>
        <button :class="{ on: view === 'plan' }" @click="view = 'plan'">Plan ({{ debug.sets.length }} sets)</button>
      </div>
      <div v-if="view === 'levels'">
        <div v-for="l in debug.levels" :key="l.level" class="level">
          <div class="lhead">
            <b>L{{ l.level }}</b>
            <div class="bar"><div class="fill" :style="{ width: (l.ms / maxLevel) * 100 + '%' }" /></div>
            <span>{{ fmt(l.ms) }}ms</span>
          </div>
          <div v-for="(f, i) in l.fetches" :key="'f' + i" class="item">
            <span class="tag sql">{{ f.op }}</span> <b>{{ f.table }}</b>
            <span v-if="f.inCol"> by {{ f.inCol }} ({{ f.keys }} keys)</span> → {{ f.rows }} rows · {{ fmt(f.ms) }}ms
            <div v-if="f.columns" class="cols">{{ f.columns.join(', ') }}</div>
            <div v-if="f.error" class="err">{{ f.error }}</div>
          </div>
          <div v-for="(b, i) in l.batches" :key="'b' + i" class="item">
            <span class="tag" :class="b.each ? 'each' : 'batch'">{{ b.each ? 'loadEach' : 'batch' }}</span>
            <b>{{ b.name }}</b> {{ b.keys }} keys → {{ b.returned }} results · {{ fmt(b.ms) }}ms
            <div v-if="b.error" class="err">{{ b.error }}</div>
          </div>
        </div>
      </div>
      <div v-else-if="view === 'sql'">
        <div v-for="(s, i) in debug.sql" :key="i" class="sql">
          <div class="meta">#{{ Number(i) + 1 }} · {{ s.rows }} rows · {{ fmt(s.ms) }}ms <span v-if="s.memory" class="tag">memory (equivalent SQL)</span></div>
          <pre>{{ formatSQL(s.text) }}</pre>
          <div class="meta">args: {{ JSON.stringify(s.args) }}</div>
          <div v-if="s.error" class="err">{{ s.error }}</div>
        </div>
      </div>
      <div v-else>
        <div v-for="s in debug.sets" :key="s.id" class="set">
          <div><b>Set {{ s.id }}</b> · L{{ s.level }} · {{ s.type }} ← {{ s.table || '(Go の値)' }} · {{ s.origin }} · 推定 {{ s.estRows ?? '?' }} 行</div>
          <div v-if="s.page" class="cols">{{ s.page }}</div>
          <div class="cols">columns: {{ s.columns.join(', ') }}</div>
          <div class="cols">values: {{ (s.values ?? []).join(' → ') }}</div>
        </div>
      </div>
    </template>
  </div>
</template>

<style scoped>
.debug { padding: 10px 14px; overflow: auto; height: 100%; font-size: 12.5px; }
.empty { color: var(--muted); padding: 12px 0; }
.timing { display: flex; gap: 2px; margin-bottom: 6px; }
.phase { padding: 3px 6px; border-radius: 3px; color: #fff; font-size: 11px; white-space: nowrap; overflow: hidden; }
.parse { background: #7c8db5; } .plan { background: #8e6cc4; } .execute { background: #2f8f6b; } .assemble { background: #c48a3a; }
.summary { color: var(--muted); margin-bottom: 8px; }
.warnings { background: var(--warnbg); color: var(--warn); padding: 6px 8px; border-radius: 4px; margin-bottom: 8px; }
.tabs { display: flex; gap: 4px; margin-bottom: 8px; }
.tabs button.on { background: var(--accent); color: #fff; border-color: var(--accent); }
.level { border: 1px solid var(--line); border-radius: 4px; padding: 6px 8px; margin-bottom: 8px; }
.lhead { display: flex; align-items: center; gap: 8px; margin-bottom: 4px; }
.bar { flex: 1; height: 8px; background: var(--line); border-radius: 4px; overflow: hidden; }
.fill { height: 100%; background: var(--accent); }
.item { padding: 3px 0 3px 4px; border-top: 1px dashed var(--line); }
.tag { font-size: 10.5px; padding: 1px 5px; border-radius: 3px; background: var(--line); }
.tag.sql { background: #d8ecff; color: #1d5fa0; }
.tag.batch { background: #dff5e8; color: #1e7a4c; }
.tag.each { background: #fde8d0; color: #a35a12; }
.cols { color: var(--muted); font-family: var(--mono); font-size: 11.5px; white-space: normal; }
.err { color: var(--err); }
.sql { border: 1px solid var(--line); border-radius: 4px; padding: 6px 8px; margin-bottom: 8px; }
.sql pre { margin: 4px 0; font-family: var(--mono); font-size: 12px; white-space: pre-wrap; }
.meta { color: var(--muted); font-size: 11.5px; }
.set { border-bottom: 1px solid var(--line); padding: 6px 0; }
</style>
