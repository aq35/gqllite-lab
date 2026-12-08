// アプリ全体の状態。localStorage に保存する（秘密値を含む環境変数もこのブラウザの中にだけ保存する）。
import { reactive, watch } from 'vue'

export interface EnvVar { key: string; value: string; secret: boolean }
export interface Env { id: string; name: string; endpoint: string; vars: EnvVar[] }

export interface ResponseInfo {
  status: number
  ms: number
  size: number
  body: string
  json?: any
  error?: string
  at: number
  apq?: 'hit' | 'registered' // APQ で送ったときの結果
}

export interface Tab {
  id: string
  title: string
  query: string
  variables: string
  headers: string
  operationName: string
  savedId?: string // コレクションに保存した項目
  response?: ResponseInfo
  prev?: ResponseInfo
  running?: boolean
}

export interface SavedRequest {
  id: string
  folder: string
  name: string
  query: string
  variables: string
  headers: string
}

export interface HistoryItem {
  id: string
  at: number
  env: string
  title: string
  query: string
  variables: string
  headers: string
  operationName: string
  status: number
  ms: number
}

export interface ServerConfig {
  endpoint: string
  debugAvailable: boolean
  introspection: boolean
  version: string
  limits: { maxDepth: number; maxAliases: number; maxPageSize: number; maxCost?: number }
  persisted?: '' | 'apq' | 'trusted'
  defaultHeaders: Record<string, string>
  defaultQuery: string
}

const KEY = 'gqllite.playground.v1'

export const uid = () => Math.random().toString(36).slice(2, 10)

export function newTab(init: Partial<Tab> = {}): Tab {
  return { id: uid(), title: 'Untitled', query: '', variables: '{}', headers: '{}', operationName: '', ...init }
}

export const state = reactive({
  server: null as ServerConfig | null,
  envs: [] as Env[],
  activeEnvId: '',
  tabs: [] as Tab[],
  activeTabId: '',
  collections: [] as SavedRequest[],
  history: [] as HistoryItem[],
  theme: 'light' as 'light' | 'dark',
  side: 'collections' as 'collections' | 'history' | 'explorer',
  right: 'response' as 'response' | 'debug' | 'docs' | 'diff' | 'types',
  bottom: 'variables' as 'variables' | 'headers',
  debug: true,
  apq: false, // Automatic Persisted Queries で送る（まずハッシュだけ、未登録なら本文付きで送り直す）
})

export function activeTab(): Tab {
  return state.tabs.find(t => t.id === state.activeTabId) ?? state.tabs[0]
}

export function activeEnv(): Env {
  return state.envs.find(e => e.id === state.activeEnvId) ?? state.envs[0]
}

interface Persisted {
  envs: Env[]
  activeEnvId: string
  tabs: Tab[]
  activeTabId: string
  collections: SavedRequest[]
  history: HistoryItem[]
  theme: 'light' | 'dark'
  debug: boolean
  apq: boolean
}

export function load(server: ServerConfig) {
  state.server = server
  let saved: Partial<Persisted> = {}
  try {
    saved = JSON.parse(localStorage.getItem(KEY) || '{}')
  } catch {
    saved = {}
  }
  state.envs = saved.envs?.length
    ? saved.envs
    : [{
        id: uid(),
        name: 'local',
        endpoint: server.endpoint,
        vars: Object.entries({ tenant: 't1', user: 'dev', roles: 'ADMIN' }).map(([key, value]) => ({ key, value, secret: false })),
      }]
  state.activeEnvId = saved.activeEnvId && state.envs.some(e => e.id === saved.activeEnvId) ? saved.activeEnvId : state.envs[0].id
  state.tabs = (saved.tabs ?? []).map(t => ({ ...t, running: false }))
  if (!state.tabs.length) {
    state.tabs = [newTab({
      title: 'Carriers',
      query: server.defaultQuery,
      headers: JSON.stringify(server.defaultHeaders, null, 2),
    })]
  }
  state.activeTabId = saved.activeTabId && state.tabs.some(t => t.id === saved.activeTabId) ? saved.activeTabId : state.tabs[0].id
  state.collections = saved.collections ?? []
  state.history = saved.history ?? []
  state.theme = saved.theme ?? (matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light')
  state.debug = saved.debug ?? true
  state.apq = saved.apq ?? false

  let timer = 0
  watch(
    () => [state.envs, state.activeEnvId, state.tabs, state.activeTabId, state.collections, state.history, state.theme, state.debug, state.apq],
    () => {
      clearTimeout(timer)
      timer = window.setTimeout(save, 300)
    },
    { deep: true },
  )
}

function save() {
  const p: Persisted = {
    envs: state.envs,
    activeEnvId: state.activeEnvId,
    // レスポンス本体は大きくなりうるので保存しない
    tabs: state.tabs.map(t => ({ ...t, response: undefined, prev: undefined, running: false })),
    activeTabId: state.activeTabId,
    collections: state.collections,
    history: state.history,
    theme: state.theme,
    debug: state.debug,
    apq: state.apq,
  }
  try {
    localStorage.setItem(KEY, JSON.stringify(p))
  } catch {
    // 容量超過などは無視（次の保存で再試行）
  }
}

// ---- インポート／エクスポート ----

export interface ExportFile {
  format: 'gqllite-playground'
  version: 1
  collections: SavedRequest[]
  envs: Env[]
}

// exportData は秘密値を空にして書き出す。
export function exportData(): ExportFile {
  return {
    format: 'gqllite-playground',
    version: 1,
    collections: state.collections,
    envs: state.envs.map(e => ({ ...e, vars: e.vars.map(v => (v.secret ? { ...v, value: '' } : v)) })),
  }
}

// importData は gqllite の形式と Postman Collection v2.1（GraphQL リクエスト）を読み込む。
export function importData(text: string): string {
  const data = JSON.parse(text)
  if (data.format === 'gqllite-playground') {
    const ids = new Set(state.collections.map(c => c.id))
    const items = (data.collections as SavedRequest[]).filter(c => !ids.has(c.id))
    state.collections.push(...items)
    const names = new Set(state.envs.map(e => e.name))
    const envs = (data.envs as Env[]).filter(e => !names.has(e.name))
    state.envs.push(...envs)
    return `${items.length} requests, ${envs.length} environments imported`
  }
  if (data.info?.schema?.includes('collection/v2')) {
    const out: SavedRequest[] = []
    const walk = (items: any[], folder: string) => {
      for (const it of items ?? []) {
        if (it.item) {
          walk(it.item, folder ? `${folder}/${it.name}` : it.name)
          continue
        }
        const gql = it.request?.body?.graphql
        if (!gql) continue
        const headers: Record<string, string> = {}
        for (const h of it.request.header ?? []) if (!h.disabled) headers[h.key] = h.value
        out.push({
          id: uid(),
          folder: folder || data.info.name || 'Postman',
          name: it.name,
          query: gql.query ?? '',
          variables: gql.variables || '{}',
          headers: JSON.stringify(headers, null, 2),
        })
      }
    }
    walk(data.item, '')
    state.collections.push(...out)
    return `${out.length} GraphQL requests imported from Postman`
  }
  throw new Error('unknown file format')
}
