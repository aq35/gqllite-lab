<script setup lang="ts">
import { computed, onMounted, ref, shallowRef, watch } from 'vue'
import type { GraphQLSchema } from 'graphql'
import { state, activeTab, activeEnv, newTab, uid, exportData, importData, type Tab, type SavedRequest, type HistoryItem } from './store'
import { analyze, formatBytes, lineDiff, loadSchema, prepare, prettify, send, sendAPQ, toCurl, toFetch } from './gql'
import { genTypes } from './typegen'
import CodeEditor from './components/CodeEditor.vue'
import JsonNode from './components/JsonNode.vue'
import DocsPanel from './components/DocsPanel.vue'
import ExplorerPanel from './components/ExplorerPanel.vue'
import DebugPanel from './components/DebugPanel.vue'

const schema = shallowRef<GraphQLSchema | null>(null)
const schemaError = ref('')
const toast = ref('')
const search = ref('')
const historySearch = ref('')
const showEnv = ref(false)
const codeView = ref<{ title: string; text: string } | null>(null)

const tab = computed<Tab>(() => activeTab())
const env = computed(() => activeEnv())
const dark = computed(() => state.theme === 'dark')
const analysis = computed(() => analyze(tab.value.query, tab.value.operationName))
const limits = computed(() => state.server!.limits)
const resp = computed(() => tab.value.response)
// レスポンス表示からは extensions.debug を除く（Debug タブで見せる）
const shown = computed(() => {
  const j = resp.value?.json
  if (!j) return null
  const out: Record<string, any> = {}
  if (j.errors !== undefined) out.errors = j.errors
  if ('data' in j) out.data = j.data
  return out
})
const debugInfo = computed(() => resp.value?.json?.extensions?.debug ?? null)
// サーバーが見積もったコスト（debug か、上限超過のエラーから）
const cost = computed<number | null>(() => {
  const j = resp.value?.json
  if (!j) return null
  const d = j.extensions?.debug
  if (typeof d?.cost === 'number' && d.sets?.length) return d.cost // 計画まで進んだときだけ
  const e = (j.errors ?? []).find((e: any) => e.extensions?.code === 'QUERY_TOO_COSTLY')
  return e ? e.extensions.cost : null
})
// エラーの要約（同じエラーがまとめられたときの件数と path）
const errorSummary = computed(() => ((resp.value?.json?.errors ?? []) as any[]).map(e => ({
  code: e.extensions?.code ?? '',
  message: e.message,
  path: (e.path ?? []).join('.'),
  count: e.extensions?.affectedCount ?? 1,
  more: (e.extensions?.affectedPaths ?? []).map((p: any[]) => p.join('.')),
})))
const types = computed(() => {
  if (!schema.value) return { text: '', error: 'スキーマを読み込めていません（introspection が無効か、接続できません）' }
  if (analysis.value.error) return { text: '', error: analysis.value.error }
  try {
    return { text: genTypes(schema.value, tab.value.query, tab.value.operationName), error: '' }
  } catch (e) {
    return { text: '', error: (e as Error).message }
  }
})
const diff = computed(() => {
  const a = tab.value.prev, b = tab.value.response
  if (!a || !b) return null
  const strip = (r: typeof a) => (r.json ? JSON.stringify({ errors: r.json.errors, data: r.json.data }, null, 2) : r.body)
  return { lines: lineDiff(strip(a), strip(b)), dt: b.ms - a.ms }
})
const statusClass = computed(() => {
  const r = resp.value
  if (!r) return ''
  if (r.error || r.status >= 400 || r.status === 0) return 'bad'
  return r.json?.errors?.length ? 'warn' : 'good'
})

function notify(msg: string) {
  toast.value = msg
  setTimeout(() => (toast.value = ''), 2500)
}

async function refreshSchema() {
  schemaError.value = ''
  try {
    schema.value = await loadSchema(env.value, tab.value.headers)
  } catch (e) {
    schema.value = null
    schemaError.value = (e as Error).message
  }
}
onMounted(refreshSchema)
watch(() => state.activeEnvId, refreshSchema)
watch(dark, d => document.documentElement.classList.toggle('dark', d), { immediate: true })

// 複数の operation があるときは、未選択なら先頭を選ぶ
watch(() => analysis.value.operations, ops => {
  if (ops.length > 1 && !ops.includes(tab.value.operationName)) tab.value.operationName = ops[0] === '(anonymous)' ? '' : ops[0]
  if (ops.length <= 1) tab.value.operationName = ''
})

async function run() {
  const t = tab.value
  let p
  try {
    p = prepare(t, env.value, state.debug && !!state.server?.debugAvailable)
  } catch (e) {
    notify((e as Error).message)
    return
  }
  t.running = true
  const r = state.apq && state.server?.persisted === 'apq' ? await sendAPQ(p) : await send(p)
  t.running = false
  if (t.response) t.prev = t.response
  t.response = r
  const h: HistoryItem = {
    id: uid(), at: r.at, env: env.value.name, title: t.title, query: t.query, variables: t.variables,
    headers: t.headers, operationName: t.operationName, status: r.status, ms: r.ms,
  }
  state.history.unshift(h)
  state.history.splice(100)
}

function addTab(init: Partial<Tab> = {}) {
  const headers = tab.value?.headers ?? '{}'
  const t = newTab({ headers, ...init })
  state.tabs.push(t)
  state.activeTabId = t.id
}
function closeTab(id: string) {
  const i = state.tabs.findIndex(t => t.id === id)
  state.tabs.splice(i, 1)
  if (!state.tabs.length) state.tabs.push(newTab())
  if (state.activeTabId === id) state.activeTabId = state.tabs[Math.max(0, i - 1)].id
}
function renameTab(t: Tab) {
  t.title = prompt('タブ名', t.title) || t.title
}
function duplicateTab() {
  const t = tab.value
  addTab({ title: t.title + ' copy', query: t.query, variables: t.variables, headers: t.headers })
}

function doPrettify() {
  try {
    tab.value.query = prettify(tab.value.query)
  } catch (e) {
    notify((e as Error).message)
  }
}

// ---- コレクション ----
const folders = computed(() => {
  const m = new Map<string, SavedRequest[]>()
  for (const c of state.collections) {
    if (!m.has(c.folder)) m.set(c.folder, [])
    m.get(c.folder)!.push(c)
  }
  return [...m.entries()].sort(([a], [b]) => a.localeCompare(b))
})
function saveToCollection() {
  const t = tab.value
  const existing = state.collections.find(c => c.id === t.savedId)
  if (existing) {
    Object.assign(existing, { name: t.title, query: t.query, variables: t.variables, headers: t.headers })
    notify(`保存しました: ${existing.folder} / ${existing.name}`)
    return
  }
  const folder = prompt('フォルダ名', folders.value[0]?.[0] ?? 'My requests')
  if (folder === null) return
  const name = prompt('名前', t.title) ?? t.title
  const item: SavedRequest = { id: uid(), folder: folder || 'My requests', name, query: t.query, variables: t.variables, headers: t.headers }
  state.collections.push(item)
  t.savedId = item.id
  t.title = name
  notify(`保存しました: ${item.folder} / ${item.name}`)
}
function openSaved(c: SavedRequest) {
  const open = state.tabs.find(t => t.savedId === c.id)
  if (open) {
    state.activeTabId = open.id
    return
  }
  addTab({ title: c.name, query: c.query, variables: c.variables, headers: c.headers, savedId: c.id })
}
function renameSaved(c: SavedRequest) {
  const name = prompt('名前', c.name)
  if (name) c.name = name
}
function duplicateSaved(c: SavedRequest) {
  state.collections.push({ ...c, id: uid(), name: c.name + ' copy' })
}
function deleteSaved(c: SavedRequest) {
  if (!confirm(`${c.name} を削除しますか？`)) return
  state.collections.splice(state.collections.indexOf(c), 1)
}
function moveSaved(c: SavedRequest, dir: -1 | 1) {
  const list = state.collections
  const i = list.indexOf(c)
  const j = list.findIndex((x, k) => (dir < 0 ? k < i : k > i) && x.folder === c.folder && (dir < 0 ? !list.slice(k + 1, i).some(y => y.folder === c.folder) : true))
  if (j < 0) return
  list.splice(i, 1)
  list.splice(j, 0, c)
}

// ---- 履歴 ----
const filteredHistory = computed(() => {
  const s = historySearch.value.toLowerCase()
  return state.history.filter(h => !s || h.query.toLowerCase().includes(s) || h.title.toLowerCase().includes(s))
})
function openHistory(h: HistoryItem) {
  addTab({ title: h.title, query: h.query, variables: h.variables, headers: h.headers, operationName: h.operationName })
}

// ---- インポート／エクスポート・コード ----
function doExport() {
  const blob = new Blob([JSON.stringify(exportData(), null, 2)], { type: 'application/json' })
  const a = document.createElement('a')
  a.href = URL.createObjectURL(blob)
  a.download = 'gqllite-playground.json'
  a.click()
  URL.revokeObjectURL(a.href)
}
function doImport(e: Event) {
  const file = (e.target as HTMLInputElement).files?.[0]
  if (!file) return
  file.text().then(text => {
    try {
      notify(importData(text))
    } catch (err) {
      notify(`読み込めません: ${(err as Error).message}`)
    }
  })
  ;(e.target as HTMLInputElement).value = ''
}
function showCode(kind: 'curl' | 'fetch') {
  try {
    const p = prepare(tab.value, env.value, false)
    codeView.value = { title: kind === 'curl' ? 'cURL' : 'fetch', text: kind === 'curl' ? toCurl(p) : toFetch(p) }
  } catch (e) {
    notify((e as Error).message)
  }
}
async function copy(text: string) {
  await navigator.clipboard.writeText(text)
  notify('コピーしました')
}
function applyExplorer(v: { query: string; variables: Record<string, any> }) {
  addTab({ title: 'Explorer', query: v.query, variables: JSON.stringify(v.variables, null, 2) })
}

// ---- 環境 ----
function addEnv() {
  const e = { id: uid(), name: 'new', endpoint: env.value.endpoint, vars: [] }
  state.envs.push(e)
  state.activeEnvId = e.id
}
function removeEnv() {
  if (state.envs.length <= 1 || !confirm(`${env.value.name} を削除しますか？`)) return
  state.envs.splice(state.envs.indexOf(env.value), 1)
  state.activeEnvId = state.envs[0].id
}

function onKey(e: KeyboardEvent) {
  if ((e.metaKey || e.ctrlKey) && e.key === 's') {
    e.preventDefault()
    saveToCollection()
  }
}
onMounted(() => window.addEventListener('keydown', onKey))
</script>

<template>
  <div class="app">
    <header>
      <b class="logo">gqllite</b>
      <select v-model="state.activeEnvId" title="環境">
        <option v-for="e in state.envs" :key="e.id" :value="e.id">{{ e.name }}</option>
      </select>
      <span class="endpoint" :title="env.endpoint">{{ env.endpoint }}</span>
      <button @click="showEnv = true">環境</button>
      <span class="schema-state" :class="{ bad: schemaError }" :title="schemaError">
        {{ schema ? '● schema' : schemaError ? '● no schema' : '○ loading' }}
      </span>
      <button @click="refreshSchema" title="スキーマを再読み込み">↻</button>
      <span class="spacer" />
      <label class="debug-toggle" v-if="state.server?.debugAvailable"><input type="checkbox" v-model="state.debug" /> Debug</label>
      <button @click="doExport">Export</button>
      <label class="button-like">Import<input type="file" accept="application/json" hidden @change="doImport" /></label>
      <button @click="state.theme = dark ? 'light' : 'dark'" :title="dark ? 'ライト' : 'ダーク'">{{ dark ? '☀' : '☾' }}</button>
    </header>

    <main>
      <aside>
        <nav class="seg">
          <button :class="{ on: state.side === 'collections' }" @click="state.side = 'collections'">Collections</button>
          <button :class="{ on: state.side === 'history' }" @click="state.side = 'history'">History</button>
          <button :class="{ on: state.side === 'explorer' }" @click="state.side = 'explorer'">Explorer</button>
        </nav>
        <div class="side-body">
          <template v-if="state.side === 'collections'">
            <div v-if="!state.collections.length" class="hint">タブの内容を「保存」（⌘/Ctrl+S）でコレクションに追加できます。</div>
            <div v-for="[folder, items] in folders" :key="folder" class="folder">
              <div class="folder-name">▾ {{ folder }}</div>
              <div v-for="c in items" :key="c.id" class="saved" @click="openSaved(c)">
                <span class="name">{{ c.name }}</span>
                <span class="actions" @click.stop>
                  <a title="上へ" @click="moveSaved(c, -1)">↑</a><a title="下へ" @click="moveSaved(c, 1)">↓</a>
                  <a title="名前を変更" @click="renameSaved(c)">✎</a><a title="複製" @click="duplicateSaved(c)">⧉</a><a title="削除" @click="deleteSaved(c)">✕</a>
                </span>
              </div>
            </div>
          </template>
          <template v-else-if="state.side === 'history'">
            <input v-model="historySearch" class="side-search" placeholder="履歴を検索" />
            <div v-for="h in filteredHistory" :key="h.id" class="hist" @click="openHistory(h)">
              <div><span :class="['st', h.status === 200 ? 'good' : 'bad']">{{ h.status || 'ERR' }}</span> {{ h.title }} <span class="muted">· {{ h.env }}</span></div>
              <div class="muted">{{ new Date(h.at).toLocaleString() }} · {{ Math.round(h.ms) }}ms</div>
              <div class="hq">{{ h.query.replace(/\s+/g, ' ').slice(0, 80) }}</div>
            </div>
            <button v-if="state.history.length" class="clear" @click="state.history.splice(0)">履歴を消去</button>
          </template>
          <ExplorerPanel v-else :schema="schema" @apply="applyExplorer" />
        </div>
      </aside>

      <section class="editor">
        <div class="tabs">
          <div v-for="t in state.tabs" :key="t.id" class="tab" :class="{ on: t.id === state.activeTabId }" @click="state.activeTabId = t.id" @dblclick="renameTab(t)">
            <span>{{ t.title }}</span><a class="x" @click.stop="closeTab(t.id)">×</a>
          </div>
          <button class="add" @click="addTab()" title="新しいタブ">＋</button>
        </div>
        <div class="toolbar">
          <select v-if="analysis.operations.length > 1" v-model="tab.operationName" title="実行する operation">
            <option v-for="o in analysis.operations" :key="o" :value="o === '(anonymous)' ? '' : o">{{ o }}</option>
          </select>
          <span class="metric" :class="{ over: analysis.depth > limits.maxDepth }" title="深さ（サーバーの上限と比較）">depth {{ analysis.depth }}/{{ limits.maxDepth }}</span>
          <span class="metric" :class="{ over: analysis.aliases > limits.maxAliases }" title="エイリアス数">aliases {{ analysis.aliases }}/{{ limits.maxAliases }}</span>
          <span v-if="cost !== null" class="metric" :class="{ over: !!limits.maxCost && cost > limits.maxCost }" title="サーバーが見積もったコスト（前回の実行。おおよそ返しうる行数）">cost {{ cost }}/{{ limits.maxCost || '∞' }}</span>
          <span v-if="analysis.error" class="metric over" :title="analysis.error">syntax error</span>
          <label v-if="state.server?.persisted === 'apq'" class="metric" title="Automatic Persisted Queries: まずハッシュだけ送り、未登録なら本文付きで送り直す"><input type="checkbox" v-model="state.apq" /> APQ</label>
          <span class="spacer" />
          <button @click="doPrettify" title="整形">Prettify</button>
          <button @click="duplicateTab">Duplicate</button>
          <button @click="saveToCollection" title="⌘/Ctrl+S">保存</button>
          <button @click="showCode('curl')">cURL</button>
          <button @click="showCode('fetch')">fetch</button>
          <button class="primary run" :disabled="tab.running" @click="run" title="⌘/Ctrl+Enter">{{ tab.running ? '実行中…' : '▶ Run' }}</button>
        </div>
        <div class="query">
          <CodeEditor :key="tab.id" v-model="tab.query" language="graphql" :schema="schema" :dark="dark" @run="run" />
        </div>
        <div class="bottom">
          <nav class="seg small">
            <button :class="{ on: state.bottom === 'variables' }" @click="state.bottom = 'variables'">Variables</button>
            <button :class="{ on: state.bottom === 'headers' }" @click="state.bottom = 'headers'">Headers</button>
            <span class="hint inline"><code v-text="'{{name}}'" /> は環境変数に置き換わります</span>
          </nav>
          <div class="bottom-editor">
            <CodeEditor v-if="state.bottom === 'variables'" :key="tab.id + 'v'" v-model="tab.variables" language="json" :dark="dark" @run="run" />
            <CodeEditor v-else :key="tab.id + 'h'" v-model="tab.headers" language="json" :dark="dark" @run="run" />
          </div>
        </div>
      </section>

      <section class="result">
        <nav class="seg">
          <button :class="{ on: state.right === 'response' }" @click="state.right = 'response'">Response</button>
          <button :class="{ on: state.right === 'debug' }" @click="state.right = 'debug'">Debug</button>
          <button :class="{ on: state.right === 'docs' }" @click="state.right = 'docs'">Docs</button>
          <button :class="{ on: state.right === 'diff' }" @click="state.right = 'diff'">Diff</button>
          <button :class="{ on: state.right === 'types' }" @click="state.right = 'types'" title="この operation の結果と変数の TypeScript 型">Types</button>
        </nav>
        <div class="result-body">
          <template v-if="state.right === 'response'">
            <div v-if="!resp" class="hint pad">▶ Run（⌘/Ctrl+Enter）で実行します。</div>
            <template v-else>
              <div class="status">
                <span :class="['st', statusClass]">{{ resp.status || 'ERR' }}</span>
                <span>{{ Math.round(resp.ms) }} ms</span><span>{{ formatBytes(resp.size) }}</span>
                <span v-if="resp.json?.errors?.length" class="st warn">{{ resp.json.errors.length }} errors</span>
                <span v-if="resp.apq" class="st" :title="resp.apq === 'hit' ? 'ハッシュだけで実行できました' : '本文を送って登録しました'">APQ {{ resp.apq }}</span>
                <span class="spacer" />
                <input v-model="search" placeholder="検索" class="find" />
                <button @click="copy(resp.body)">Copy</button>
              </div>
              <div v-if="resp.error" class="err pad">{{ resp.error }}</div>
              <div v-if="errorSummary.length" class="errsum">
                <div v-for="(e, i) in errorSummary" :key="i" class="erow">
                  <span class="ecode">{{ e.code }}</span>
                  <span class="epath">{{ e.path || '(リクエスト全体)' }}</span>
                  <span v-if="e.count > 1" class="count" :title="e.more.join('\n')">×{{ e.count }}</span>
                  <span class="msg">{{ e.message }}</span>
                </div>
              </div>
              <div class="tree">
                <JsonNode v-if="shown" :value="shown" :depth="0" :search="search" last />
                <pre v-else>{{ resp.body }}</pre>
              </div>
            </template>
          </template>
          <DebugPanel v-else-if="state.right === 'debug'" :debug="debugInfo" :available="!!state.server?.debugAvailable" />
          <DocsPanel v-else-if="state.right === 'docs'" :schema="schema" />
          <div v-else-if="state.right === 'types'" class="types">
            <div class="status">
              <span>現在の operation の TypeScript 型（スキーマとクエリから生成）</span>
              <span class="spacer" />
              <button :disabled="!types.text" @click="copy(types.text)">Copy</button>
            </div>
            <div v-if="types.error" class="err pad">{{ types.error }}</div>
            <pre v-else class="code">{{ types.text }}</pre>
          </div>
          <div v-else class="diff">
            <div v-if="!diff" class="hint pad">同じタブで 2 回実行すると、前回のレスポンスとの差分が出ます。</div>
            <template v-else>
              <div class="status">時間: {{ Math.round(tab.prev!.ms) }}ms → {{ Math.round(tab.response!.ms) }}ms
                <span :class="diff.dt > 0 ? 'bad-text' : 'good-text'">({{ diff.dt > 0 ? '+' : '' }}{{ Math.round(diff.dt) }}ms)</span></div>
              <pre class="difflines"><div v-for="(l, i) in diff.lines" :key="i" :class="'d' + (l.kind === '+' ? 'add' : l.kind === '-' ? 'del' : 'eq')">{{ l.kind }} {{ l.text }}</div></pre>
            </template>
          </div>
        </div>
      </section>
    </main>

    <div v-if="showEnv" class="modal" @click.self="showEnv = false">
      <div class="dialog">
        <h3>環境</h3>
        <div class="row">
          <select v-model="state.activeEnvId"><option v-for="e in state.envs" :key="e.id" :value="e.id">{{ e.name }}</option></select>
          <button @click="addEnv">追加</button><button @click="removeEnv" :disabled="state.envs.length <= 1">削除</button>
        </div>
        <label>名前 <input v-model="env.name" /></label>
        <label>エンドポイント <input v-model="env.endpoint" class="wide" /></label>
        <table>
          <thead><tr><th>変数</th><th>値</th><th>秘密</th><th /></tr></thead>
          <tbody>
            <tr v-for="(v, i) in env.vars" :key="i">
              <td><input v-model="v.key" /></td>
              <td><input v-model="v.value" :type="v.secret ? 'password' : 'text'" /></td>
              <td><input type="checkbox" v-model="v.secret" title="マスク表示し、エクスポートに含めない" /></td>
              <td><a @click="env.vars.splice(i, 1)">✕</a></td>
            </tr>
          </tbody>
        </table>
        <button @click="env.vars.push({ key: '', value: '', secret: false })">変数を追加</button>
        <p class="hint">ヘッダーと変数の中の <code v-text="'{{name}}'" /> が置き換わります。秘密の値はこのブラウザにだけ保存され、エクスポートには含まれません。</p>
        <div class="row end"><button class="primary" @click="showEnv = false; refreshSchema()">閉じる</button></div>
      </div>
    </div>

    <div v-if="codeView" class="modal" @click.self="codeView = null">
      <div class="dialog wide">
        <h3>{{ codeView.title }}</h3>
        <pre class="code">{{ codeView.text }}</pre>
        <div class="row end"><button @click="copy(codeView.text)">Copy</button><button class="primary" @click="codeView = null">閉じる</button></div>
      </div>
    </div>

    <div v-if="toast" class="toast">{{ toast }}</div>
  </div>
</template>

<style scoped>
.app { display: flex; flex-direction: column; height: 100%; }
header { display: flex; align-items: center; gap: 8px; padding: 6px 10px; background: var(--panel); border-bottom: 1px solid var(--line); }
.logo { color: var(--accent); font-size: 15px; margin-right: 4px; }
.endpoint { font-family: var(--mono); color: var(--muted); max-width: 340px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.schema-state { color: var(--ok); font-size: 12px; } .schema-state.bad { color: var(--err); }
.spacer { flex: 1; }
.debug-toggle { display: flex; align-items: center; gap: 4px; }
.button-like { padding: 4px 10px; border: 1px solid var(--line); border-radius: 5px; cursor: pointer; background: var(--panel); }
main { flex: 1; display: grid; grid-template-columns: 250px minmax(380px, 1fr) minmax(380px, 1fr); min-height: 0; }
aside, .editor, .result { display: flex; flex-direction: column; min-height: 0; min-width: 0; background: var(--panel); border-right: 1px solid var(--line); }
.seg { display: flex; gap: 2px; padding: 6px; border-bottom: 1px solid var(--line); align-items: center; }
.seg button { border: none; background: none; padding: 4px 9px; color: var(--muted); }
.seg button.on { background: var(--hover); color: var(--text); font-weight: 600; }
.seg.small button { font-size: 12px; }
.side-body { flex: 1; overflow: auto; }
.hint { color: var(--muted); font-size: 12px; padding: 10px; } .hint.inline { padding: 0 0 0 8px; } .pad { padding: 14px; }
.folder-name { padding: 6px 10px 2px; font-weight: 600; color: var(--muted); font-size: 12px; }
.saved { display: flex; padding: 4px 10px 4px 22px; cursor: pointer; }
.saved:hover { background: var(--hover); }
.saved .name { flex: 1; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.saved .actions { display: none; gap: 6px; } .saved:hover .actions { display: flex; }
.saved .actions a { color: var(--muted); cursor: pointer; }
.side-search { margin: 8px; width: calc(100% - 16px); }
.hist { padding: 6px 10px; border-bottom: 1px solid var(--line); cursor: pointer; }
.hist:hover { background: var(--hover); }
.hq { font-family: var(--mono); font-size: 11px; color: var(--muted); overflow: hidden; white-space: nowrap; text-overflow: ellipsis; }
.muted { color: var(--muted); font-size: 11.5px; }
.clear { margin: 8px; }
.tabs { display: flex; align-items: flex-end; gap: 2px; padding: 6px 6px 0; border-bottom: 1px solid var(--line); overflow-x: auto; }
.tab { display: flex; align-items: center; gap: 6px; padding: 5px 10px; border: 1px solid var(--line); border-bottom: none; border-radius: 6px 6px 0 0; cursor: pointer; white-space: nowrap; color: var(--muted); }
.tab.on { background: var(--bg); color: var(--text); font-weight: 600; }
.tab .x { color: var(--muted); }
.add { border: none; background: none; }
.toolbar { display: flex; align-items: center; gap: 6px; padding: 6px; border-bottom: 1px solid var(--line); flex-wrap: wrap; }
.metric { font-size: 11.5px; padding: 2px 7px; border-radius: 10px; background: var(--hover); color: var(--muted); }
.metric.over { background: var(--warnbg); color: var(--err); }
.run { min-width: 80px; }
.query { flex: 3; min-height: 0; border-bottom: 1px solid var(--line); }
.bottom { flex: 1.2; display: flex; flex-direction: column; min-height: 0; }
.bottom-editor { flex: 1; min-height: 0; }
.result-body { flex: 1; min-height: 0; overflow: auto; }
.status { display: flex; align-items: center; gap: 10px; padding: 6px 10px; border-bottom: 1px solid var(--line); position: sticky; top: 0; background: var(--panel); }
.st { font-weight: 700; padding: 1px 7px; border-radius: 4px; font-size: 12px; }
.st.good { background: #dff5e8; color: #1e7a4c; } .st.bad { background: #fde2e2; color: #b42318; } .st.warn { background: var(--warnbg); color: var(--warn); }
.good-text { color: var(--ok); } .bad-text { color: var(--err); }
.find { width: 120px; }
.tree { padding: 8px 10px; }
.errsum { padding: 6px 10px; border-bottom: 1px solid var(--line); font-size: 12px; display: flex; flex-direction: column; gap: 3px; }
.erow { display: flex; gap: 8px; align-items: baseline; }
.erow .ecode { flex-shrink: 0; white-space: nowrap; font-weight: 700; color: var(--err); font-family: var(--mono); }
.erow .epath { flex-shrink: 0; white-space: nowrap; font-family: var(--mono); color: var(--muted); }
.erow .count { background: var(--warnbg); color: var(--warn); border-radius: 3px; padding: 0 5px; cursor: help; }
.erow .msg { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.types pre.code { margin: 0; padding: 8px 10px; font-family: var(--mono); font-size: 12px; white-space: pre; }
.err { color: var(--err); }
.difflines { margin: 0; padding: 8px 10px; font-family: var(--mono); font-size: 12px; }
.dadd { background: #e6ffec; color: #1a7f37; } .ddel { background: #ffebe9; color: #cf222e; }
.dark .dadd { background: #12361f; color: #7fd49b; } .dark .ddel { background: #3d1518; color: #ff8a8a; }
.modal { position: fixed; inset: 0; background: rgba(0,0,0,.35); display: flex; align-items: center; justify-content: center; }
.dialog { background: var(--panel); padding: 16px 18px; border-radius: 8px; width: 560px; max-height: 85vh; overflow: auto; display: flex; flex-direction: column; gap: 10px; }
.dialog.wide { width: 760px; }
.dialog h3 { margin: 0; }
.dialog label { display: flex; flex-direction: column; gap: 3px; font-size: 12px; color: var(--muted); }
.dialog table { width: 100%; border-collapse: collapse; } .dialog td, .dialog th { padding: 3px; text-align: left; font-size: 12px; } .dialog td input:not([type=checkbox]) { width: 100%; }
.dialog a { cursor: pointer; color: var(--muted); }
.row { display: flex; gap: 6px; } .row.end { justify-content: flex-end; }
.code { background: var(--bg); padding: 10px; border-radius: 6px; font-family: var(--mono); font-size: 12px; white-space: pre-wrap; word-break: break-all; }
.toast { position: fixed; bottom: 18px; left: 50%; transform: translateX(-50%); background: #222; color: #fff; padding: 8px 14px; border-radius: 6px; }
</style>
